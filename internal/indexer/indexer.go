// Package indexer copies the token events of the agents' wallets from
// finalized blocks into Postgres, for the reconciler (internal/recon).
//
// Each tick:
//
//  1. reads the finalized head (finality.Head: the "finalized" tag), from one
//     RPC or, with a Quorum source, from two that must agree on the hash at
//     the lower of their two heads (else the indexer halts);
//  2. refuses a finalized head below the cursor (a lagging backend: the tick
//     fails, nothing halts), then checks I8: the block stored at the cursor
//     still has the same hash on the node (on both nodes with a quorum). A
//     different hash, confirmed by asking the same node again for its
//     finalized head and the block, means the node is on another chain or a
//     finalized block was reverted: the indexer halts (Halted reports the
//     error; Finalized stops answering, so a finality poller that reads its
//     head from the indexer stops too) until an operator looks at it;
//  3. fetches AuthorizationUsed, AuthorizationCanceled and Transfer logs of
//     the configured tokens that involve an agent wallet, in ranges of at most
//     MaxRange blocks (halved and retried when eth_getLogs fails, as providers
//     cap ranges and result counts) and at most MaxRangesPerTick ranges per
//     tick, up to the finalized head. Every log must be one the query asked
//     for (token, block range, topics) and carry the hash of the header the
//     RPC returns for its height; with a quorum, the blocks that become rows
//     must be the quorum RPC's blocks too. For each range it commits the
//     events, their blocks, the deposits (RecordDeposits) and the cursor in
//     one database transaction. The cursor is a compare-and-set and the
//     database refuses to move it backwards or to change the hash at a height;
//  4. watches the finalized head: if its number has not increased for
//     StallAfter (by the injected clock), the tick reports Stalled and logs an
//     error once per stall (Polygon PoS milestones stopped for 10-15 minutes
//     in September 2025). It also watches the cursor: below the head and not
//     advancing for StallAfter (eth_getLogs failing every tick, for example),
//     the tick reports Behind and logs an error once;
//  5. optionally (Staging) records the blocks above the finalized head, up to
//     StagingDepth, with their events, checking parent_hash continuity. A
//     staged block whose hash the node no longer reports was reorged out: it
//     and every staged block above it are deleted with their events. Staging
//     is for observing reorgs and for early warning; nothing in it reaches
//     the ledger, which follows finalized blocks only (ADR-0006).
//
// Halted, Status and Finalized never wait for a tick in progress: a tick's
// RPC and database calls do not hold the lock they read. A tick is bounded by
// TickTimeout.
//
// Deposits: with RecordDeposits, a finalized Transfer into an agent wallet
// from an address that is not an agent wallet is recorded in the ledger as
// Fund with external_ref chain:{chainId}:0x{tx}:{logIndex} (EventRef), in the
// transaction that indexes it. This replaces `spendgate fund` for deposits
// made after the indexer's start block.
//
// The indexer also sets payment_intents.tx_hash of the intent whose
// authorization (from, nonce) an indexed AuthorizationUsed consumed.
package indexer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	"go.opentelemetry.io/otel/attribute"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// Event signatures (topic 0).
var (
	TopicTransfer              = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	TopicAuthorizationUsed     = crypto.Keccak256Hash([]byte("AuthorizationUsed(address,bytes32)"))
	TopicAuthorizationCanceled = crypto.Keccak256Hash([]byte("AuthorizationCanceled(address,bytes32)"))
)

// Kind is the kind of an indexed event (chain_events.kind).
type Kind string

// Event kinds.
const (
	KindAuthorizationUsed     Kind = "authorization_used"
	KindAuthorizationCanceled Kind = "authorization_canceled"
	KindTransfer              Kind = "transfer"
)

// Errors. A halt (ErrFinalizedHashMismatch, ErrQuorumMismatch) is sticky:
// every later Tick returns it.
var (
	ErrFinalizedHashMismatch = errors.New("indexer: I8 violated: the node reports another hash for a stored finalized block")
	ErrQuorumMismatch        = errors.New("indexer: RPC quorum disagrees on a finalized block hash")
	ErrFinalityRegressed     = errors.New("indexer: finalized head is below the indexed cursor")
	ErrCursorMoved           = errors.New("indexer: cursor was moved by another indexer")
	ErrInconsistentLogs      = errors.New("indexer: RPC returned a log the query did not ask for or that does not belong to the canonical block")
	// ErrNotVerified: Finalized was called before the indexer verified a
	// finalized block (at start, until the first tick checks the cursor).
	ErrNotVerified = errors.New("indexer: no finalized block verified yet")
)

// errLogsQuery marks an eth_getLogs failure; a smaller range may succeed.
var errLogsQuery = errors.New("indexer: eth_getLogs failed")

// Chain is the RPC surface the indexer reads (*ethclient.Client implements it).
type Chain interface {
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error)
}

// Source is one RPC: where the finalized head comes from, and the chain
// behind it.
type Source struct {
	Name  string // for logs, e.g. "primary"; never the URL
	Head  finality.Head
	Chain Chain
}

