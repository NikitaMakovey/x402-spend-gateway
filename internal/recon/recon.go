// Package recon reconciles the ledger with the finalized chain, as indexed
// by internal/indexer, and records what does not match (ADR-0006).
//
// A run reads one consistent snapshot of the database (the indexer's cursor,
// the indexed events and the ledger) and, for the wallet balances, the token
// state at the cursor's block hash. It reports:
//
//   - onchain_no_intent: an AuthorizationUsed by an agent wallet with no
//     signed authorization of a live intent behind it (a payment made with
//     the agent key outside the gateway, or for an intent the ledger voided),
//     or a Transfer of a non-zero value out of an agent wallet that no
//     AuthorizationUsed authorized (zero-value transfers, which anyone can
//     emit from any address with transferFrom, are ignored);
//
//   - posted_not_onchain: a ledger post whose authorization has no
//     AuthorizationUsed in the finalized chain (unused, or canceled, at the
//     cursor block, once the cursor block's timestamp is past the post);
//
//   - stuck_submitted: a signed intent (submitted, cancelling, or authorized
//     and signed) still open although the cursor block's timestamp is past
//     validBefore + StuckMargin: the poller should have settled or voided it;
//
//   - amount_mismatch: an AuthorizationUsed that matches an intent, but the
//     Transfer in the same transaction moved another amount, to another
//     payee, of another token, or no Transfer was found;
//
//   - unrecorded_inflow: a Transfer into an agent wallet that the ledger has
//     not recorded as a deposit (external_ref chain:{chainId}:0x{tx}:{log});
//
//   - wallet_balance_drift: balanceOf(wallet) at the cursor block differs
//     from the ledger's view of the wallet at the same block:
//
//     expected = wallet:{addr} + held:{agent} - in_transit + posted_ahead
//
//     where in_transit is what left the wallet in a finalized transfer whose
//     intent still has an open hold (the poller has not posted it yet), and
//     posted_ahead is what the ledger posted for transfers that are not in
//     the chain at the cursor block (the poller saw a newer finalized head
//     than the indexer). Everything else that makes the two differ is drift.
//
//   - ledger_projection_drift: an account's row in the balance projection
//     (ledger_account_balances, which holds read on the money path)
//     differs from the sum of the account's entries; checked over the
//     whole ledger of the network on every run.
//
// Chain-side checks cover the block range of the window; ledger-side checks
// (posted_not_onchain, stuck_submitted) cover the time window when one is
// given, all intents of the network otherwise. Balances are always compared
// at the cursor block.
//
// A run whose cursor block is older than MaxCursorLag (the indexer is down,
// failing, or catching up) is stale: whatever it finds, it is not clean,
// because recent activity was not checked.
//
// The database is read in one REPEATABLE READ transaction, which is closed
// before the chain is called. Every run is recorded in recon_runs: inserted
// as running, finished as clean, discrepancies, stale, or failed with the
// error.
package recon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	"go.opentelemetry.io/otel/attribute"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/indexer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// Kind is the kind of a discrepancy.
type Kind string

// Discrepancy kinds.
const (
	KindOnchainNoIntent    Kind = "onchain_no_intent"
	KindPostedNotOnchain   Kind = "posted_not_onchain"
	KindStuckSubmitted     Kind = "stuck_submitted"
	KindAmountMismatch     Kind = "amount_mismatch"
	KindWalletBalanceDrift Kind = "wallet_balance_drift"
	KindUnrecordedInflow   Kind = "unrecorded_inflow"
	// Batch-settlement channels (ADR-0007).
	KindChannelOverclaim      Kind = "channel_overclaim"
	KindChannelBalanceDrift   Kind = "channel_balance_drift"
	KindChannelUnknownDeposit Kind = "channel_unknown_deposit"
	// KindLedgerProjectionDrift: a row of the account balance projection
	// (ledger_account_balances, migration 00008) differs from the sum of
	// the account's entries.
	KindLedgerProjectionDrift Kind = "ledger_projection_drift"
)

// Defaults.
const (
	DefaultStuckMargin  = 5 * time.Minute
	DefaultPostGrace    = time.Minute
	DefaultMaxCursorLag = 15 * time.Minute
)

// ErrNoCursor: the indexer has not indexed this chain yet.
var ErrNoCursor = errors.New("recon: the indexer has no cursor for this chain (run `spendgate indexer run` first)")

// DB is the database surface a run needs (*pgxpool.Pool implements it).
type DB interface {
	store.DBTX
	store.TxBeginner
}

// Reconciler reconciles one network.
type Reconciler struct {
	DB      DB
	Network string // CAIP-2
	// Tokens are the assets whose wallet balances are compared.
	Tokens []common.Address
	// Chain reads token state at the cursor block's hash. Nil skips the
	// balance comparison and the authorizationState checks of posts.
	Chain finality.ContractCaller
	// StuckMargin is added to validBefore before an open signed intent
	// counts as stuck; zero means DefaultStuckMargin.
	StuckMargin time.Duration
	// PostGrace: a post without an indexed AuthorizationUsed is judged only
	// once the cursor block's timestamp is at least PostGrace past the post
	// (the poller may have seen a newer finalized head than the indexer; it
	// posted on a block no later than the post, by chain time, give or take
	// the clock skew PostGrace absorbs). Zero means DefaultPostGrace.
	PostGrace time.Duration
	// MaxCursorLag: a run whose cursor block is older than this (by Now) is
	// stale. Zero means DefaultMaxCursorLag.
	MaxCursorLag time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	Log *slog.Logger
}

