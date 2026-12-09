// Package channels keeps the gateway's side of batch-settlement payment
// channels (ADR-0007): the channel rows, the deposit and voucher
// reservations that run before the agent key signs, the rebalance that keeps
// the channel's hold equal to its exposure, and the finalized contract
// events that book claims, refunds and withdrawals.
//
// Money model (per channel, both accounts debit-normal):
//
//	committed = deposit_reserved - deposit_voided - refunded
//	held      = max(0, min(signed_ceiling, committed) - claimed)  = bal(escrow_held:{ch})
//	escrow    = committed - claimed - held                        = bal(escrow:{ch}) >= 0
//
// Every mutation ends with rebalance; the database checks both equalities at
// commit (channels_ledger_consistent) and claimed <= signed_ceiling always.
//
// Lock order: the channel row (FOR UPDATE), the agent row (FOR SHARE), the
// budget and counterparty rows (budgets.Lock, or the projection trigger),
// the wallet advisory lock (deposits), then intents. payments.Reserve never
// locks a channel row, and nothing takes a channel row after any of the
// others, so the exact path's order (agent, budget, counterparty, wallet)
// has no cycle with this one. Since migration 00008 every ledger write also
// locks the balance projection rows of its accounts (wallet:, escrow:,
// escrow_held:) until COMMIT; they come last. The indexer's range
// transaction can still take a wallet row (a refund) before another
// channel or budget row; the server aborts such a cycle as a deadlock, the
// indexer retries the range and the reservations here run through
// store.InTxRetry (ADR-0004, lock order).
package channels

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Canonical addresses of the contracts (the Go SDK hardcodes them).
var (
	ContractAddress  = common.HexToAddress(batchsettlement.BatchSettlementAddress)
	CollectorAddress = common.HexToAddress(batchsettlement.ERC3009DepositCollectorAddress)
)

// Errors.
var (
	ErrNotFound      = errors.New("channels: channel not found")
	ErrBusy          = errors.New("channels: channel is busy")
	ErrAlreadySigned = errors.New("channels: already signed")
	ErrMismatch      = errors.New("channels: request does not match the channel or intent")
	// ErrOvercharge: the attempts of one intent would raise the signed
	// ceiling by more than the intent amount (a seller's corrective 402
	// reporting a voucher it already holds as charged).
	ErrOvercharge     = errors.New("channels: the intent's vouchers would exceed its amount")
	ErrNotReservable  = errors.New("channels: intent cannot reserve on this channel")
	ErrLeaseLost      = errors.New("channels: lease lost")
	ErrDepositUnknown = errors.New("channels: deposit not found")
)

// DeniedError is a policy denial decided by a channel reservation.
type DeniedError struct {
	Reason policy.Reason
	Detail string
}

func (e *DeniedError) Error() string {
	return fmt.Sprintf("channels: policy denied (%s): %s", e.Reason, e.Detail)
}

func denied(reason policy.Reason, format string, args ...any) error {
	return &DeniedError{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// Channel is one channel row.
type Channel struct {
	ID                 [32]byte
	AgentID            uuid.UUID
	Network            string
	ChainID            int64
	Contract           common.Address
	Payer              common.Address
	PayerAuthorizer    common.Address
	Receiver           common.Address
	ReceiverAuthorizer common.Address
	Token              common.Address
	WithdrawDelay      int
	Salt               [32]byte
	SaltIndex          int
	Origin             string
	Status             string

	DepositReserved, DepositVoided, DepositFinal, Refunded *big.Int
	SignedCeiling, Claimed                                 *big.Int
	OnchainTotalClaimed, OnchainBalance                    *big.Int
	WithdrawFinalizeAfter                                  int64
	CreatedAt                                              time.Time
}

// IDHex is the channel id as 0x-prefixed lower-case hex (the SDK's form).
func (c Channel) IDHex() string { return IDHex(c.ID) }

// IDHex formats a channel id.
func IDHex(id [32]byte) string { return "0x" + hex.EncodeToString(id[:]) }

// ParseID parses a 0x-prefixed channel id.
func ParseID(s string) ([32]byte, error) {
	var id [32]byte
	b, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(s), "0x"))
	if err != nil || len(b) != 32 {
		return id, fmt.Errorf("channels: %q is not a channel id", s)
	}
	copy(id[:], b)
	return id, nil
}