// DB is the database surface the indexer needs (*pgxpool.Pool implements it).
type DB interface {
	store.DBTX
	store.TxBeginner
}

// Defaults and limits.
const (
	DefaultInterval         = 5 * time.Second
	DefaultMaxRange         = 500
	DefaultMaxRangesPerTick = 20
	DefaultStagingDepth     = 64
	DefaultStallAfter       = time.Minute
	DefaultTickTimeout      = 2 * time.Minute
	walletsPerQuery         = 50
)

// Indexer indexes one chain. Configure it, then call Run or Tick; do not
// change the fields afterwards.
type Indexer struct {
	DB      DB
	Primary Source
	// Quorum, if set, is a second RPC that must report the same finalized
	// hash as Primary at the lower of their two finalized heads, the same
	// hash at the cursor, and the same hash for every block the indexer
	// stores.
	Quorum  *Source
	Network string // CAIP-2, e.g. eip155:137
	Tokens  []common.Address
	// StartBlock is where a new cursor starts (that block counts as indexed;
	// its own events are not). Nil: the finalized head at the first tick.
	StartBlock *uint64
	// MaxRange is the most blocks per eth_getLogs; zero means DefaultMaxRange.
	// A failing query is retried with half the range, down to one block.
	MaxRange uint64
	// MaxRangesPerTick bounds the work of one tick (Run ticks again at once
	// while the cursor is behind); zero means DefaultMaxRangesPerTick.
	MaxRangesPerTick int
	// RecordDeposits records finalized inbound transfers from non-agent
	// addresses as ledger deposits.
	RecordDeposits bool
	// BatchSettlement also indexes the batch-settlement contract's events of
	// the agents' channels and books them (channels.ApplyFinalized) in the
	// range transaction (ADR-0007).
	BatchSettlement bool
	// Staging records unfinalized blocks up to StagingDepth above the
	// finalized head (zero means DefaultStagingDepth).
	Staging      bool
	StagingDepth uint64
	// StallAfter is how long the finalized head (or the cursor, while below
	// the head) may stand still before the tick reports it; zero means
	// DefaultStallAfter.
	StallAfter time.Duration
	// Interval between ticks in Run; zero means DefaultInterval.
	Interval time.Duration
	// TickTimeout bounds one tick, all its RPC and database calls; zero means
	// DefaultTickTimeout.
	TickTimeout time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	Log *slog.Logger

	tickMu sync.Mutex // one tick at a time
	mu     sync.Mutex // guards the fields below; never held across I/O
	halted error
	// verified is the newest finalized block checked against every RPC
	// (the cursor block), served by Finalized.
	verified      *types.Header
	headSeen      bool
	headNumber    uint64
	headTime      uint64
	lastAdvance   time.Time
	stalled       bool
	cursorSeen    bool
	cursorNumber  uint64
	cursorAdvance time.Time
	lag           uint64
	behind        bool
}

// Stats is what a tick did.
type Stats struct {
	Finalized uint64 // the finalized head this tick used
	Cursor    uint64 // the cursor after the tick
	// Indexed is the number of new finalized blocks covered by the tick.
	Indexed  uint64
	Events   int // finalized events stored
	Deposits int // ledger deposits recorded
	// Staged and StagingDropped count staging blocks added, and dropped
	// because the node reports another block at their height (a reorg).
	Staged, StagingDropped int
	Stalled                bool
	StalledFor             time.Duration
	// Lag is the number of finalized blocks above the cursor after the tick.
	Lag uint64
	// Behind: the cursor has been below the finalized head without advancing
	// for StallAfter.
	Behind bool
}

// Status is the indexer's health, for logs and health checks.
type Status struct {
	Halted      error
	Stalled     bool
	HeadNumber  uint64
	HeadTime    uint64 // the finalized head's block timestamp (Unix seconds)
	LastAdvance time.Time
	// Cursor and Lag are as of the last tick that read the cursor; Behind
	// is Stats.Behind.
	Cursor uint64
	Lag    uint64
	Behind bool
}

// Halted returns the error that halted the indexer, or nil. It does not wait
// for a tick in progress.
func (ix *Indexer) Halted() error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.halted
}

// Status returns the current health. It does not wait for a tick in
// progress.
func (ix *Indexer) Status() Status {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return Status{
		Halted: ix.halted, Stalled: ix.stalled, HeadNumber: ix.headNumber, HeadTime: ix.headTime, LastAdvance: ix.lastAdvance,
		Cursor: ix.cursorNumber, Lag: ix.lag, Behind: ix.behind,
	}
}

// Finalized implements finality.Head: the newest finalized block the indexer
// has verified, that is the cursor block, which passed I8 on every configured
// RPC (and the quorum check) on this or an earlier tick. A finality poller
// that reads its head here settles and voids only on such blocks, never
// before the first check after a restart, and not at all while the indexer
// is halted (the error is returned). It does not wait for a tick in
// progress.
func (ix *Indexer) Finalized(context.Context) (*types.Header, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.halted != nil {
		return nil, ix.halted
	}
	if ix.verified == nil {
		return nil, ErrNotVerified
	}
	return types.CopyHeader(ix.verified), nil
}