// Window selects what a run checks. Blocks are inclusive; times are
// half-open [FromTime, ToTime). Use blocks or times, not both. The zero
// Window is everything up to the cursor.
type Window struct {
	FromBlock, ToBlock *uint64
	FromTime, ToTime   *time.Time
}

// Discrepancy is one finding.
type Discrepancy struct {
	ID       int64          `json:"id,omitempty"`
	Kind     Kind           `json:"kind"`
	IntentID *uuid.UUID     `json:"intent_id,omitempty"`
	ChainRef string         `json:"chain_ref,omitempty"`
	Details  map[string]any `json:"details"`
}

// Block is a block number and hash.
type Block struct {
	Number    uint64 `json:"number"`
	Hash      string `json:"hash"`
	Timestamp int64  `json:"timestamp"`
}

// Report is the result of a run, also stored in recon_runs.summary.
type Report struct {
	RunID     int64      `json:"run_id"`
	ChainID   int64      `json:"chain_id"`
	Network   string     `json:"network"`
	FromBlock uint64     `json:"from_block"`
	ToBlock   uint64     `json:"to_block"`
	FromTime  *time.Time `json:"from_time,omitempty"`
	ToTime    *time.Time `json:"to_time,omitempty"`
	// Cursor is the finalized block the run compared against.
	Cursor  Block `json:"cursor"`
	Checked struct {
		Events  int `json:"events"`
		Posts   int `json:"posts"`
		Intents int `json:"intents"`
		Wallets int `json:"wallets"`
	} `json:"checked"`
	// PendingPosts are posts without an indexed transfer that the run could
	// not judge: too recent for the cursor block (see Reconciler.PostGrace),
	// or, without a chain client, possibly executed before the start block.
	PendingPosts int `json:"pending_posts"`
	// BalancesChecked is false when the run had no chain client.
	BalancesChecked bool `json:"balances_checked"`
	// CursorLag is how old the cursor block was (seconds, by the run's
	// clock); Stale is CursorLag > Reconciler.MaxCursorLag.
	CursorLag     int64         `json:"cursor_lag_s"`
	Stale         bool          `json:"stale"`
	Status        string        `json:"status"`
	Discrepancies []Discrepancy `json:"discrepancies"`
}

// Clean reports whether the run found nothing and was not stale.
func (r Report) Clean() bool { return len(r.Discrepancies) == 0 && !r.Stale }

// Count returns the number of discrepancies of a kind.
func (r Report) Count(k Kind) int {
	n := 0
	for _, d := range r.Discrepancies {
		if d.Kind == k {
			n++
		}
	}
	return n
}

// Run reconciles the window and stores the run and its discrepancies. A run
// that fails is recorded as failed, with the error.
func (r *Reconciler) Run(ctx context.Context, w Window) (rep Report, err error) {
	ctx, span := telemetry.Start(ctx, "recon.run", attribute.String("spendgate.network", r.Network))
	defer func() {
		status := rep.Status
		if err != nil {
			status = "failed"
		}
		if status != "" {
			telemetry.ReconRuns.WithLabelValues(status).Inc()
		}
		span.SetAttributes(attribute.String("spendgate.recon.status", status),
			attribute.Int("spendgate.recon.discrepancies", len(rep.Discrepancies)))
		telemetry.End(span, err)
	}()
	return r.runRecorded(ctx, w)
}

func (r *Reconciler) runRecorded(ctx context.Context, w Window) (Report, error) {
	if (w.FromBlock != nil || w.ToBlock != nil) && (w.FromTime != nil || w.ToTime != nil) {
		return Report{}, errors.New("recon: give a block range or a time window, not both")
	}
	chainID, err := evm.GetEvmChainId(r.Network)
	if err != nil {
		return Report{}, err
	}
	rep := Report{ChainID: chainID.Int64(), Network: r.Network, FromTime: w.FromTime, ToTime: w.ToTime,
		Discrepancies: []Discrepancy{}}
	if err := r.DB.QueryRow(ctx, `
		INSERT INTO recon_runs (chain_id, network, time_from, time_to) VALUES ($1, $2, $3, $4) RETURNING id`,
		rep.ChainID, rep.Network, rep.FromTime, rep.ToTime).Scan(&rep.RunID); err != nil {
		return Report{}, fmt.Errorf("recon: record run: %w", err)
	}
	if err := r.run(ctx, w, chainID, &rep); err != nil {
		return Report{}, errors.Join(err, r.fail(ctx, rep.RunID, err))
	}
	return rep, nil
}

func (r *Reconciler) run(ctx context.Context, w Window, chainID *big.Int, rep *Report) error {
	s := &snapshot{r: r, chainID: chainID, rep: rep,
		inTransit: map[walletKey]*big.Int{}, postedAhead: map[walletKey]*big.Int{},
		pendingDeposits: map[walletKey]*big.Int{}}
	err := pgx.BeginTxFunc(ctx, r.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		c, ok, err := indexer.LoadCursor(ctx, tx, chainID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNoCursor
		}
		s.tx, s.cursor = tx, c
		return s.read(ctx, w)
	})
	s.tx = nil
	if err != nil {
		return err
	}
	// The chain is read at the cursor block's hash after the snapshot
	// transaction is closed: it would otherwise stay open (a pool connection
	// and the vacuum horizon) during one eth_call per post and wallet.
	if err := s.judgePosts(ctx); err != nil {
		return err
	}
	if err := s.judgeBalances(ctx); err != nil {
		return err
	}
	if err := s.judgeChannels(ctx); err != nil {
		return err
	}
	rep.CursorLag = r.now().Unix() - s.cursorT
	rep.Stale = rep.CursorLag > int64(r.maxCursorLag()/time.Second)
	return r.finish(ctx, rep)
}

