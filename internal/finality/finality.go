// Package finality resolves submitted payments against the chain.
//
// For every intent whose authorization is signed and not yet resolved, the
// Poller reads EIP-3009 authorizationState(from, nonce) at the finalized block
// (one eth_call pinned to that block's hash, EIP-1898, so a lagging or forked
// RPC backend cannot answer for another block at the same height):
//
//   - true: the transfer executed in a finalized block. The hold is posted to
//     expense:{origin} with external_ref eip3009:{chainId}:{from}:{nonce} and
//     the intent becomes settled (I5);
//   - false and finalized.timestamp >= validBefore: no later block can include
//     the transfer (EIP-3009 requires block.timestamp < validBefore and
//     timestamps never decrease), so the hold is voided and the intent becomes
//     voided (I6);
//   - otherwise: still pending, checked again on the next tick.
//
// Nothing is ever posted from the seller's PAYMENT-RESPONSE or from an
// unfinalized block. The finalized head must not move backwards (part of I8);
// the hash check against stored blocks is the indexer's (internal/indexer).
// In spendgate serve the poller's Head is the indexer (its verified cursor
// block), and Poller.Halted pauses the poller while the indexer is halted.
//
// Each tick checks at most Batch intents, continuing from where the previous
// tick stopped and wrapping around, so old intents that stay pending for the
// whole window cannot starve newer ones.
//
// Where the head comes from is an interface: FinalizedTag reads the
// "finalized" block tag (Polygon PoS since the Heimdall v2 milestones, and the
// go-ethereum simulated backend, which finalizes every 32nd block);
// LatestMinus treats latest - Depth as final, for dev chains without the tag.
//
// cancelAuthorization also flips authorizationState to true. The gateway does
// not cancel authorizations yet (state cancelling arrives with mandates in
// I3); when it does, the poller must tell a cancel from a transfer by the
// AuthorizationCanceled / AuthorizationUsed event before posting.
package finality

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	"go.opentelemetry.io/otel/attribute"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// ErrFinalityRegressed: the finalized head is older than one already seen.
var ErrFinalityRegressed = errors.New("finality: finalized head moved backwards")

// ErrHalted: the poller is paused because its Halted check failed.
var ErrHalted = errors.New("finality: paused: the finalized chain cannot be trusted")

// Head returns the newest block the chain considers final.
type Head interface {
	Finalized(ctx context.Context) (*types.Header, error)
}

// HeaderReader is the part of an ethclient the head sources use.
type HeaderReader interface {
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
}

// FinalizedTag reads the "finalized" block tag.
type FinalizedTag struct{ Client HeaderReader }

// Finalized implements Head.
func (f FinalizedTag) Finalized(ctx context.Context) (*types.Header, error) {
	h, err := f.Client.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil {
		return nil, fmt.Errorf("finality: finalized header: %w", err)
	}
	return h, nil
}

// LatestMinus treats the block Depth below latest as final. Use it only for
// development chains without a "finalized" tag; it is not finality.
type LatestMinus struct {
	Client HeaderReader
	Depth  uint64
}

// Finalized implements Head.
func (l LatestMinus) Finalized(ctx context.Context) (*types.Header, error) {
	latest, err := l.Client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("finality: latest header: %w", err)
	}
	n := latest.Number.Uint64()
	if n < l.Depth {
		n = 0
	} else {
		n -= l.Depth
	}
	h, err := l.Client.HeaderByNumber(ctx, new(big.Int).SetUint64(n))
	if err != nil {
		return nil, fmt.Errorf("finality: header %d: %w", n, err)
	}
	return h, nil
}

// DB is the database surface the workers need (*pgxpool.Pool implements it).
type DB interface {
	store.DBTX
	store.TxBeginner
}

// ContractCaller runs eth_call at a block selected by hash
// (*ethclient.Client implements it).
type ContractCaller interface {
	CallContractAtHash(ctx context.Context, msg ethereum.CallMsg, blockHash common.Hash) ([]byte, error)
}

// DefaultInterval is the default poll interval.
const DefaultInterval = 5 * time.Second

// Poller settles or voids submitted intents of one network.
type Poller struct {
	DB      DB
	Head    Head
	Chain   ContractCaller
	Network string // CAIP-2, e.g. eip155:80002
	// Interval between ticks in Run; zero means DefaultInterval.
	Interval time.Duration
	// Batch is the most intents checked per tick; zero means 100.
	Batch int
	// Halted, if set, is checked before every tick: a non-nil error (the
	// indexer found that the node's finalized chain differs from the stored
	// one, I8) pauses settling and voiding, which would read the same node.
	Halted func() error
	// Deposits also voids signed batch-settlement deposit authorizations
	// that were not used by a finalized block past validBefore (ADR-0007).
	Deposits bool
	Log      *slog.Logger

	mu            sync.Mutex
	lastFinalized *big.Int
	cursor        *listCursor // where the next tick continues; nil = from the start
}