// Run ticks until ctx is done or the indexer halts. Other tick errors are
// logged and retried on the next tick. While the cursor is behind the
// finalized head (a catch-up longer than MaxRangesPerTick ranges), the next
// tick starts at once.
func (ix *Indexer) Run(ctx context.Context) error {
	t := time.NewTicker(ix.interval())
	defer t.Stop()
	for {
		st, err := ix.Tick(ctx)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil && ix.Halted() != nil:
			return err
		case err != nil:
			ix.log().Error("indexer tick failed", "network", ix.Network, "err", err)
		case st.Indexed > 0 || st.StagingDropped > 0:
			ix.log().Info("indexer tick", "network", ix.Network, "finalized", st.Finalized, "cursor", st.Cursor,
				"lag", st.Lag, "events", st.Events, "deposits", st.Deposits, "staged", st.Staged, "staging_dropped", st.StagingDropped)
		}
		if err == nil && st.Lag > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Tick indexes up to the current finalized head (at most MaxRangesPerTick
// ranges).
func (ix *Indexer) Tick(ctx context.Context) (st Stats, err error) {
	ix.tickMu.Lock()
	defer ix.tickMu.Unlock()
	ctx, tspan := telemetry.Start(ctx, "indexer.tick", attribute.String("spendgate.network", ix.Network))
	defer func() {
		tspan.SetAttributes(attribute.Int64("spendgate.indexer.finalized", int64(st.Finalized)), // #nosec G115 -- block numbers fit in int64
			attribute.Int64("spendgate.indexer.cursor", int64(st.Cursor)), // #nosec G115 -- block numbers fit in int64
			attribute.Int("spendgate.indexer.events", st.Events))
		telemetry.End(tspan, err)
	}()
	if err := ix.Halted(); err != nil {
		return Stats{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, ix.tickTimeout())
	defer cancel()
	chainID, err := evm.GetEvmChainId(ix.Network)
	if err != nil {
		return Stats{}, err
	}
	now := ix.now()

	head, err := ix.finalizedHead(ctx)
	if err != nil {
		return ix.watchStall(nil, now), err
	}
	st = ix.watchStall(head, now)
	headN := head.Number.Uint64()
	st.Finalized = headN

	cur, err := ix.cursor(ctx, chainID, head)
	if err != nil {
		return st, err
	}
	st.Cursor = cur.number
	defer func() { ix.watchLag(&st, now) }()
	// A head below the cursor is a lagging backend: fail the tick. This comes
	// before the hash check, which would otherwise compare the cursor with a
	// block such a backend may not have finalized.
	if headN < cur.number {
		return st, fmt.Errorf("%w: finalized %d, cursor %d", ErrFinalityRegressed, headN, cur.number)
	}
	verified, err := ix.checkCursor(ctx, cur)
	if err != nil {
		return st, err
	}
	ix.setVerified(verified)

	wallets, err := agentWallets(ctx, ix.DB)
	if err != nil {
		return st, err
	}
	// Read after the head, like the wallets: a channel created later can
	// have no event at or below it (its first deposit is signed after the
	// row commits).
	var channelIDs [][32]byte
	if ix.BatchSettlement {
		if channelIDs, err = channels.ChannelIDs(ctx, ix.DB); err != nil {
			return st, err
		}
	}
	span := ix.maxRange()
	for ranges := 0; cur.number < headN && ranges < ix.maxRangesPerTick(); {
		from := cur.number + 1
		to := cur.number + min(span, headN-cur.number)
		next, n, d, err := ix.indexRange(ctx, chainID, cur, from, to, head, wallets, channelIDs)
		if errors.Is(err, errLogsQuery) && to > from && ctx.Err() == nil {
			// Providers cap eth_getLogs by block range or by result count.
			span = (to - from + 1) / 2
			ix.log().Warn("indexer: eth_getLogs failed, retrying with a smaller range", "network", ix.Network,
				"from", from, "to", to, "range", span, "err", err)
			continue
		}
		if errors.Is(err, ErrFinalizedHashMismatch) || errors.Is(err, ErrQuorumMismatch) {
			return st, ix.halt(err)
		}
		if err != nil {
			return st, err
		}
		ranges++
		st.Indexed += to - cur.number
		st.Events += n
		st.Deposits += d
		cur = cursor{number: to, hash: next.Hash()}
		st.Cursor = cur.number
		ix.setVerified(next)
	}

	if ix.Staging {
		staged, dropped, err := ix.stage(ctx, chainID, head, wallets)
		st.Staged, st.StagingDropped = staged, dropped
		if err != nil {
			return st, err
		}
	}
	return st, nil
}

// finalizedHead reads the finalized head, cross-checked against the quorum
// source when there is one.
func (ix *Indexer) finalizedHead(ctx context.Context) (*types.Header, error) {
	head, err := ix.Primary.Head.Finalized(ctx)
	if err != nil {
		return nil, fmt.Errorf("indexer: %s finalized head: %w", ix.Primary.name("primary"), err)
	}
	if head == nil || head.Number == nil {
		return nil, fmt.Errorf("indexer: %s returned no finalized head", ix.Primary.name("primary"))
	}
	if ix.Quorum == nil {
		return head, nil
	}
	other, err := ix.Quorum.Head.Finalized(ctx)
	if err != nil {
		return nil, fmt.Errorf("indexer: %s finalized head: %w", ix.Quorum.name("quorum"), err)
	}
	if other == nil || other.Number == nil {
		return nil, fmt.Errorf("indexer: %s returned no finalized head", ix.Quorum.name("quorum"))
	}
	// Agree on the lower head: the other source has finalized it too.
	switch head.Number.Cmp(other.Number) {
	case 1:
		if head, err = headerAt(ctx, ix.Primary, other.Number.Uint64()); err != nil {
			return nil, err
		}
	case -1:
		if other, err = headerAt(ctx, *ix.Quorum, head.Number.Uint64()); err != nil {
			return nil, err
		}
	}
	if head.Hash() != other.Hash() {
		return nil, ix.halt(fmt.Errorf("%w: block %s is %s on %s and %s on %s", ErrQuorumMismatch, head.Number,
			head.Hash(), ix.Primary.name("primary"), other.Hash(), ix.Quorum.name("quorum")))
	}
	return head, nil
}

// watchStall tracks when the finalized head last advanced (I8: alert when it
// stands still for StallAfter). head is nil when it could not be read.
func (ix *Indexer) watchStall(head *types.Header, now time.Time) Stats {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if head != nil && (!ix.headSeen || head.Number.Uint64() > ix.headNumber) {
		if ix.stalled {
			ix.log().Info("finalized head advancing again", "network", ix.Network,
				"from", ix.headNumber, "to", head.Number, "stalled_for", now.Sub(ix.lastAdvance).Round(time.Second))
		}
		ix.headSeen, ix.headNumber, ix.headTime, ix.lastAdvance, ix.stalled = true, head.Number.Uint64(), head.Time, now, false
		return Stats{}
	}
	if !ix.headSeen {
		return Stats{}
	}
	idle := now.Sub(ix.lastAdvance)
	if idle < ix.stallAfter() {
		return Stats{}
	}
	if !ix.stalled {
		ix.log().Error("ALERT finalized head stalled: no new finalized block", "network", ix.Network,
			"finalized", ix.headNumber, "stalled_for", idle.Round(time.Second), "threshold", ix.stallAfter())
	}
	ix.stalled = true
	return Stats{Stalled: true, StalledFor: idle}
}

// watchLag tracks when the cursor last advanced while below the finalized
// head: a cursor that stands still for StallAfter while there is work (every
// tick failing, e.g. on a provider's eth_getLogs limits) is reported once.
func (ix *Indexer) watchLag(st *Stats, now time.Time) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	st.Lag = 0
	if st.Finalized > st.Cursor {
		st.Lag = st.Finalized - st.Cursor
	}
	ix.lag = st.Lag
	if !ix.cursorSeen || st.Cursor > ix.cursorNumber || st.Lag == 0 {
		if ix.behind {
			ix.log().Info("indexer cursor advancing again", "network", ix.Network, "cursor", st.Cursor, "lag", st.Lag)
		}
		ix.cursorSeen, ix.cursorNumber, ix.cursorAdvance, ix.behind = true, st.Cursor, now, false
		return
	}
	idle := now.Sub(ix.cursorAdvance)
	if idle < ix.stallAfter() {
		return
	}
	if !ix.behind {
		ix.log().Error("ALERT indexer behind: the cursor is not advancing below the finalized head", "network", ix.Network,
			"cursor", st.Cursor, "finalized", st.Finalized, "lag", st.Lag, "for", idle.Round(time.Second))
	}
	ix.behind = true
	st.Behind = true
}

func (ix *Indexer) setVerified(h *types.Header) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.verified == nil || h.Number.Cmp(ix.verified.Number) > 0 {
		ix.verified = h
	}
}

type cursor struct {
	number uint64
	hash   common.Hash
}

// cursor returns the stored cursor, creating it at StartBlock (or the
// finalized head) on the first run.
func (ix *Indexer) cursor(ctx context.Context, chainID *big.Int, head *types.Header) (cursor, error) {
	c, ok, err := LoadCursor(ctx, ix.DB, chainID)
	if err != nil || ok {
		return c.toInternal(), err
	}
	start := head
	if ix.StartBlock != nil {
		if *ix.StartBlock > head.Number.Uint64() {
			return cursor{}, fmt.Errorf("indexer: start block %d is above the finalized head %s", *ix.StartBlock, head.Number)
		}
		if start, err = headerAt(ctx, ix.Primary, *ix.StartBlock); err != nil {
			return cursor{}, fmt.Errorf("indexer: start block: %w", err)
		}
	}
	err = store.InTx(ctx, ix.DB, func(tx pgx.Tx) error {
		if err := insertFinalizedBlock(ctx, tx, chainID, start); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO indexer_cursor (chain_id, last_finalized_number, last_finalized_hash, start_number)
			VALUES ($1, $2, $3, $2) ON CONFLICT (chain_id) DO NOTHING`,
			chainID.Int64(), start.Number.Int64(), start.Hash().Bytes())
		return err
	})
	if err != nil {
		return cursor{}, fmt.Errorf("indexer: create cursor: %w", err)
	}
	c, _, err = LoadCursor(ctx, ix.DB, chainID)
	if err == nil {
		ix.log().Info("indexer cursor created", "network", ix.Network, "block", c.Number, "hash", c.Hash)
	}
	return c.toInternal(), err
}

// checkCursor is I8: the stored finalized block must still be the node's
// block at that height, on every source. It returns the primary's header.
//
// A load-balanced RPC can answer from a lagging backend that still has a
// stale side block at the cursor height. A mismatch therefore halts only if
// the same source, asked again, reports a finalized head at or above the
// cursor and the other hash once more; otherwise the tick fails.
func (ix *Indexer) checkCursor(ctx context.Context, c cursor) (*types.Header, error) {
	var primary *types.Header
	for i, src := range ix.sources() {
		h, err := headerAt(ctx, src, c.number)
		if err != nil {
			return nil, err
		}
		if h.Hash() != c.hash {
			fh, err := src.Head.Finalized(ctx)
			if err != nil {
				return nil, fmt.Errorf("indexer: %s finalized head: %w", src.name("rpc"), err)
			}
			if fh == nil || fh.Number == nil || fh.Number.Uint64() < c.number {
				return nil, fmt.Errorf("%w: %s reports another block at the cursor height %d and a finalized head below it",
					ErrFinalityRegressed, src.name("rpc"), c.number)
			}
			if h, err = headerAt(ctx, src, c.number); err != nil {
				return nil, err
			}
			if h.Hash() != c.hash {
				return nil, ix.halt(fmt.Errorf("%w: block %d is %s in the database and %s on %s",
					ErrFinalizedHashMismatch, c.number, c.hash, h.Hash(), src.name("rpc")))
			}
		}
		if i == 0 {
			primary = h
		}
	}
	return primary, nil
}

func (ix *Indexer) halt(err error) error {
	ix.mu.Lock()
	first := ix.halted == nil
	if first {
		ix.halted = err
	}
	ix.mu.Unlock()
	if first {
		ix.log().Error("ALERT indexer halted: finality cannot be trusted; investigate the RPC before restarting",
			"network", ix.Network, "err", err)
	}
	return err
}

// headerAt reads the header at height n from src.
func headerAt(ctx context.Context, src Source, n uint64) (*types.Header, error) {
	h, err := src.Chain.HeaderByNumber(ctx, new(big.Int).SetUint64(n))
	if err != nil {
		return nil, fmt.Errorf("indexer: %s header %d: %w", src.name("rpc"), n, err)
	}
	if h == nil || h.Number == nil || h.Number.Uint64() != n {
		return nil, fmt.Errorf("indexer: %s returned another block for height %d", src.name("rpc"), n)
	}
	return h, nil
}

// indexRange indexes blocks [from, to] above cursor c and advances the
// cursor to `to`, in one transaction. It returns the header at `to`.
func (ix *Indexer) indexRange(ctx context.Context, chainID *big.Int, c cursor, from, to uint64,
	head *types.Header, wallets map[common.Address]bool, channelIDs [][32]byte,
) (next *types.Header, events, deposits int, err error) {
	toHeader := head
	if to != head.Number.Uint64() {
		if toHeader, err = headerAt(ctx, ix.Primary, to); err != nil {
			return nil, 0, 0, err
		}
	}
	logs, err := ix.fetchLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from), ToBlock: new(big.Int).SetUint64(to), Addresses: ix.Tokens,
	}, wallets)
	if err != nil {
		return nil, 0, 0, err
	}
	if err := ix.confirmLogsReach(ctx, toHeader, wallets); err != nil {
		return nil, 0, 0, err
	}
	// The blocks carrying events, read by number and checked against the
	// logs' block hashes.
	clogs, err := ix.fetchChannelLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from), ToBlock: new(big.Int).SetUint64(to),
	}, channelIDs)
	if err != nil {
		return nil, 0, 0, err
	}
	blocks := map[uint64]*types.Header{to: toHeader}
	for _, l := range slices.Concat(logs, clogs) {
		h, ok := blocks[l.BlockNumber]
		if !ok {
			if h, err = headerAt(ctx, ix.Primary, l.BlockNumber); err != nil {
				return nil, 0, 0, err
			}
			blocks[l.BlockNumber] = h
		}
		if h.Hash() != l.BlockHash {
			return nil, 0, 0, fmt.Errorf("%w: log %s:%d in block %d (%s), canonical block is %s",
				ErrInconsistentLogs, l.TxHash, l.Index, l.BlockNumber, l.BlockHash, h.Hash())
		}
	}
	// With a quorum, every block that becomes a permanent row must also be
	// the quorum RPC's block at that height (the head was compared already).
	if ix.Quorum != nil {
		for _, n := range sortedKeys(blocks) {
			h := blocks[n]
			if h.Hash() == head.Hash() {
				continue
			}
			q, err := headerAt(ctx, *ix.Quorum, n)
			if err != nil {
				return nil, 0, 0, err
			}
			if q.Hash() != h.Hash() {
				return nil, 0, 0, fmt.Errorf("%w: block %d is %s on %s and %s on %s", ErrQuorumMismatch, n,
					h.Hash(), ix.Primary.name("primary"), q.Hash(), ix.Quorum.name("quorum"))
			}
		}
	}
	evs := decodeLogs(logs, ix.log())
	cevs := decodeChannelLogs(chainID, clogs, ix.log())

	err = store.InTx(ctx, ix.DB, func(tx pgx.Tx) error {
		events, deposits = 0, 0
		// Staging rows at finalized heights are superseded.
		if _, err := tx.Exec(ctx, `DELETE FROM chain_blocks WHERE chain_id = $1 AND NOT finalized AND number <= $2`,
			chainID.Int64(), int64(to)); err != nil { // #nosec G115 -- block numbers fit in int64
			return fmt.Errorf("indexer: drop superseded staging: %w", err)
		}
		for _, n := range sortedKeys(blocks) {
			if err := insertFinalizedBlock(ctx, tx, chainID, blocks[n]); err != nil {
				return err
			}
		}
		var inflows []Event
		for _, e := range evs {
			inserted, err := insertEvent(ctx, tx, chainID, e)
			if err != nil {
				return err
			}
			if !inserted {
				continue
			}
			events++
			switch {
			case e.Kind == KindAuthorizationUsed:
				if err := linkIntent(ctx, tx, ix.Network, e); err != nil {
					return err
				}
			case e.Kind == KindTransfer && ix.RecordDeposits && wallets[e.To] && !wallets[e.From] && !fromContract(e.From) &&
				e.Value.Sign() > 0:
				inflows = append(inflows, e)
			}
		}
		// After the token events: a deposit is matched with the
		// AuthorizationUsed of its transaction.
		for _, e := range cevs {
			inserted, err := storeChannelEvent(ctx, tx, e)
			if err != nil {
				return err
			}
			if inserted {
				events++
			}
		}
		// Wallet funding last. A fund locks the wallet's balance projection
		// row until COMMIT; taken before the channel events, it would be
		// held while this transaction waits for a channel row or a budget
		// row, which a request-path deposit or hold may hold while it waits
		// for the same wallet row (a deadlock; ADR-0004, lock order).
		for _, e := range inflows {
			ok, err := recordDeposit(ctx, tx, chainID, ix.Network, e)
			if err != nil {
				return err
			}
			if ok {
				deposits++
			}
		}
		tag, err := tx.Exec(ctx, `
			UPDATE indexer_cursor SET last_finalized_number = $2, last_finalized_hash = $3
			WHERE chain_id = $1 AND last_finalized_number = $4 AND last_finalized_hash = $5`,
			chainID.Int64(), int64(to), toHeader.Hash().Bytes(), int64(c.number), c.hash.Bytes()) // #nosec G115
		if err != nil {
			return fmt.Errorf("indexer: advance cursor: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return ErrCursorMoved
		}
		return nil
	})
	if err != nil {
		return nil, 0, 0, err
	}
	return toHeader, events, deposits, nil
}

// confirmLogsReach asks the log backend for the range's last block by hash.
// A backend that has not reached that block may answer a range query with
// no logs instead of an error; by hash it fails ("unknown block"), and the
// range is not committed.
func (ix *Indexer) confirmLogsReach(ctx context.Context, h *types.Header, wallets map[common.Address]bool) error {
	if len(wallets) == 0 || len(ix.Tokens) == 0 {
		return nil
	}
	hash := h.Hash()
	first := sortedWallets(wallets)[0]
	// AuthorizationCanceled by one wallet: the answer is almost always empty.
	if _, err := ix.Primary.Chain.FilterLogs(ctx, ethereum.FilterQuery{
		BlockHash: &hash, Addresses: ix.Tokens,
		Topics: [][]common.Hash{{TopicAuthorizationCanceled}, {common.BytesToHash(first.Bytes())}},
	}); err != nil {
		return fmt.Errorf("indexer: %s has no logs for block %s (%s) yet: %w", ix.Primary.name("primary"), h.Number, hash, err)
	}
	return nil
}

// stage records the unfinalized blocks above head (ADR-0006: staging).
//
// It walks down from the node's top (latest, at most StagingDepth above the
// finalized head) to the highest staged block the node still has: staged
// blocks are stored linked by parent hash, so everything below that one is
// unchanged, and a tick reads one header per new block plus one. A staged
// block in the walked span that the node reports with another hash was
// reorged out: it and every staged block above it are deleted. Staged blocks
// above the node's latest block (a lagging backend) are kept.
func (ix *Indexer) stage(ctx context.Context, chainID *big.Int, head *types.Header, wallets map[common.Address]bool) (staged, dropped int, err error) {
	latest, err := ix.Primary.Chain.HeaderByNumber(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("indexer: latest header: %w", err)
	}
	headN := head.Number.Uint64()
	if latest == nil || latest.Number == nil || latest.Number.Uint64() <= headN {
		return 0, 0, nil
	}
	top := min(latest.Number.Uint64(), headN+ix.stagingDepth())
	stored, err := stagedBlocks(ctx, ix.DB, chainID)
	if err != nil {
		return 0, 0, err
	}
	var fresh []*types.Header // descending
	keep := headN             // the highest height whose stored block the node still has
	for n := top; n > headN; n-- {
		h, err := headerAt(ctx, ix.Primary, n)
		if err != nil {
			return 0, 0, fmt.Errorf("indexer: staging: %w", err)
		}
		if len(fresh) > 0 && fresh[len(fresh)-1].ParentHash != h.Hash() {
			ix.log().Warn("staging: parent hash discontinuity, retrying next tick", "network", ix.Network, "block", n+1)
			return 0, 0, nil
		}
		if stored[n] == h.Hash() {
			keep = n
			break
		}
		fresh = append(fresh, h)
	}
	if keep == headN && len(fresh) > 0 && fresh[len(fresh)-1].ParentHash != head.Hash() {
		// The node reorged while we read it; the next tick sees a
		// consistent view.
		ix.log().Warn("staging: parent hash discontinuity at the finalized head, retrying next tick", "network", ix.Network,
			"block", headN+1)
		return 0, 0, nil
	}
	fork := uint64(0)
	for n := range stored {
		if n > keep && n <= top && (fork == 0 || n < fork) {
			fork = n
		}
	}
	slices.Reverse(fresh)
	logs := map[common.Hash][]types.Log{}
	for _, h := range fresh {
		hash := h.Hash()
		l, err := ix.fetchLogs(ctx, ethereum.FilterQuery{BlockHash: &hash, Addresses: ix.Tokens}, wallets)
		if err != nil {
			return 0, 0, err
		}
		logs[hash] = l
	}
	err = store.InTx(ctx, ix.DB, func(tx pgx.Tx) error {
		dropped = 0
		if _, err := tx.Exec(ctx, `DELETE FROM chain_blocks WHERE chain_id = $1 AND NOT finalized AND number <= $2`,
			chainID.Int64(), int64(headN)); err != nil { // #nosec G115 -- block numbers fit in int64
			return fmt.Errorf("indexer: drop superseded staging: %w", err)
		}
		if fork > 0 {
			tag, err := tx.Exec(ctx, `DELETE FROM chain_blocks WHERE chain_id = $1 AND NOT finalized AND number > $2`,
				chainID.Int64(), int64(keep)) // #nosec G115 -- block numbers fit in int64
			if err != nil {
				return fmt.Errorf("indexer: drop reorged staging: %w", err)
			}
			dropped = int(tag.RowsAffected())
		}
		for _, h := range fresh {
			if _, err := tx.Exec(ctx, `
				INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized)
				VALUES ($1, $2, $3, $4, $5, false)`,
				chainID.Int64(), h.Number.Int64(), h.Hash().Bytes(), h.ParentHash.Bytes(), int64(h.Time)); err != nil { // #nosec G115 -- unix seconds fit in int64
				return fmt.Errorf("indexer: stage block %s: %w", h.Number, err)
			}
			for _, e := range decodeLogs(logs[h.Hash()], ix.log()) {
				if _, err := tx.Exec(ctx, `
					INSERT INTO chain_events_staging (chain_id, block_hash, log_index, block_number, tx_hash, token, kind,
					                                  authorizer, nonce, from_addr, to_addr, value)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
					append([]any{chainID.Int64(), e.BlockHash.Bytes(), e.LogIndex, int64(e.BlockNumber), e.TxHash.Bytes()}, // #nosec G115
						e.columns()...)...); err != nil {
					return fmt.Errorf("indexer: stage event: %w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if dropped > 0 {
		ix.log().Warn("reorg: dropped unfinalized staging blocks (the ledger never used them)", "network", ix.Network,
			"from_block", fork, "dropped", dropped)
	}
	return len(fresh), dropped, nil
}

func stagedBlocks(ctx context.Context, q store.DBTX, chainID *big.Int) (map[uint64]common.Hash, error) {
	rows, err := q.Query(ctx, `SELECT number, hash FROM chain_blocks WHERE chain_id = $1 AND NOT finalized`, chainID.Int64())
	if err != nil {
		return nil, fmt.Errorf("indexer: staged blocks: %w", err)
	}
	defer rows.Close()
	out := map[uint64]common.Hash{}
	for rows.Next() {
		var (
			n    int64
			hash []byte
		)
		if err := rows.Scan(&n, &hash); err != nil {
			return nil, err
		}
		out[uint64(n)] = common.BytesToHash(hash) // #nosec G115 -- CHECK number >= 0
	}
	return out, rows.Err()
}

// fetchLogs returns the token logs of q that involve a wallet: the
// authorization events and outgoing transfers by topic 1, incoming transfers
// by topic 2. Wallets are queried in groups to keep topic lists short. A log
// the query did not ask for (another contract, outside the block range or
// block hash, other topics) fails with ErrInconsistentLogs.
func (ix *Indexer) fetchLogs(ctx context.Context, q ethereum.FilterQuery, wallets map[common.Address]bool) ([]types.Log, error) {
	if len(wallets) == 0 || len(ix.Tokens) == 0 {
		return nil, nil
	}
	tokens := map[common.Address]bool{}
	for _, t := range ix.Tokens {
		tokens[t] = true
	}
	var topics []common.Hash
	for _, w := range sortedWallets(wallets) {
		topics = append(topics, common.BytesToHash(w.Bytes()))
	}
	seen := map[[2]any]bool{}
	var out []types.Log
	for chunk := range slices.Chunk(topics, walletsPerQuery) {
		for _, t := range [][][]common.Hash{
			{{TopicAuthorizationUsed, TopicAuthorizationCanceled, TopicTransfer}, chunk},
			{{TopicTransfer}, nil, chunk},
		} {
			q.Topics = t
			logs, err := ix.Primary.Chain.FilterLogs(ctx, q)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errLogsQuery, err)
			}
			for _, l := range logs {
				if l.Removed {
					continue
				}
				if err := checkLog(l, q, tokens); err != nil {
					return nil, err
				}
				k := [2]any{l.TxHash, l.Index}
				if seen[k] {
					continue
				}
				seen[k] = true
				out = append(out, l)
			}
		}
	}
	slices.SortFunc(out, func(a, b types.Log) int {
		if a.BlockNumber != b.BlockNumber {
			return cmpU64(a.BlockNumber, b.BlockNumber)
		}
		return cmpU64(uint64(a.Index), uint64(b.Index))
	})
	return out, nil
}