// Asset is the channel's ledger asset.
func (c Channel) Asset() ledger.Asset { return ledger.Asset{Network: c.Network, Token: c.Token} }

// Committed is what the agent has put into the channel and not got back.
func (c Channel) Committed() *big.Int {
	v := new(big.Int).Sub(c.DepositReserved, c.DepositVoided)
	return v.Sub(v, c.Refunded)
}

// Exposure is what the channel's hold must be: the part of the signed
// ceiling the seller can still claim.
func (c Channel) Exposure() *big.Int { return Exposure(c.SignedCeiling, c.Committed(), c.Claimed) }

// Exposure = max(0, min(signedCeiling, committed) - claimed).
func Exposure(signedCeiling, committed, claimed *big.Int) *big.Int {
	v := new(big.Int).Set(signedCeiling)
	if committed.Cmp(v) < 0 {
		v.Set(committed)
	}
	v.Sub(v, claimed)
	if v.Sign() < 0 {
		v.SetInt64(0)
	}
	return v
}

// Config is the SDK channel config of the row.
func (c Channel) Config() batchsettlement.ChannelConfig {
	return batchsettlement.ChannelConfig{
		Payer:              c.Payer.Hex(),
		PayerAuthorizer:    c.PayerAuthorizer.Hex(),
		Receiver:           c.Receiver.Hex(),
		ReceiverAuthorizer: c.ReceiverAuthorizer.Hex(),
		Token:              c.Token.Hex(),
		WithdrawDelay:      c.WithdrawDelay,
		Salt:               "0x" + hex.EncodeToString(c.Salt[:]),
	}
}

// SaltString is the SDK client's Salt option for the channel.
func (c Channel) SaltString() string { return strconv.Itoa(c.SaltIndex) }

const columns = `id, agent_id, network, chain_id, contract, payer, payer_authorizer, receiver, receiver_authorizer,
	token, withdraw_delay, salt, salt_index, origin, status, deposit_reserved, deposit_voided, deposit_final,
	refunded, signed_ceiling, claimed, onchain_total_claimed, onchain_balance, withdraw_finalize_after, created_at`

func scan(row pgx.Row) (Channel, error) {
	var (
		c                                            Channel
		id, contract, payer, pa, recv, ra, tok, salt []byte
		dr, dv, df, rf, sc, cl, otc, ob              pgtype.Numeric
	)
	err := row.Scan(&id, &c.AgentID, &c.Network, &c.ChainID, &contract, &payer, &pa, &recv, &ra, &tok,
		&c.WithdrawDelay, &salt, &c.SaltIndex, &c.Origin, &c.Status, &dr, &dv, &df, &rf, &sc, &cl, &otc, &ob,
		&c.WithdrawFinalizeAfter, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Channel{}, ErrNotFound
	}
	if err != nil {
		return Channel{}, fmt.Errorf("channels: read channel: %w", err)
	}
	copy(c.ID[:], id)
	copy(c.Salt[:], salt)
	c.Contract, c.Payer, c.PayerAuthorizer = common.BytesToAddress(contract), common.BytesToAddress(payer), common.BytesToAddress(pa)
	c.Receiver, c.ReceiverAuthorizer, c.Token = common.BytesToAddress(recv), common.BytesToAddress(ra), common.BytesToAddress(tok)
	for _, p := range []struct {
		dst **big.Int
		src pgtype.Numeric
	}{{&c.DepositReserved, dr}, {&c.DepositVoided, dv}, {&c.DepositFinal, df}, {&c.Refunded, rf},
		{&c.SignedCeiling, sc}, {&c.Claimed, cl}, {&c.OnchainTotalClaimed, otc}, {&c.OnchainBalance, ob}} {
		if *p.dst, err = store.BigInt(p.src); err != nil {
			return Channel{}, err
		}
	}
	return c, nil
}