// snapshot is one run over one database snapshot.
type snapshot struct {
	r       *Reconciler
	tx      pgx.Tx // nil once the snapshot is read
	chainID *big.Int
	cursor  indexer.Cursor
	cursorT int64 // cursor block timestamp
	startT  int64 // start block timestamp
	rep     *Report
	// Read from the snapshot, judged against the chain afterwards.
	posts    []post
	balances []ledgerBalance
	channels []channelRow
	// Drift adjustments per (agent, token).
	inTransit, postedAhead map[walletKey]*big.Int
	// pendingDeposits: channel deposits reserved in the ledger (no longer
	// available) whose authorization is not used at the cursor.
	pendingDeposits map[walletKey]*big.Int
}

type walletKey struct {
	agent uuid.UUID
	token common.Address
}

// read runs the database checks and collects what the chain checks need.
func (s *snapshot) read(ctx context.Context, w Window) error {
	if err := s.tx.QueryRow(ctx, `SELECT timestamp FROM chain_blocks WHERE chain_id = $1 AND number = $2`,
		s.chainID.Int64(), int64(s.cursor.Number)).Scan(&s.cursorT); err != nil { // #nosec G115 -- block numbers fit in int64
		return fmt.Errorf("recon: cursor block: %w", err)
	}
	if err := s.tx.QueryRow(ctx, `SELECT timestamp FROM chain_blocks WHERE chain_id = $1 AND number = $2`,
		s.chainID.Int64(), int64(s.cursor.Start)).Scan(&s.startT); err != nil { // #nosec G115
		return fmt.Errorf("recon: start block: %w", err)
	}
	s.rep.Cursor = Block{Number: s.cursor.Number, Hash: s.cursor.Hash.Hex(), Timestamp: s.cursorT}
	if err := s.resolveRange(ctx, w); err != nil {
		return err
	}
	for _, check := range []func(context.Context) error{
		s.authorizations, s.plainOutflows, s.inflows, s.readPosts, s.stuck, s.readBalances, s.readChannels,
		s.projection,
	} {
		if err := check(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *snapshot) resolveRange(ctx context.Context, w Window) error {
	s.rep.FromBlock, s.rep.ToBlock = 0, s.cursor.Number
	if w.FromBlock != nil {
		s.rep.FromBlock = *w.FromBlock
	}
	if w.ToBlock != nil {
		s.rep.ToBlock = min(*w.ToBlock, s.cursor.Number)
	}
	if w.FromTime != nil {
		var n pgtype.Int8
		if err := s.tx.QueryRow(ctx, `
			SELECT min(number) FROM chain_blocks WHERE chain_id = $1 AND finalized AND timestamp >= $2 AND number <= $3`,
			s.chainID.Int64(), w.FromTime.Unix(), int64(s.cursor.Number)).Scan(&n); err != nil { // #nosec G115
			return fmt.Errorf("recon: resolve from: %w", err)
		}
		s.rep.FromBlock = s.cursor.Number + 1 // nothing indexed at or after FromTime
		if n.Valid {
			s.rep.FromBlock = uint64(n.Int64) // #nosec G115 -- CHECK number >= 0
		}
	}
	if w.ToTime != nil {
		var n pgtype.Int8
		if err := s.tx.QueryRow(ctx, `
			SELECT max(number) FROM chain_blocks WHERE chain_id = $1 AND finalized AND timestamp < $2 AND number <= $3`,
			s.chainID.Int64(), w.ToTime.Unix(), int64(s.cursor.Number)).Scan(&n); err != nil { // #nosec G115
			return fmt.Errorf("recon: resolve to: %w", err)
		}
		s.rep.ToBlock = 0
		if n.Valid {
			s.rep.ToBlock = uint64(n.Int64) // #nosec G115 -- CHECK number >= 0
		} else {
			s.rep.FromBlock = 1 // empty range
		}
	}
	return nil
}

func (s *snapshot) add(d Discrepancy) {
	if d.Details == nil {
		d.Details = map[string]any{}
	}
	s.rep.Discrepancies = append(s.rep.Discrepancies, d)
}

func (s *snapshot) ref(tx []byte, logIndex int64) string {
	return indexer.EventRef(s.chainID, common.BytesToHash(tx), uint(logIndex)) // #nosec G115 -- CHECK log_index >= 0
}

// authorizations checks every AuthorizationUsed in range: is there a live
// intent behind it, and did the transfer match it (onchain_no_intent,
// amount_mismatch)? It also collects in-transit amounts for the balance
// check, over every finalized event up to the cursor.
func (s *snapshot) authorizations(ctx context.Context) error {
	rows, err := s.tx.Query(ctx, `
		SELECT u.tx_hash, u.log_index, u.block_number, u.token, u.authorizer, u.nonce,
		       i.id, i.agent_id, i.amount, i.pay_to, i.asset, i.state, a.signature IS NOT NULL,
		       EXISTS (SELECT 1 FROM ledger_transactions l WHERE l.intent_id = i.id AND l.kind = 'hold')
		         AND NOT EXISTS (SELECT 1 FROM ledger_transactions l WHERE l.intent_id = i.id AND l.kind IN ('post', 'void')),
		       t.log_index, t.to_addr, t.value, d.id IS NOT NULL, d.amount, d.collector
		FROM chain_events u
		LEFT JOIN channel_deposits d ON d.from_addr = u.authorizer AND d.nonce = u.nonce AND d.signature IS NOT NULL
		LEFT JOIN authorizations a ON a.from_addr = u.authorizer AND a.nonce = u.nonce
		LEFT JOIN payment_intents i ON i.id = a.intent_id AND i.network = $3
		LEFT JOIN LATERAL (
		    SELECT t.log_index, t.to_addr, t.value FROM chain_events t
		    WHERE t.chain_id = u.chain_id AND t.tx_hash = u.tx_hash AND t.kind = 'transfer'
		      AND t.token = u.token AND t.from_addr = u.authorizer AND t.log_index > u.log_index
		    ORDER BY t.log_index LIMIT 1) t ON true
		WHERE u.chain_id = $1 AND u.kind = 'authorization_used' AND u.block_number <= $2
		ORDER BY u.block_number, u.log_index`,
		s.chainID.Int64(), int64(s.cursor.Number), s.r.Network) // #nosec G115
	if err != nil {
		return fmt.Errorf("recon: authorization events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			txHash, token, authorizer, nonce []byte
			logIndex, block                  int64
			intentID, agentID                pgtype.UUID
			amount, value                    pgtype.Numeric
			payTo, asset, to                 []byte
			state                            pgtype.Text
			signed, openHold                 pgtype.Bool
			tLog                             pgtype.Int8
			isDeposit                        bool
			depAmount                        pgtype.Numeric
			collector                        []byte
		)
		if err := rows.Scan(&txHash, &logIndex, &block, &token, &authorizer, &nonce, &intentID, &agentID, &amount,
			&payTo, &asset, &state, &signed, &openHold, &tLog, &to, &value, &isDeposit, &depAmount, &collector); err != nil {
			return fmt.Errorf("recon: authorization events: %w", err)
		}
		var transferValue *big.Int
		if value.Valid {
			if transferValue, err = store.BigInt(value); err != nil {
				return err
			}
		}
		// In transit: left the wallet onchain, still held in the ledger.
		if intentID.Valid && openHold.Valid && openHold.Bool && transferValue != nil {
			k := walletKey{agent: agentID.Bytes, token: common.BytesToAddress(token)}
			addTo(s.inTransit, k, transferValue)
		}
		if uint64(block) < s.rep.FromBlock || uint64(block) > s.rep.ToBlock { // #nosec G115 -- CHECK >= 0
			continue
		}
		s.rep.Checked.Events++
		ref := s.ref(txHash, logIndex)
		details := map[string]any{
			"block": block, "tx_hash": hexOf(txHash), "authorizer": addrOf(authorizer), "nonce": hexOf(nonce),
			"token": addrOf(token),
		}
		if transferValue != nil {
			details["transfer_to"], details["transfer_value"] = addrOf(to), transferValue.String()
		}
		if isDeposit {
			// A channel deposit (ADR-0007): the collector receives the
			// reserved amount.
			want, err := store.BigInt(depAmount)
			if err != nil {
				return err
			}
			if transferValue == nil || transferValue.Cmp(want) != 0 || common.BytesToAddress(to) != common.BytesToAddress(collector) {
				details["mismatch"] = "channel deposit"
				details["deposit_amount"], details["deposit_collector"] = want.String(), addrOf(collector)
				s.add(Discrepancy{Kind: KindAmountMismatch, ChainRef: ref, Details: details})
			}
			continue
		}
		if !intentID.Valid || !signed.Bool {
			details["reason"] = "no signed authorization of an intent on this network has this (from, nonce)"
			s.add(Discrepancy{Kind: KindOnchainNoIntent, ChainRef: ref, Details: details})
			continue
		}
		id := uuid.UUID(intentID.Bytes)
		if state.String == "voided" || state.String == "failed" || state.String == "expired" {
			details["reason"] = "the intent is " + state.String + " in the ledger, but its authorization was used onchain"
			s.add(Discrepancy{Kind: KindOnchainNoIntent, IntentID: &id, ChainRef: ref, Details: details})
			continue
		}
		want, err := store.BigInt(amount)
		if err != nil {
			return err
		}
		var problems []string
		if transferValue == nil {
			problems = append(problems, "no Transfer from the authorizer follows the AuthorizationUsed")
		} else {
			if transferValue.Cmp(want) != 0 {
				problems = append(problems, "amount")
			}
			if common.BytesToAddress(to) != common.BytesToAddress(payTo) {
				problems = append(problems, "payee")
			}
		}
		if common.BytesToAddress(token) != common.BytesToAddress(asset) {
			problems = append(problems, "asset")
		}
		if len(problems) > 0 {
			details["mismatch"] = strings.Join(problems, ",")
			details["intent_amount"], details["intent_pay_to"], details["intent_asset"] = want.String(), addrOf(payTo), addrOf(asset)
			s.add(Discrepancy{Kind: KindAmountMismatch, IntentID: &id, ChainRef: ref, Details: details})
		}
	}
	return rows.Err()
}

// plainOutflows: tokens left an agent wallet without an EIP-3009
// authorization (onchain_no_intent). A transfer is authorized when it is the
// one an AuthorizationUsed pairs with: the first transfer of the same token
// from the authorizer after it in the same transaction (the transfer
// amount_mismatch compares). Another transfer in a batch with an
// authorization is still reported. Zero-value transfers move nothing and
// anyone can emit them from any address (transferFrom of 0 needs no
// allowance; "address poisoning"), so they are ignored.
func (s *snapshot) plainOutflows(ctx context.Context) error {
	rows, err := s.tx.Query(ctx, `
		SELECT t.tx_hash, t.log_index, t.block_number, t.token, t.from_addr, t.to_addr, t.value
		FROM chain_events t JOIN agents ag ON ag.wallet_address = t.from_addr
		WHERE t.chain_id = $1 AND t.kind = 'transfer' AND t.block_number BETWEEN $2 AND $3
		  AND t.from_addr <> t.to_addr AND t.value > 0
		  AND NOT EXISTS (
		      SELECT 1 FROM chain_events u
		      WHERE u.chain_id = t.chain_id AND u.tx_hash = t.tx_hash AND u.kind = 'authorization_used'
		        AND u.authorizer = t.from_addr AND u.token = t.token AND u.log_index < t.log_index
		        AND NOT EXISTS (SELECT 1 FROM chain_events p
		                        WHERE p.chain_id = t.chain_id AND p.tx_hash = t.tx_hash AND p.kind = 'transfer'
		                          AND p.token = t.token AND p.from_addr = t.from_addr
		                          AND p.log_index > u.log_index AND p.log_index < t.log_index))
		ORDER BY t.block_number, t.log_index`,
		s.chainID.Int64(), int64(s.rep.FromBlock), int64(s.rep.ToBlock)) // #nosec G115
	if err != nil {
		return fmt.Errorf("recon: outflows: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			txHash, token, from, to []byte
			logIndex, block         int64
			value                   pgtype.Numeric
		)
		if err := rows.Scan(&txHash, &logIndex, &block, &token, &from, &to, &value); err != nil {
			return err
		}
		v, err := store.BigInt(value)
		if err != nil {
			return err
		}
		s.rep.Checked.Events++
		s.add(Discrepancy{Kind: KindOnchainNoIntent, ChainRef: s.ref(txHash, logIndex), Details: map[string]any{
			"reason": "transfer out of an agent wallet without an EIP-3009 authorization",
			"block":  block, "tx_hash": hexOf(txHash), "token": addrOf(token), "from": addrOf(from), "to": addrOf(to),
			"value": v.String(),
		}})
	}
	return rows.Err()
}

// inflows: transfers into an agent wallet the ledger has not recorded as a
// deposit (unrecorded_inflow).
func (s *snapshot) inflows(ctx context.Context) error {
	rows, err := s.tx.Query(ctx, `
		SELECT t.tx_hash, t.log_index, t.block_number, t.token, t.from_addr, t.to_addr, t.value,
		       EXISTS (SELECT 1 FROM ledger_transactions l
		               WHERE l.external_ref = 'chain:' || $1::bigint || ':0x' || encode(t.tx_hash, 'hex') || ':' || t.log_index)
		FROM chain_events t JOIN agents ag ON ag.wallet_address = t.to_addr
		WHERE t.chain_id = $1 AND t.kind = 'transfer' AND t.block_number BETWEEN $2 AND $3
		  AND t.from_addr <> t.to_addr AND t.value > 0
		  -- Channel refunds and withdrawals are booked as channel_refund
		  -- (checked against the contract by channelsDB/judgeChannels).
		  AND t.from_addr NOT IN ($4, $5)
		ORDER BY t.block_number, t.log_index`,
		s.chainID.Int64(), int64(s.rep.FromBlock), int64(s.rep.ToBlock), // #nosec G115
		channels.ContractAddress.Bytes(), channels.CollectorAddress.Bytes())
	if err != nil {
		return fmt.Errorf("recon: inflows: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			txHash, token, from, to []byte
			logIndex, block         int64
			value                   pgtype.Numeric
			recorded                bool
		)
		if err := rows.Scan(&txHash, &logIndex, &block, &token, &from, &to, &value, &recorded); err != nil {
			return err
		}
		s.rep.Checked.Events++
		if recorded {
			continue
		}
		v, err := store.BigInt(value)
		if err != nil {
			return err
		}
		s.add(Discrepancy{Kind: KindUnrecordedInflow, ChainRef: s.ref(txHash, logIndex), Details: map[string]any{
			"reason": "transfer into an agent wallet with no ledger deposit (external_ref " + s.ref(txHash, logIndex) + ")",
			"block":  block, "tx_hash": hexOf(txHash), "token": addrOf(token), "from": addrOf(from), "to": addrOf(to),
			"value": v.String(),
		}})
	}
	return rows.Err()
}

type post struct {
	intentID    uuid.UUID
	agentID     uuid.UUID
	token       common.Address
	from        common.Address
	nonce       [32]byte
	validAfter  int64
	validBefore int64
	amount      *big.Int
	createdAt   time.Time
	ref         string
	canceled    bool
}

// readPosts collects the ledger posts without a finalized AuthorizationUsed
// (judged by judgePosts).
func (s *snapshot) readPosts(ctx context.Context) error {
	if err := s.tx.QueryRow(ctx, `
		SELECT count(*) FROM ledger_transactions l JOIN payment_intents i ON i.id = l.intent_id
		WHERE l.kind = 'post' AND i.network = $1
		  AND ($2::timestamptz IS NULL OR l.created_at >= $2) AND ($3::timestamptz IS NULL OR l.created_at < $3)`,
		s.r.Network, s.rep.FromTime, s.rep.ToTime).Scan(&s.rep.Checked.Posts); err != nil {
		return fmt.Errorf("recon: count posts: %w", err)
	}
	rows, err := s.tx.Query(ctx, `
		SELECT l.intent_id, i.agent_id, i.asset, a.from_addr, a.nonce, a.valid_after, a.valid_before, i.amount, l.created_at, l.external_ref,
		       EXISTS (SELECT 1 FROM chain_events c WHERE c.chain_id = $1 AND c.kind = 'authorization_canceled'
		               AND c.authorizer = a.from_addr AND c.nonce = a.nonce AND c.block_number <= $2)
		FROM ledger_transactions l
		JOIN payment_intents i ON i.id = l.intent_id
		JOIN authorizations a ON a.intent_id = i.id
		WHERE l.kind = 'post' AND i.network = $3
		  AND NOT EXISTS (SELECT 1 FROM chain_events u WHERE u.chain_id = $1 AND u.kind = 'authorization_used'
		                  AND u.authorizer = a.from_addr AND u.nonce = a.nonce AND u.block_number <= $2)
		ORDER BY l.created_at`,
		s.chainID.Int64(), int64(s.cursor.Number), s.r.Network) // #nosec G115
	if err != nil {
		return fmt.Errorf("recon: posts: %w", err)
	}
	for rows.Next() {
		var (
			p                  post
			token, from, nonce []byte
			amount             pgtype.Numeric
			intentID, agentID  uuid.UUID
			validAfter         int64
			validBefore        int64
			createdAt          time.Time
			ref                string
			canceled           bool
		)
		if err := rows.Scan(&intentID, &agentID, &token, &from, &nonce, &validAfter, &validBefore, &amount, &createdAt, &ref, &canceled); err != nil {
			rows.Close()
			return err
		}
		v, err := store.BigInt(amount)
		if err != nil {
			rows.Close()
			return err
		}
		p = post{intentID: intentID, agentID: agentID, token: common.BytesToAddress(token), from: common.BytesToAddress(from),
			validAfter: validAfter, validBefore: validBefore, amount: v, createdAt: createdAt, ref: ref, canceled: canceled}
		copy(p.nonce[:], nonce)
		s.posts = append(s.posts, p)
	}
	rows.Close()
	return rows.Err()
}

// judgePosts reports the posts read by readPosts (posted_not_onchain) and
// collects posted_ahead for the balance check.
func (s *snapshot) judgePosts(ctx context.Context) error {
	grace := s.r.postGrace()
	for _, p := range s.posts {
		inWindow := (s.rep.FromTime == nil || !p.createdAt.Before(*s.rep.FromTime)) &&
			(s.rep.ToTime == nil || p.createdAt.Before(*s.rep.ToTime))
		// validBefore at or before the start block: the authorization could
		// only execute before indexing began, so no event is expected.
		preStart := p.validBefore <= s.startT
		// Was the authorization consumed (used or canceled) at the cursor
		// block? Pre-start posts outside the window are not asked (one call
		// per post of the whole history otherwise).
		consumed, known := false, false
		if s.r.Chain != nil && (!preStart || inWindow) {
			used, err := s.authorizationState(ctx, p.token, p.from, p.nonce)
			if err != nil {
				return err
			}
			consumed, known = used, true
		}
		if preStart && (consumed || !inWindow) {
			continue // executed before the start block (in the balance), or not checked
		}
		if known && !consumed {
			// Not in the chain at the cursor block: the ledger is ahead.
			addTo(s.postedAhead, walletKey{agent: p.agentID, token: p.token}, p.amount)
		}
		if !inWindow {
			continue
		}
		id := p.intentID
		details := map[string]any{
			"external_ref": p.ref, "from": p.from.Hex(), "nonce": hexOf(p.nonce[:]), "amount": p.amount.String(),
			"posted_at": p.createdAt.UTC().Format(time.RFC3339Nano), "cursor_block": s.cursor.Number,
		}
		covered := p.validAfter >= s.startT // the transfer cannot predate the indexer's start
		// The poller posted on a finalized block no later than the post (by
		// chain time); once the cursor block is past the post, that block is
		// indexed. Wall-clock progress of the cursor (updated_at) says
		// nothing while the indexer catches up.
		judgeable := s.cursorT >= p.createdAt.Add(grace).Unix()
		switch {
		case p.canceled:
			details["reason"] = "the authorization was canceled onchain, not used"
		case known && consumed && covered:
			details["reason"] = "authorizationState is true at the cursor block, but no AuthorizationUsed was indexed"
		case known && consumed:
			continue // used before the indexer's start block
		case preStart && known:
			details["reason"] = "the authorization expired before the indexer's start block and is unused at the cursor block: it can never execute"
			details["valid_before"] = p.validBefore
		case preStart || !judgeable || (!known && !covered):
			// Too recent, or (offline) possibly executed before the start.
			s.rep.PendingPosts++
			continue
		default:
			details["reason"] = "no AuthorizationUsed for this authorization in the finalized chain"
		}
		s.add(Discrepancy{Kind: KindPostedNotOnchain, IntentID: &id,
			ChainRef: payments.SettlementRef(s.chainID, p.from, p.nonce), Details: details})
	}
	return nil
}

// stuck: signed intents still open past validBefore + margin, by the
// cursor block's clock (stuck_submitted).
func (s *snapshot) stuck(ctx context.Context) error {
	rows, err := s.tx.Query(ctx, `
		SELECT i.id, i.state, a.valid_before, i.created_at, i.amount
		FROM payment_intents i JOIN authorizations a ON a.intent_id = i.id
		WHERE i.network = $1
		  AND (i.state IN ('submitted', 'cancelling') OR (i.state = 'authorized' AND a.signature IS NOT NULL))
		  AND ($2::timestamptz IS NULL OR i.created_at >= $2) AND ($3::timestamptz IS NULL OR i.created_at < $3)
		ORDER BY i.created_at`, s.r.Network, s.rep.FromTime, s.rep.ToTime)
	if err != nil {
		return fmt.Errorf("recon: open intents: %w", err)
	}
	defer rows.Close()
	margin := int64(s.r.stuckMargin() / time.Second)
	for rows.Next() {
		var (
			id          uuid.UUID
			state       string
			validBefore int64
			createdAt   time.Time
			amount      pgtype.Numeric
		)
		if err := rows.Scan(&id, &state, &validBefore, &createdAt, &amount); err != nil {
			return err
		}
		s.rep.Checked.Intents++
		if s.cursorT < validBefore+margin {
			continue
		}
		v, err := store.BigInt(amount)
		if err != nil {
			return err
		}
		s.add(Discrepancy{Kind: KindStuckSubmitted, IntentID: &id, Details: map[string]any{
			"state": state, "valid_before": validBefore, "margin_s": margin, "cursor_block": s.cursor.Number,
			"cursor_timestamp": s.cursorT, "amount": v.String(), "created_at": createdAt.UTC().Format(time.RFC3339Nano),
			"reason": "signed intent still open past validBefore + margin at the finalized cursor block: the finality poller should have settled or voided it",
		}})
	}
	return rows.Err()
}

// projection checks the account balance projection against the entries of
// the network's accounts, on the run's snapshot (ledger_projection_drift).
func (s *snapshot) projection(ctx context.Context) error {
	drift, err := ledger.CheckProjection(ctx, s.tx, s.r.Network)
	if err != nil {
		return err
	}
	for _, d := range drift {
		details := map[string]any{
			"account": d.Account, "token": strings.ToLower(d.Asset.Token.Hex()), "missing": d.Missing,
			"projected": d.Projected.String(), "projected_entries": d.ProjectedEntries,
			"ledger": d.Ledger.String(), "ledger_entries": d.LedgerEntries,
		}
		s.add(Discrepancy{Kind: KindLedgerProjectionDrift, Details: details})
	}
	return nil
}

type ledgerBalance struct {
	token       common.Address
	agent       uuid.UUID
	wallet      common.Address
	avail, held *big.Int
}

// readBalances reads every agent wallet's ledger balances per token (judged
// by judgeBalances).
func (s *snapshot) readBalances(ctx context.Context) error {
	if s.r.Chain == nil || len(s.r.Tokens) == 0 {
		return nil
	}
	for _, token := range s.r.Tokens {
		asset := ledger.Asset{Network: s.r.Network, Token: token}
		rows, err := s.tx.Query(ctx, `
			SELECT ag.id, ag.wallet_address,
			  coalesce((SELECT sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END)
			            FROM ledger_entries e JOIN ledger_accounts la ON la.id = e.account_id
			            WHERE la.code = 'wallet:0x' || encode(ag.wallet_address, 'hex') AND la.network = $1 AND la.asset = $2), 0),
			  coalesce((SELECT sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END)
			            FROM ledger_entries e JOIN ledger_accounts la ON la.id = e.account_id
			            WHERE la.code = 'held:' || ag.id::text AND la.network = $1 AND la.asset = $2), 0)
			FROM agents ag ORDER BY ag.created_at, ag.id`, asset.Network, asset.Token.Bytes())
		if err != nil {
			return fmt.Errorf("recon: ledger balances: %w", err)
		}
		for rows.Next() {
			var (
				b      = ledgerBalance{token: token}
				w      []byte
				av, he pgtype.Numeric
			)
			if err := rows.Scan(&b.agent, &w, &av, &he); err != nil {
				rows.Close()
				return err
			}
			b.wallet = common.BytesToAddress(w)
			if b.avail, err = store.BigInt(av); err != nil {
				rows.Close()
				return err
			}
			if b.held, err = store.BigInt(he); err != nil {
				rows.Close()
				return err
			}
			s.balances = append(s.balances, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

// judgeBalances compares every agent wallet's token balance at the cursor
// block with the ledger (wallet_balance_drift).
func (s *snapshot) judgeBalances(ctx context.Context) error {
	if s.r.Chain == nil || len(s.r.Tokens) == 0 {
		return nil
	}
	s.rep.BalancesChecked = true
	for _, r := range s.balances {
		onchain, err := s.balanceOf(ctx, r.token, r.wallet)
		if err != nil {
			return err
		}
		s.rep.Checked.Wallets++
		k := walletKey{agent: r.agent, token: r.token}
		expected := new(big.Int).Add(r.avail, r.held)
		expected.Sub(expected, orZero(s.inTransit[k]))
		expected.Add(expected, orZero(s.postedAhead[k]))
		expected.Add(expected, orZero(s.pendingDeposits[k]))
		if onchain.Cmp(expected) == 0 {
			continue
		}
		s.add(Discrepancy{Kind: KindWalletBalanceDrift,
			ChainRef: fmt.Sprintf("wallet:%s:%s@%d", s.chainID, strings.ToLower(r.wallet.Hex()), s.cursor.Number),
			Details: map[string]any{
				"agent_id": r.agent.String(), "wallet": r.wallet.Hex(), "token": r.token.Hex(),
				"onchain": onchain.String(), "ledger_wallet": r.avail.String(), "ledger_held": r.held.String(),
				"in_transit": orZero(s.inTransit[k]).String(), "posted_ahead": orZero(s.postedAhead[k]).String(),
				"pending_channel_deposits": orZero(s.pendingDeposits[k]).String(),
				"expected":                 expected.String(), "drift": new(big.Int).Sub(onchain, expected).String(),
				"cursor_block": s.cursor.Number,
			}})
	}
	return nil
}

var tokenABI = func() abi.ABI {
	a, err := abi.JSON(strings.NewReader(`[
	 {"type":"function","name":"balanceOf","stateMutability":"view","inputs":[{"name":"a","type":"address"}],"outputs":[{"name":"","type":"uint256"}]},
	 {"type":"function","name":"authorizationState","stateMutability":"view","inputs":[{"name":"a","type":"address"},{"name":"n","type":"bytes32"}],"outputs":[{"name":"","type":"bool"}]}
	]`))
	if err != nil {
		panic(err)
	}
	return a
}()

func (s *snapshot) call(ctx context.Context, token common.Address, method string, args ...any) ([]any, error) {
	data, err := tokenABI.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	raw, err := s.r.Chain.CallContractAtHash(ctx, ethereum.CallMsg{To: &token, Data: data}, s.cursor.Hash)
	if err != nil {
		return nil, fmt.Errorf("recon: %s at block %d (%s): %w", method, s.cursor.Number, s.cursor.Hash, err)
	}
	out, err := tokenABI.Unpack(method, raw)
	if err != nil {
		return nil, fmt.Errorf("recon: unpack %s of %s: %w", method, token, err)
	}
	if len(out) != 1 {
		return nil, fmt.Errorf("recon: %s of %s returned %d values", method, token, len(out))
	}
	return out, nil
}

func (s *snapshot) balanceOf(ctx context.Context, token, wallet common.Address) (*big.Int, error) {
	out, err := s.call(ctx, token, "balanceOf", wallet)
	if err != nil {
		return nil, err
	}
	v, ok := out[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("recon: balanceOf returned %T", out[0])
	}
	return v, nil
}

func (s *snapshot) authorizationState(ctx context.Context, token, from common.Address, nonce [32]byte) (bool, error) {
	out, err := s.call(ctx, token, "authorizationState", from, nonce)
	if err != nil {
		return false, err
	}
	v, ok := out[0].(bool)
	if !ok {
		return false, fmt.Errorf("recon: authorizationState returned %T", out[0])
	}
	return v, nil
}

// finish records the discrepancies and finishes the run.
func (r *Reconciler) finish(ctx context.Context, rep *Report) error {
	switch {
	case len(rep.Discrepancies) > 0:
		rep.Status = "discrepancies"
	case rep.Stale:
		rep.Status = "stale"
	default:
		rep.Status = "clean"
	}
	return store.InTx(ctx, r.DB, func(tx pgx.Tx) error {
		for i := range rep.Discrepancies {
			d := &rep.Discrepancies[i]
			details, err := json.Marshal(d.Details)
			if err != nil {
				return err
			}
			var ref *string
			if d.ChainRef != "" {
				ref = &d.ChainRef
			}
			if err := tx.QueryRow(ctx, `
				INSERT INTO recon_discrepancies (run_id, kind, intent_id, chain_ref, details)
				VALUES ($1, $2, $3, $4, $5) RETURNING id`, rep.RunID, d.Kind, d.IntentID, ref, details).Scan(&d.ID); err != nil {
				return fmt.Errorf("recon: record discrepancy: %w", err)
			}
		}
		summary, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE recon_runs SET status = $2, finished_at = now(), summary = $3,
			       range_from = $4, range_to = $5, cursor_number = $6, cursor_hash = $7
			WHERE id = $1 AND status = 'running'`,
			rep.RunID, rep.Status, summary, int64(rep.FromBlock), int64(rep.ToBlock), // #nosec G115 -- block numbers fit in int64
			int64(rep.Cursor.Number), common.HexToHash(rep.Cursor.Hash).Bytes()) // #nosec G115
		if err != nil {
			return fmt.Errorf("recon: finish run: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("recon: run %d is no longer running", rep.RunID)
		}
		return nil
	})
}

// fail records a run that stopped with cause (also when ctx was canceled).
func (r *Reconciler) fail(ctx context.Context, runID int64, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := r.DB.Exec(ctx, `
		UPDATE recon_runs SET status = 'failed', finished_at = now(), error = $2 WHERE id = $1 AND status = 'running'`,
		runID, cause.Error()); err != nil {
		return fmt.Errorf("recon: record failed run %d: %w", runID, err)
	}
	return nil
}

// ErrNotFound: no unresolved discrepancy with that id.
var ErrNotFound = errors.New("recon: no unresolved discrepancy with that id")

// Resolve marks a discrepancy resolved (after an operator dealt with it).
func Resolve(ctx context.Context, q store.DBTX, id int64) error {
	tag, err := q.Exec(ctx, `UPDATE recon_discrepancies SET resolved_at = now() WHERE id = $1 AND resolved_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("recon: resolve %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *Reconciler) stuckMargin() time.Duration {
	if r.StuckMargin > 0 {
		return r.StuckMargin
	}
	return DefaultStuckMargin
}

func (r *Reconciler) maxCursorLag() time.Duration {
	if r.MaxCursorLag > 0 {
		return r.MaxCursorLag
	}
	return DefaultMaxCursorLag
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reconciler) postGrace() time.Duration {
	if r.PostGrace > 0 {
		return r.PostGrace
	}
	return DefaultPostGrace
}

func addTo(m map[walletKey]*big.Int, k walletKey, v *big.Int) {
	if m[k] == nil {
		m[k] = new(big.Int)
	}
	m[k].Add(m[k], v)
}

func orZero(v *big.Int) *big.Int {
	if v == nil {
		return new(big.Int)
	}
	return v
}

func hexOf(b []byte) string  { return "0x" + common.Bytes2Hex(b) }
func addrOf(b []byte) string { return common.BytesToAddress(b).Hex() }