// checkLog refuses a log that q does not select.
func checkLog(l types.Log, q ethereum.FilterQuery, tokens map[common.Address]bool) error {
	bad := func(why string) error {
		return fmt.Errorf("%w: log %s:%d in block %d (%s) %s", ErrInconsistentLogs, l.TxHash, l.Index, l.BlockNumber, l.BlockHash, why)
	}
	if !tokens[l.Address] {
		return bad("comes from " + l.Address.Hex() + ", not a configured token")
	}
	if q.BlockHash != nil {
		if l.BlockHash != *q.BlockHash {
			return bad("is not in the requested block " + q.BlockHash.Hex())
		}
	} else if (q.FromBlock != nil && l.BlockNumber < q.FromBlock.Uint64()) || (q.ToBlock != nil && l.BlockNumber > q.ToBlock.Uint64()) {
		return bad(fmt.Sprintf("is outside the requested blocks %s..%s", q.FromBlock, q.ToBlock))
	}
	for i, want := range q.Topics {
		if len(want) == 0 {
			continue
		}
		if i >= len(l.Topics) || !slices.Contains(want, l.Topics[i]) {
			return bad(fmt.Sprintf("does not match topic %d of the query", i))
		}
	}
	return nil
}

func (ix *Indexer) sources() []Source {
	if ix.Quorum != nil {
		return []Source{ix.Primary, *ix.Quorum}
	}
	return []Source{ix.Primary}
}