// Stats counts what a tick did.
type Stats struct {
	Checked, Settled, Voided int
	Finalized                uint64
}

// Run ticks until ctx is done. Tick errors are logged, not fatal.
func (p *Poller) Run(ctx context.Context) error {
	interval := p.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if st, err := p.Tick(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.log().Error("finality tick failed", "network", p.Network, "err", err)
		} else if st.Settled+st.Voided > 0 {
			p.log().Info("finality tick", "network", p.Network, "finalized", st.Finalized,
				"checked", st.Checked, "settled", st.Settled, "voided", st.Voided)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Tick reads the finalized head once and resolves every open intent it can.
func (p *Poller) Tick(ctx context.Context) (st Stats, err error) {
	ctx, span := telemetry.Start(ctx, "finality.tick", attribute.String("spendgate.network", p.Network))
	defer func() {
		span.SetAttributes(attribute.Int("spendgate.finality.checked", st.Checked),
			attribute.Int("spendgate.finality.settled", st.Settled), attribute.Int("spendgate.finality.voided", st.Voided))
		telemetry.End(span, err)
		telemetry.FinalityResolutions.WithLabelValues("settled").Add(float64(st.Settled))
		telemetry.FinalityResolutions.WithLabelValues("voided").Add(float64(st.Voided))
	}()
	return p.tick(ctx)
}

func (p *Poller) tick(ctx context.Context) (Stats, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Halted != nil {
		if err := p.Halted(); err != nil {
			return Stats{}, fmt.Errorf("%w: %w", ErrHalted, err)
		}
	}

	chainID, err := evm.GetEvmChainId(p.Network)
	if err != nil {
		return Stats{}, err
	}
	head, err := p.Head.Finalized(ctx)
	if err != nil {
		return Stats{}, err
	}
	if p.lastFinalized != nil && head.Number.Cmp(p.lastFinalized) < 0 {
		return Stats{}, fmt.Errorf("%w: %s after %s", ErrFinalityRegressed, head.Number, p.lastFinalized)
	}
	p.lastFinalized = new(big.Int).Set(head.Number)
	st := Stats{Finalized: head.Number.Uint64()}

	open, err := listOpen(ctx, p.DB, p.Network, p.cursor, p.batch())
	if err != nil {
		return st, err
	}
	if len(open) < p.batch() {
		p.cursor = nil // reached the end: the next tick starts over
	} else {
		last := open[len(open)-1]
		p.cursor = &listCursor{createdAt: last.createdAt, id: last.id}
	}
	// One intent that cannot be read (e.g. a token without the method) must
	// not stall the others: errors are collected and returned after the batch.
	var errs []error
	for _, o := range open {
		st.Checked++
		used, err := p.authorizationState(ctx, o.token, o.from, o.nonce, head)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		switch {
		case used:
			ok, err := p.settle(ctx, o, payments.SettlementRef(chainID, o.from, o.nonce))
			if err != nil {
				errs = append(errs, err)
			} else if ok {
				st.Settled++
			}
		case head.Time >= uint64(o.validBefore): // #nosec G115 -- valid_before is a positive unix time
			ok, err := p.void(ctx, o, head)
			if err != nil {
				errs = append(errs, err)
			} else if ok {
				st.Voided++
			}
		}
	}
	if p.Deposits {
		n, err := p.voidDeposits(ctx, head)
		st.Voided += n
		errs = append(errs, err)
	}
	return st, errors.Join(errs...)
}

type openIntent struct {
	id          uuid.UUID
	createdAt   time.Time
	token       common.Address
	from        common.Address
	nonce       [32]byte
	validBefore int64
}

// listCursor is the (created_at, id) of the last intent a tick checked.
type listCursor struct {
	createdAt time.Time
	id        uuid.UUID
}

// listOpen returns intents with a signed authorization and an open hold:
// submitted, or authorized and signed (the process may have died between
// signing and recording submitted; the payment may still be in flight).
// Unsigned holds belong to the recovery job. It returns up to limit intents
// after the cursor, in (created_at, id) order.
func listOpen(ctx context.Context, q store.DBTX, network string, after *listCursor, limit int) ([]openIntent, error) {
	var (
		afterAt *time.Time
		afterID *uuid.UUID
	)
	if after != nil {
		afterAt, afterID = &after.createdAt, &after.id
	}
	rows, err := q.Query(ctx, `
		SELECT i.id, i.created_at, i.asset, a.from_addr, a.nonce, a.valid_before
		FROM payment_intents i
		JOIN authorizations a ON a.intent_id = i.id
		WHERE i.network = $1 AND i.scheme = 'exact'
		  AND (i.state = 'submitted' OR (i.state = 'authorized' AND a.signature IS NOT NULL))
		  AND ($3::timestamptz IS NULL OR (i.created_at, i.id) > ($3::timestamptz, $4::uuid))
		ORDER BY i.created_at, i.id
		LIMIT $2`, network, limit, afterAt, afterID)
	if err != nil {
		return nil, fmt.Errorf("finality: list open intents: %w", err)
	}
	defer rows.Close()
	var out []openIntent
	for rows.Next() {
		var (
			o                  openIntent
			token, from, nonce []byte
		)
		if err := rows.Scan(&o.id, &o.createdAt, &token, &from, &nonce, &o.validBefore); err != nil {
			return nil, fmt.Errorf("finality: list open intents: %w", err)
		}
		o.token, o.from = common.BytesToAddress(token), common.BytesToAddress(from)
		copy(o.nonce[:], nonce)
		out = append(out, o)
	}
	return out, rows.Err()
}

var authorizationStateABI = func() abi.ABI {
	a, err := abi.JSON(strings.NewReader(string(evm.AuthorizationStateABI)))
	if err != nil {
		panic(err)
	}
	return a
}()

// authorizationState calls the token at exactly the given block, selected by
// hash: the answer is about that block or the call fails.
func (p *Poller) authorizationState(ctx context.Context, token, from common.Address, nonce [32]byte, block *types.Header) (bool, error) {
	data, err := authorizationStateABI.Pack(evm.FunctionAuthorizationState, from, nonce)
	if err != nil {
		return false, fmt.Errorf("finality: pack authorizationState: %w", err)
	}
	raw, err := p.Chain.CallContractAtHash(ctx, ethereum.CallMsg{To: &token, Data: data}, block.Hash())
	if err != nil {
		return false, fmt.Errorf("finality: authorizationState(%s, 0x%x) at block %s (%s): %w", from, nonce, block.Number, block.Hash(), err)
	}
	out, err := authorizationStateABI.Unpack(evm.FunctionAuthorizationState, raw)
	if err != nil {
		return false, fmt.Errorf("finality: unpack authorizationState of %s: %w", token, err)
	}
	if len(out) != 1 {
		return false, fmt.Errorf("finality: authorizationState returned %d values", len(out))
	}
	used, ok := out[0].(bool)
	if !ok {
		return false, fmt.Errorf("finality: authorizationState returned %T", out[0])
	}
	return used, nil
}

// settle posts the hold and marks the intent settled, unless another worker
// resolved it first (returns false).
func (p *Poller) settle(ctx context.Context, o openIntent, ref string) (bool, error) {
	done := false
	err := store.InTx(ctx, p.DB, func(tx pgx.Tx) error {
		in, err := intents.GetForUpdate(ctx, tx, o.id)
		if err != nil {
			return err
		}
		if in.State != intents.StateAuthorized && in.State != intents.StateSubmitted {
			return nil
		}
		if _, err := ledger.Post(ctx, tx, ledger.PostRequest{IntentID: in.ID, Origin: in.Origin, ExternalRef: ref}); err != nil {
			return err
		}
		if err := intents.Transition(ctx, tx, in.ID, in.State, intents.StateSettled); err != nil {
			return err
		}
		done = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("finality: settle %s: %w", o.id, err)
	}
	if done {
		p.log().Info("intent settled", "intent", o.id, "external_ref", ref)
	}
	return done, nil
}

// void returns the hold to the wallet and marks the intent voided (I6).
func (p *Poller) void(ctx context.Context, o openIntent, head *types.Header) (bool, error) {
	done := false
	reason := fmt.Sprintf("authorization unused at finalized block %s (timestamp %d >= validBefore %d)",
		head.Number, head.Time, o.validBefore)
	err := store.InTx(ctx, p.DB, func(tx pgx.Tx) error {
		in, err := intents.GetForUpdate(ctx, tx, o.id)
		if err != nil {
			return err
		}
		if in.State != intents.StateAuthorized && in.State != intents.StateSubmitted {
			return nil
		}
		if _, err := ledger.Void(ctx, tx, in.ID, ""); err != nil {
			return err
		}
		if err := intents.Transition(ctx, tx, in.ID, in.State, intents.StateVoided, intents.WithFailureReason(reason)); err != nil {
			return err
		}
		done = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("finality: void %s: %w", o.id, err)
	}
	if done {
		p.log().Info("intent voided", "intent", o.id, "reason", reason)
	}
	return done, nil
}

func (p *Poller) batch() int {
	if p.Batch > 0 {
		return p.Batch
	}
	return 100
}

func (p *Poller) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}