// Get reads a channel.
func Get(ctx context.Context, q store.DBTX, id [32]byte) (Channel, error) {
	return scan(q.QueryRow(ctx, `SELECT `+columns+` FROM channels WHERE id = $1`, id[:]))
}

// lock reads a channel FOR UPDATE: the first lock of every channel mutation.
func lock(ctx context.Context, tx pgx.Tx, id [32]byte) (Channel, error) {
	return scan(tx.QueryRow(ctx, `SELECT `+columns+` FROM channels WHERE id = $1 FOR UPDATE`, id[:]))
}

// List returns an agent's channels (all agents with uuid.Nil), newest first.
func List(ctx context.Context, q store.DBTX, agentID uuid.UUID) ([]Channel, error) {
	var filter *uuid.UUID
	if agentID != uuid.Nil {
		filter = &agentID
	}
	rows, err := q.Query(ctx, `SELECT `+columns+` FROM channels WHERE $1::uuid IS NULL OR agent_id = $1
		ORDER BY created_at DESC, id`, filter)
	if err != nil {
		return nil, fmt.Errorf("channels: list: %w", err)
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		c, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// EnsureRequest names the channel a batch-settlement payment uses.
type EnsureRequest struct {
	AgentID            uuid.UUID
	Wallet             common.Address
	Network            string
	Token              common.Address
	Receiver           common.Address
	ReceiverAuthorizer common.Address
	WithdrawDelay      int
	Origin             string
	// MaxChannels caps the open channels of the agent at Origin; a new
	// channel above it is denied (channel_limit).
	MaxChannels int
}

// Ensure returns the agent's open channel for the terms, creating it (with
// the next free salt index) when there is none. It never locks the row: a
// concurrent insert of the same channel is a no-op (ON CONFLICT DO NOTHING).
func Ensure(ctx context.Context, tx pgx.Tx, r EnsureRequest) (Channel, error) {
	chainID, err := evm.GetEvmChainId(r.Network)
	if err != nil {
		return Channel{}, err
	}
	for range 8 {
		c, err := scan(tx.QueryRow(ctx, `SELECT `+columns+` FROM channels
			WHERE agent_id = $1 AND network = $2 AND token = $3 AND receiver = $4 AND receiver_authorizer = $5
			  AND withdraw_delay = $6 AND origin = $7 AND status = 'open'
			ORDER BY salt_index LIMIT 1`,
			r.AgentID, r.Network, r.Token.Bytes(), r.Receiver.Bytes(), r.ReceiverAuthorizer.Bytes(), r.WithdrawDelay, r.Origin))
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return Channel{}, err
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM channels WHERE agent_id = $1 AND origin = $2 AND status = 'open'`,
			r.AgentID, r.Origin).Scan(&open); err != nil {
			return Channel{}, fmt.Errorf("channels: count: %w", err)
		}
		if r.MaxChannels > 0 && open >= r.MaxChannels {
			return Channel{}, denied(policy.ReasonChannelLimit,
				"the agent already has %d open channels with %s (max_channels_per_origin %d)", open, r.Origin, r.MaxChannels)
		}
		var next int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(salt_index) + 1, 0) FROM channels
			WHERE agent_id = $1 AND network = $2 AND token = $3 AND receiver = $4 AND receiver_authorizer = $5
			  AND withdraw_delay = $6`,
			r.AgentID, r.Network, r.Token.Bytes(), r.Receiver.Bytes(), r.ReceiverAuthorizer.Bytes(), r.WithdrawDelay).Scan(&next); err != nil {
			return Channel{}, fmt.Errorf("channels: next salt: %w", err)
		}
		c = Channel{AgentID: r.AgentID, Network: r.Network, ChainID: chainID.Int64(), Contract: ContractAddress,
			Payer: r.Wallet, PayerAuthorizer: r.Wallet, Receiver: r.Receiver, ReceiverAuthorizer: r.ReceiverAuthorizer,
			Token: r.Token, WithdrawDelay: r.WithdrawDelay, SaltIndex: next, Origin: r.Origin}
		salt, err := batchsettlement.ParseChannelSalt(c.SaltString())
		if err != nil {
			return Channel{}, err
		}
		copy(c.Salt[:], common.FromHex(salt))
		idHex, err := batchsettlement.ComputeChannelId(c.Config(), r.Network)
		if err != nil {
			return Channel{}, fmt.Errorf("channels: channel id: %w", err)
		}
		if c.ID, err = ParseID(idHex); err != nil {
			return Channel{}, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO channels (id, agent_id, network, chain_id, contract, payer, payer_authorizer, receiver,
			                      receiver_authorizer, token, withdraw_delay, salt, salt_index, origin)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT DO NOTHING`,
			c.ID[:], c.AgentID, c.Network, c.ChainID, c.Contract.Bytes(), c.Payer.Bytes(), c.PayerAuthorizer.Bytes(),
			c.Receiver.Bytes(), c.ReceiverAuthorizer.Bytes(), c.Token.Bytes(), c.WithdrawDelay, c.Salt[:], c.SaltIndex,
			c.Origin); err != nil {
			return Channel{}, fmt.Errorf("channels: create: %w", err)
		}
	}
	return Channel{}, errors.New("channels: could not create a channel (concurrent inserts)")
}

// OpenEscrow is what the agent has in its channels on (network, token):
// sum over channels of committed - claimed.
func OpenEscrow(ctx context.Context, q store.DBTX, agentID uuid.UUID, network string, token common.Address) (*big.Int, error) {
	var n pgtype.Numeric
	if err := q.QueryRow(ctx, `
		SELECT coalesce(sum(deposit_reserved - deposit_voided - refunded - claimed), 0)
		FROM channels WHERE agent_id = $1 AND network = $2 AND token = $3`,
		agentID, network, token.Bytes()).Scan(&n); err != nil {
		return nil, fmt.Errorf("channels: open escrow: %w", err)
	}
	return store.BigInt(n)
}

// View is a channel as the admin API and spendctl show it. Amounts are
// decimal strings in atomic units.
type View struct {
	ID                 string `json:"id"`
	Network            string `json:"network"`
	Token              string `json:"token"`
	Receiver           string `json:"receiver"`
	ReceiverAuthorizer string `json:"receiver_authorizer"`
	Origin             string `json:"origin"`
	WithdrawDelay      int    `json:"withdraw_delay_s"`
	Status             string `json:"status"`
	DepositReserved    string `json:"deposit_reserved"`
	DepositVoided      string `json:"deposit_voided"`
	DepositFinal       string `json:"deposit_final"`
	Refunded           string `json:"refunded"`
	SignedCeiling      string `json:"signed_ceiling"`
	Claimed            string `json:"claimed"`
	// Held is the exposure: the part of the signed ceiling the seller can
	// still claim (escrow_held). Escrow is committed - claimed - held.
	Held                string    `json:"held"`
	Escrow              string    `json:"escrow"`
	OnchainBalance      string    `json:"onchain_balance"`
	OnchainTotalClaimed string    `json:"onchain_total_claimed"`
	WithdrawFinalizeAt  int64     `json:"withdraw_finalize_after,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
}

// ViewOf renders a channel.
func ViewOf(c Channel) View {
	held := c.Exposure()
	escrow := new(big.Int).Sub(c.Committed(), c.Claimed)
	escrow.Sub(escrow, held)
	return View{
		ID: c.IDHex(), Network: c.Network, Token: c.Token.Hex(), Receiver: c.Receiver.Hex(),
		ReceiverAuthorizer: c.ReceiverAuthorizer.Hex(), Origin: c.Origin, WithdrawDelay: c.WithdrawDelay, Status: c.Status,
		DepositReserved: c.DepositReserved.String(), DepositVoided: c.DepositVoided.String(),
		DepositFinal: c.DepositFinal.String(), Refunded: c.Refunded.String(), SignedCeiling: c.SignedCeiling.String(),
		Claimed: c.Claimed.String(), Held: held.String(), Escrow: escrow.String(),
		OnchainBalance: c.OnchainBalance.String(), OnchainTotalClaimed: c.OnchainTotalClaimed.String(),
		WithdrawFinalizeAt: c.WithdrawFinalizeAfter, CreatedAt: c.CreatedAt,
	}
}