func (s Source) name(def string) string {
	if s.Name != "" {
		return s.Name
	}
	return def
}

func (ix *Indexer) now() time.Time {
	if ix.Now != nil {
		return ix.Now()
	}
	return time.Now()
}

func (ix *Indexer) interval() time.Duration {
	if ix.Interval > 0 {
		return ix.Interval
	}
	return DefaultInterval
}

func (ix *Indexer) maxRange() uint64 {
	if ix.MaxRange > 0 {
		return ix.MaxRange
	}
	return DefaultMaxRange
}

func (ix *Indexer) maxRangesPerTick() int {
	if ix.MaxRangesPerTick > 0 {
		return ix.MaxRangesPerTick
	}
	return DefaultMaxRangesPerTick
}

func (ix *Indexer) stagingDepth() uint64 {
	if ix.StagingDepth > 0 {
		return ix.StagingDepth
	}
	return DefaultStagingDepth
}

func (ix *Indexer) stallAfter() time.Duration {
	if ix.StallAfter > 0 {
		return ix.StallAfter
	}
	return DefaultStallAfter
}

func (ix *Indexer) tickTimeout() time.Duration {
	if ix.TickTimeout > 0 {
		return ix.TickTimeout
	}
	return DefaultTickTimeout
}

func (ix *Indexer) log() *slog.Logger {
	if ix.Log != nil {
		return ix.Log
	}
	return slog.Default()
}

func cmpU64(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func sortedKeys[V any](m map[uint64]V) []uint64 {
	out := make([]uint64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func sortedWallets(m map[common.Address]bool) []common.Address {
	out := make([]common.Address, 0, len(m))
	for a := range m {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b common.Address) int { return a.Cmp(b) })
	return out
}

// EventRef is the reference of an onchain event, used as the external_ref of
// a deposit and as the chain_ref of a discrepancy:
// chain:{chainId}:0x{txHash}:{logIndex}.
func EventRef(chainID *big.Int, txHash common.Hash, logIndex uint) string {
	return fmt.Sprintf("chain:%s:%s:%d", chainID, txHash.Hex(), logIndex)
}

// ledgerAsset is the ledger's (network, token).
func ledgerAsset(network string, token common.Address) ledger.Asset {
	return ledger.Asset{Network: network, Token: token}
}
