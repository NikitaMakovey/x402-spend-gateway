package indexer_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/indexer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

// Tests share one database: a chain id per test keeps cursors and events apart.
var chainIDs atomic.Int64

func init() { chainIDs.Store(40_000) }

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeChain is an in-memory chain: headers linked by parent hash, a
// finalized height, and logs answered like a node answers eth_getLogs.
type fakeChain struct {
	mu        sync.Mutex
	headers   []*types.Header
	finalized uint64
	latest    *uint64 // nil: the last header
	logs      []types.Log
	// onFilter, if set, answers FilterLogs instead (filter is the node's
	// own answer).
	onFilter func(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error)
	reads    atomic.Int64 // HeaderByNumber calls by number
}

func newFakeChain(n int) *fakeChain {
	f := &fakeChain{}
	f.extend(n)
	return f
}

// extend appends n blocks on top of the current head.
func (f *fakeChain) extend(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for range n {
		h := &types.Header{Number: big.NewInt(int64(len(f.headers))), Time: uint64(1_000 + len(f.headers)), Difficulty: big.NewInt(0)}
		if len(f.headers) > 0 {
			h.ParentHash = f.headers[len(f.headers)-1].Hash()
		}
		f.headers = append(f.headers, h)
	}
}

// rewrite replaces block n (and so its hash) with another block at the same
// height: what a node on another chain reports.
func (f *fakeChain) rewrite(n int, tag string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := types.CopyHeader(f.headers[n])
	h.Extra = []byte(tag)
	f.headers[n] = h
}

func (f *fakeChain) setFinalized(n uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finalized = n
}

func (f *fakeChain) setLatest(n *uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.latest = n
}

func (f *fakeChain) header(n int) *types.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.headers[n]
}

func (f *fakeChain) HeaderByNumber(_ context.Context, n *big.Int) (*types.Header, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case n == nil && f.latest != nil:
		return f.headers[*f.latest], nil
	case n == nil:
		return f.headers[len(f.headers)-1], nil
	case n.Int64() == int64(rpc.FinalizedBlockNumber):
		return f.headers[f.finalized], nil
	case n.Sign() < 0 || n.Uint64() >= uint64(len(f.headers)):
		return nil, ethereum.NotFound
	}
	f.reads.Add(1)
	return f.headers[n.Uint64()], nil
}

func (f *fakeChain) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	if f.onFilter != nil {
		return f.onFilter(ctx, q)
	}
	return f.filter(q)
}

// filter is the node's answer: logs of the queried block range or block hash
// (an unknown hash is an error), addresses and topics.
func (f *fakeChain) filter(q ethereum.FilterQuery) ([]types.Log, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if q.BlockHash != nil && !slices.ContainsFunc(f.headers, func(h *types.Header) bool { return h.Hash() == *q.BlockHash }) {
		return nil, errors.New("unknown block")
	}
	var out []types.Log
	for _, l := range f.logs {
		switch {
		case q.BlockHash != nil && l.BlockHash != *q.BlockHash,
			q.BlockHash == nil && (l.BlockNumber < q.FromBlock.Uint64() || l.BlockNumber > q.ToBlock.Uint64()),
			len(q.Addresses) > 0 && !slices.Contains(q.Addresses, l.Address):
			continue
		}
		match := true
		for i, want := range q.Topics {
			if len(want) > 0 && (i >= len(l.Topics) || !slices.Contains(want, l.Topics[i])) {
				match = false
			}
		}
		if match {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeChain) Finalized(ctx context.Context) (*types.Header, error) {
	return f.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
}

// transferLog is a Transfer log of token in block h.
func transferLog(token common.Address, h *types.Header, from, to common.Address, value int64, tx byte) types.Log {
	return types.Log{
		Address:     token,
		Topics:      []common.Hash{indexer.TopicTransfer, common.BytesToHash(from.Bytes()), common.BytesToHash(to.Bytes())},
		Data:        common.LeftPadBytes(big.NewInt(value).Bytes(), 32),
		BlockNumber: h.Number.Uint64(), BlockHash: h.Hash(), TxHash: common.Hash{tx}, Index: 0,
	}
}

func network(id int64) string { return "eip155:" + big.NewInt(id).String() }

func fakeIndexer(t *testing.T, pool *pgxpool.Pool, f *fakeChain) *indexer.Indexer {
	t.Helper()
	start := uint64(0)
	return &indexer.Indexer{
		DB: pool, Primary: indexer.Source{Name: "primary", Head: f, Chain: f}, Network: network(chainIDs.Add(1)),
		Tokens: []common.Address{pgtest.RandomAddress()}, StartBlock: &start, Log: quiet(),
	}
}

func tick(t *testing.T, ix *indexer.Indexer) indexer.Stats {
	t.Helper()
	st, err := ix.Tick(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func chainIDOf(t *testing.T, ix *indexer.Indexer) *big.Int {
	t.Helper()
	id, ok := new(big.Int).SetString(ix.Network[len("eip155:"):], 10)
	if !ok {
		t.Fatal(ix.Network)
	}
	return id
}

func loadCursor(t *testing.T, ix *indexer.Indexer) indexer.Cursor {
	t.Helper()
	c, ok, err := indexer.LoadCursor(t.Context(), ix.DB, chainIDOf(t, ix))
	if err != nil || !ok {
		t.Fatalf("cursor: %v, %v", ok, err)
	}
	return c
}

// The cursor advances to the finalized head in ranges of MaxRange blocks,
// and a later tick continues from it.
func TestIndexerAdvancesInRanges(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(30)
	f.setFinalized(25)
	ix := fakeIndexer(t, pool, f)
	ix.MaxRange = 10
	if st := tick(t, ix); st.Cursor != 25 || st.Indexed != 25 || st.Finalized != 25 {
		t.Fatalf("stats = %+v", st)
	}
	if c := loadCursor(t, ix); c.Number != 25 || c.Hash != f.headers[25].Hash() || c.Start != 0 {
		t.Fatalf("cursor = %+v", c)
	}
	if st := tick(t, ix); st.Indexed != 0 || st.Cursor != 25 {
		t.Fatalf("idle tick = %+v", st)
	}
	f.setFinalized(29)
	if st := tick(t, ix); st.Indexed != 4 || st.Cursor != 29 {
		t.Fatalf("stats = %+v", st)
	}
}

// Without a start block, a new cursor starts at the finalized head: nothing
// before it is indexed.
func TestIndexerStartsAtFinalizedHead(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(20)
	f.setFinalized(15)
	ix := fakeIndexer(t, pool, f)
	ix.StartBlock = nil
	if st := tick(t, ix); st.Indexed != 0 || st.Cursor != 15 {
		t.Fatalf("stats = %+v", st)
	}
	if c := loadCursor(t, ix); c.Start != 15 {
		t.Fatalf("cursor start = %d", c.Start)
	}
}

// I8: the cursor never decreases and the hash at a height never changes, in
// the database itself; cursors and finalized blocks cannot be deleted.
func TestCursorMonotonicInDatabase(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(12)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	tick(t, ix)
	id := chainIDOf(t, ix).Int64()

	// Another block at height 11, final: the cursor may move up to it.
	h11 := f.headers[11]
	exec := func(sql string, args ...any) error {
		return store.InTx(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), sql, args...)
			return err
		})
	}
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if err := exec(sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized) VALUES ($1, 11, $2, $3, 1011, true)`,
		id, h11.Hash().Bytes(), h11.ParentHash.Bytes())
	mustExec(`UPDATE indexer_cursor SET last_finalized_number = 11, last_finalized_hash = $2 WHERE chain_id = $1`, id, h11.Hash().Bytes())

	for name, try := range map[string]func() error{
		"backwards": func() error {
			return exec(`UPDATE indexer_cursor SET last_finalized_number = 10, last_finalized_hash = $2 WHERE chain_id = $1`,
				id, f.headers[10].Hash().Bytes())
		},
		"same height, other hash": func() error {
			return exec(`UPDATE indexer_cursor SET last_finalized_hash = $2 WHERE chain_id = $1`, id, f.headers[10].Hash().Bytes())
		},
	} {
		if err := try(); !store.IsConstraint(err, store.CodeCheckViolation, "indexer_cursor_monotonic") {
			t.Errorf("%s: err = %v, want indexer_cursor_monotonic", name, err)
		}
	}
	for name, sql := range map[string]string{
		"delete cursor":          `DELETE FROM indexer_cursor WHERE chain_id = $1`,
		"delete finalized block": `DELETE FROM chain_blocks WHERE chain_id = $1 AND number = 10`,
		"edit finalized block":   `UPDATE chain_blocks SET timestamp = 1 WHERE chain_id = $1 AND number = 10`,
		"start block":            `UPDATE indexer_cursor SET start_number = 5 WHERE chain_id = $1`,
	} {
		pgErr, ok := store.PgError(exec(sql, id))
		if !ok || pgErr.Code != store.CodeInsufficientPrivilege {
			t.Errorf("%s: err = %v, want insufficient_privilege", name, pgErr)
		}
	}
	// Canonical events only in finalized blocks.
	staging := common.Hash{0xab}
	mustExec(`INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized) VALUES ($1, 12, $2, $3, 1012, false)`,
		id, staging.Bytes(), h11.Hash().Bytes())
	err := exec(`INSERT INTO chain_events (chain_id, tx_hash, log_index, block_number, block_hash, token, kind, authorizer, nonce)
		VALUES ($1, $2, 0, 12, $3, $4, 'authorization_used', $4, $2)`, id, common.Hash{1}.Bytes(), staging.Bytes(), common.Address{1}.Bytes())
	if !store.IsConstraint(err, store.CodeCheckViolation, "chain_events_finalized") {
		t.Fatalf("event in a staging block: %v", err)
	}
	if c := loadCursor(t, ix); c.Number != 11 {
		t.Fatalf("cursor = %d", c.Number)
	}
}

// I8: if the node reports another hash for the stored finalized block, the
// indexer halts (and stays halted), the cursor does not move, and a poller
// gated on it pauses.
func TestIndexerHaltsOnFinalizedHashMismatch(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(20)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	tick(t, ix)

	f.rewrite(10, "another chain")
	f.setFinalized(15)
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrFinalizedHashMismatch) {
		t.Fatalf("err = %v, want ErrFinalizedHashMismatch", err)
	}
	if !errors.Is(ix.Halted(), indexer.ErrFinalizedHashMismatch) || ix.Status().Halted == nil {
		t.Fatalf("Halted = %v", ix.Halted())
	}
	// Sticky, even once the node looks fine again.
	f.rewrite(10, "")
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrFinalizedHashMismatch) {
		t.Fatalf("second tick: %v", err)
	}
	if c := loadCursor(t, ix); c.Number != 10 {
		t.Fatalf("cursor moved to %d", c.Number)
	}
	if err := ix.Run(t.Context()); !errors.Is(err, indexer.ErrFinalizedHashMismatch) {
		t.Fatalf("Run = %v, want it to stop with the halt", err)
	}

	p := &finality.Poller{DB: pool, Head: f, Network: ix.Network, Halted: ix.Halted}
	if _, err := p.Tick(t.Context()); !errors.Is(err, finality.ErrHalted) || !errors.Is(err, indexer.ErrFinalizedHashMismatch) {
		t.Fatalf("gated poller = %v", err)
	}
}

// A finalized head below the cursor (a lagging RPC backend) is an error for
// this tick, not a halt.
func TestIndexerFinalityRegressionIsNotAHalt(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(20)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	tick(t, ix)
	f.setFinalized(8)
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrFinalityRegressed) || ix.Halted() != nil {
		t.Fatalf("err = %v, halted = %v", err, ix.Halted())
	}
	f.setFinalized(12)
	if st := tick(t, ix); st.Cursor != 12 {
		t.Fatalf("stats = %+v", st)
	}
}

// Two RPCs: they agree on the lower of their finalized heads, which becomes
// the indexer's head; a different hash at that height halts the indexer.
func TestIndexerQuorum(t *testing.T) {
	pool := pgtest.Pool(t)
	a, b := newFakeChain(20), newFakeChain(20)
	a.setFinalized(12)
	b.setFinalized(10) // lagging, same chain
	ix := fakeIndexer(t, pool, a)
	ix.Quorum = &indexer.Source{Name: "quorum", Head: b, Chain: b}
	if st := tick(t, ix); st.Finalized != 10 || st.Cursor != 10 {
		t.Fatalf("stats = %+v", st)
	}
	b.setFinalized(14)
	if st := tick(t, ix); st.Cursor != 12 {
		t.Fatalf("stats = %+v", st)
	}

	// The quorum node is on another chain from block 13.
	b.rewrite(13, "fork")
	a.setFinalized(13)
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrQuorumMismatch) || !errors.Is(ix.Halted(), indexer.ErrQuorumMismatch) {
		t.Fatalf("err = %v, halted = %v", err, ix.Halted())
	}
	if c := loadCursor(t, ix); c.Number != 12 {
		t.Fatalf("cursor = %d", c.Number)
	}
}

// The quorum node also checks the stored cursor block (I8 on both RPCs).
func TestIndexerQuorumChecksCursor(t *testing.T) {
	pool := pgtest.Pool(t)
	a, b := newFakeChain(20), newFakeChain(20)
	a.setFinalized(10)
	b.setFinalized(10)
	ix := fakeIndexer(t, pool, a)
	ix.Quorum = &indexer.Source{Name: "quorum", Head: b, Chain: b}
	tick(t, ix)
	// The heads agree (block 12 here does not commit to block 10's hash),
	// but the quorum node has another block at the stored cursor height.
	b.rewrite(10, "fork")
	a.setFinalized(12)
	b.setFinalized(12)
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrFinalizedHashMismatch) {
		t.Fatalf("err = %v", err)
	}
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

type failingHead struct{}

func (failingHead) Finalized(context.Context) (*types.Header, error) {
	return nil, errors.New("rpc down")
}

// I8: a finalized head that does not advance for StallAfter is reported
// (Stats.Stalled, Status, an error log), also while the RPC fails, and
// clears once the head moves.
func TestIndexerDetectsFinalityStall(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(20)
	f.setFinalized(10)
	clk := &fakeClock{now: time.Date(2025, 9, 10, 12, 0, 0, 0, time.UTC)}
	ix := fakeIndexer(t, pool, f)
	ix.Now, ix.StallAfter = clk.Now, time.Minute

	if st := tick(t, ix); st.Stalled {
		t.Fatalf("first tick stalled: %+v", st)
	}
	clk.Advance(59 * time.Second)
	if st := tick(t, ix); st.Stalled {
		t.Fatalf("stalled after 59s: %+v", st)
	}
	clk.Advance(2 * time.Second)
	st := tick(t, ix)
	if !st.Stalled || st.StalledFor != 61*time.Second || !ix.Status().Stalled {
		t.Fatalf("after 61s: %+v, status %+v", st, ix.Status())
	}
	// The RPC fails meanwhile: still stalled, with the error.
	primary := ix.Primary
	ix.Primary.Head = failingHead{}
	clk.Advance(10 * time.Minute)
	st, err := ix.Tick(t.Context())
	if err == nil || !st.Stalled || st.StalledFor != 61*time.Second+10*time.Minute {
		t.Fatalf("rpc down: %+v, %v", st, err)
	}
	ix.Primary = primary

	f.setFinalized(11)
	if st := tick(t, ix); st.Stalled || ix.Status().Stalled || ix.Status().HeadNumber != 11 {
		t.Fatalf("after the head moved: %+v, %+v", st, ix.Status())
	}
	if ix.Halted() != nil {
		t.Fatalf("a stall halted the indexer: %v", ix.Halted())
	}
}

// chainEnv is an indexer over the simulated chain, watching its agent.
type chainEnv struct {
	chain *testchain.Chain
	pool  *pgxpool.Pool
	agent agents.Agent
	ix    *indexer.Indexer
	asset ledger.Asset
}

func newChainEnv(t *testing.T) *chainEnv {
	t.Helper()
	pool := pgtest.Pool(t)
	chain := testchain.New(t, testchain.WithChainID(chainIDs.Add(1)))
	_, hash, _ := agents.NewAPIKey()
	agent, err := agents.Create(t.Context(), pool, t.Name(), hash, chain.Agent.Address)
	if err != nil {
		t.Fatal(err)
	}
	start := uint64(0)
	return &chainEnv{
		chain: chain, pool: pool, agent: agent,
		asset: ledger.Asset{Network: string(chain.Network), Token: chain.Token},
		ix: &indexer.Indexer{
			DB: pool, Primary: indexer.Source{Head: finality.FinalizedTag{Client: chain.Client}, Chain: chain.Client},
			Network: string(chain.Network), Tokens: []common.Address{chain.Token}, StartBlock: &start,
			RecordDeposits: true, Staging: true, Log: quiet(),
		},
	}
}

func (e *chainEnv) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *chainEnv) available(t *testing.T) int64 {
	t.Helper()
	v, err := ledger.Available(t.Context(), e.pool, e.chain.Agent.Address, e.asset)
	if err != nil {
		t.Fatal(err)
	}
	return v.Int64()
}

// Finalized events of the agent wallet are stored once; an inbound transfer
// becomes a ledger deposit with the event as external_ref, an outbound one
// does not.
func TestIndexerStoresEventsAndDeposits(t *testing.T) {
	e := newChainEnv(t)
	e.ix.Staging = false
	out := e.chain.Transfer(t, e.chain.Agent, e.chain.Seller.Address, 1_000)
	e.chain.Mint(t, e.chain.Seller.Address, 5) // not the agent's: not indexed
	e.chain.Finalize(t)

	st := tick(t, e.ix)
	if st.Events != 2 || st.Deposits != 1 {
		t.Fatalf("stats = %+v (want the mint to the agent and its transfer out)", st)
	}
	if got := e.available(t); got != testchain.DefaultAgentFunds {
		t.Fatalf("available = %d, want the minted %d (deposits only)", got, testchain.DefaultAgentFunds)
	}
	id := e.chain.ChainID.Int64()
	if n := e.count(t, `SELECT count(*) FROM chain_events WHERE chain_id = $1 AND kind = 'transfer' AND from_addr = $2 AND value = 1000 AND tx_hash = $3`,
		id, e.chain.Agent.Address.Bytes(), out.TxHash.Bytes()); n != 1 {
		t.Fatalf("outbound transfer rows = %d", n)
	}
	ref := indexer.EventRef(e.chain.ChainID, common.Hash{}, 0)[:len("chain:")+len(e.chain.ChainID.String())+1]
	if n := e.count(t, `SELECT count(*) FROM ledger_transactions WHERE kind = 'fund' AND external_ref LIKE $1 || '%'`, ref); n != 1 {
		t.Fatalf("deposits with a chain ref = %d", n)
	}
	// Idempotent: nothing new.
	if st := tick(t, e.ix); st.Events != 0 || st.Deposits != 0 {
		t.Fatalf("second tick = %+v", st)
	}
}

// Staging: unfinalized blocks are recorded with their parent links and
// events; a reorg drops exactly the staged blocks above the fork point (and
// their events), and the ledger never sees any of it. Only once finalized
// does an event become canonical and a deposit.
func TestIndexerStagingReorg(t *testing.T) {
	e := newChainEnv(t)
	fin := e.chain.Finalize(t)
	tick(t, e.ix) // genesis..fin: the initial mint
	before := e.available(t)
	id := e.chain.ChainID.Int64()

	e.chain.Mine(1)                                  // fin+1
	keep := e.chain.Head(t)                          // fork point's parent
	r1 := e.chain.Mint(t, e.chain.Agent.Address, 7)  // fin+2
	e.chain.Mine(1)                                  // fin+3
	r2 := e.chain.Mint(t, e.chain.Agent.Address, 11) // fin+4
	if r1.BlockNumber.Uint64() != fin+2 || r2.BlockNumber.Uint64() != fin+4 {
		t.Fatalf("blocks %d, %d; finalized %d", r1.BlockNumber, r2.BlockNumber, fin)
	}
	st := tick(t, e.ix)
	if st.Staged != 4 || st.StagingDropped != 0 || st.Indexed != 0 {
		t.Fatalf("staging tick = %+v", st)
	}
	staged := func() map[uint64]common.Hash {
		rows, err := e.pool.Query(t.Context(), `SELECT number, hash, parent_hash FROM chain_blocks WHERE chain_id = $1 AND NOT finalized ORDER BY number`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[uint64]common.Hash{}
		var prev common.Hash
		for rows.Next() {
			var (
				n            int64
				hash, parent []byte
			)
			if err := rows.Scan(&n, &hash, &parent); err != nil {
				t.Fatal(err)
			}
			if prev != (common.Hash{}) && common.BytesToHash(parent) != prev {
				t.Fatalf("staged block %d does not link to the one below", n)
			}
			prev = common.BytesToHash(hash)
			out[uint64(n)] = prev // #nosec G115 -- CHECK number >= 0
		}
		return out
	}
	s := staged()
	if len(s) != 4 || s[fin+2] != r1.BlockHash || s[fin+4] != r2.BlockHash {
		t.Fatalf("staged = %v", s)
	}
	if n := e.count(t, `SELECT count(*) FROM chain_events_staging WHERE chain_id = $1`, id); n != 2 {
		t.Fatalf("staging events = %d", n)
	}
	if got := e.available(t); got != before {
		t.Fatalf("ledger moved on unfinalized deposits: %d -> %d", before, got)
	}

	// Reorg: fin+2.. are replaced by three empty blocks.
	e.chain.Fork(t, keep.Hash())
	e.chain.Mine(3)
	st = tick(t, e.ix)
	if st.StagingDropped != 3 || st.Staged != 3 {
		t.Fatalf("reorg tick = %+v (want fin+2..fin+4 dropped, three new blocks)", st)
	}
	s = staged()
	if len(s) != 4 || s[fin+1] != keep.Hash() || s[fin+2] == r1.BlockHash || s[fin+4] == r2.BlockHash {
		t.Fatalf("staged after reorg = %v", s)
	}
	for _, h := range []common.Hash{r1.BlockHash, r2.BlockHash} {
		if n := e.count(t, `SELECT count(*) FROM chain_blocks WHERE hash = $1`, h.Bytes()); n != 0 {
			t.Fatalf("reorged block %s still stored", h)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM chain_events_staging WHERE chain_id = $1`, id); n != 0 {
		t.Fatalf("staging events after reorg = %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM chain_events WHERE chain_id = $1 AND block_number > $2`, id, int64(fin)); n != 0 { // #nosec G115 -- small test chain
		t.Fatalf("canonical events above the finalized head = %d", n)
	}
	if got := e.available(t); got != before {
		t.Fatalf("ledger changed by the reorg: %d -> %d", before, got)
	}

	// A deposit on the new branch becomes canonical (and a ledger deposit)
	// only once finalized; staging at finalized heights is replaced.
	e.chain.Mint(t, e.chain.Agent.Address, 13)
	newFin := e.chain.Finalize(t)
	st = tick(t, e.ix)
	if st.Deposits != 1 || st.Cursor != newFin {
		t.Fatalf("finalizing tick = %+v", st)
	}
	if got := e.available(t); got != before+13 {
		t.Fatalf("available = %d, want %d", got, before+13)
	}
	if n := e.count(t, `SELECT count(*) FROM chain_blocks WHERE chain_id = $1 AND NOT finalized`, id); n != 0 {
		t.Fatalf("staging rows left at finalized heights: %d", n)
	}
}

// laggingBackend is a load-balanced RPC: its first answer for the cursor
// height comes from a backend that has a stale side block there, and its
// finalized head comes from heads in turn.
type laggingBackend struct {
	*fakeChain
	staleAt int
	stale   atomic.Bool // the next read of staleAt is stale
	heads   []int64
	calls   atomic.Int64
}

func (l *laggingBackend) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n != nil && n.IsInt64() && n.Int64() == int64(l.staleAt) && l.stale.CompareAndSwap(true, false) {
		h := types.CopyHeader(l.header(l.staleAt))
		h.Extra = []byte("stale side block")
		return h, nil
	}
	return l.fakeChain.HeaderByNumber(ctx, n)
}

func (l *laggingBackend) Finalized(ctx context.Context) (*types.Header, error) {
	i := int(l.calls.Add(1)) - 1
	return l.fakeChain.HeaderByNumber(ctx, big.NewInt(l.heads[min(i, len(l.heads)-1)]))
}

// A lagging backend is not an I8 violation: a finalized head below the
// cursor fails the tick before the hash check (even if that backend has
// another block at the cursor height), and so does a mismatch that the same
// source does not confirm with a finalized head at or above the cursor.
func TestIndexerLaggingBackendIsNotAHalt(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(20)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	tick(t, ix)

	// Behind the cursor, with a side block at the cursor height.
	f.rewrite(10, "stale")
	f.setFinalized(8)
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrFinalityRegressed) || ix.Halted() != nil {
		t.Fatalf("err = %v, halted = %v", err, ix.Halted())
	}
	f.rewrite(10, "")
	f.setFinalized(12)
	tick(t, ix)

	// Load-balanced: the head comes from an up-to-date backend, the cursor
	// block from a stale one, and the recheck of the head from a lagging one.
	lb := &laggingBackend{fakeChain: f, staleAt: 12, heads: []int64{14, 9}}
	lb.stale.Store(true)
	ix.Primary = indexer.Source{Name: "lb", Head: lb, Chain: lb}
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrFinalityRegressed) || ix.Halted() != nil {
		t.Fatalf("err = %v, halted = %v", err, ix.Halted())
	}
	lb.heads = []int64{14}
	lb.calls.Store(0)
	if st := tick(t, ix); st.Cursor != 14 {
		t.Fatalf("stats = %+v", st)
	}
}

// The indexer's lock is never held across I/O: Halted, Status and Finalized
// answer while a tick waits on the RPC, and a tick that hangs ends at
// TickTimeout.
func TestIndexerTickDoesNotBlockReaders(t *testing.T) {
	pool := pgtest.Pool(t)
	pgtest.NewAgent(t, pool) // a wallet, so the tick queries logs
	f := newFakeChain(20)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	tick(t, ix)

	entered := make(chan struct{}, 1)
	f.onFilter = func(ctx context.Context, _ ethereum.FilterQuery) ([]types.Log, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.setFinalized(15)
	ix.TickTimeout = 2 * time.Second
	done := make(chan error, 1)
	go func() {
		_, err := ix.Tick(context.Background())
		done <- err
	}()
	<-entered
	answered := make(chan struct{})
	go func() {
		_ = ix.Halted()
		_ = ix.Status()
		_, _ = ix.Finalized(context.Background())
		close(answered)
	}()
	select {
	case <-answered:
	case err := <-done:
		t.Fatalf("readers waited for the tick (%v)", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("hung tick = %v, want the tick timeout", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("tick did not time out")
	}
	if c := loadCursor(t, ix); c.Number != 10 {
		t.Fatalf("cursor = %d", c.Number)
	}
}

// Finalized serves the cursor block once the indexer verified it: nothing
// before the first tick (a poller reading its head here does not settle or
// void after a restart before the I8 check), and nothing once halted.
func TestIndexerFinalizedIsTheVerifiedCursor(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(40)
	f.setFinalized(30)
	ix := fakeIndexer(t, pool, f)
	ix.MaxRange, ix.MaxRangesPerTick = 5, 2

	if _, err := ix.Finalized(t.Context()); !errors.Is(err, indexer.ErrNotVerified) {
		t.Fatalf("before the first tick: %v", err)
	}
	p := &finality.Poller{DB: pool, Head: ix, Network: ix.Network, Halted: ix.Halted}
	if _, err := p.Tick(t.Context()); !errors.Is(err, indexer.ErrNotVerified) {
		t.Fatalf("poller before the first tick: %v", err)
	}
	// Catching up: the head served is the cursor, not the node's head.
	st := tick(t, ix)
	if st.Cursor != 10 || st.Lag != 20 {
		t.Fatalf("bounded tick = %+v", st)
	}
	h, err := ix.Finalized(t.Context())
	if err != nil || h.Hash() != f.header(10).Hash() {
		t.Fatalf("Finalized = %v, %v", h, err)
	}
	// A restarted indexer verifies the stored cursor first.
	again := fakeIndexer(t, pool, f)
	again.Network, again.MaxRange = ix.Network, 5
	if _, err := again.Finalized(t.Context()); !errors.Is(err, indexer.ErrNotVerified) {
		t.Fatalf("restarted: %v", err)
	}
	f.rewrite(10, "another chain")
	if _, err := again.Tick(t.Context()); !errors.Is(err, indexer.ErrFinalizedHashMismatch) {
		t.Fatalf("restarted tick: %v", err)
	}
	if _, err := again.Finalized(t.Context()); !errors.Is(err, indexer.ErrFinalizedHashMismatch) {
		t.Fatalf("halted: %v", err)
	}
}

// Logs the query did not ask for are refused, the range is not committed,
// and the indexer does not halt: another block hash at the height, a block
// outside the range (above the finalized head), another contract, a
// transfer between two addresses that are not agent wallets.
func TestIndexerRejectsInconsistentLogs(t *testing.T) {
	pool := pgtest.Pool(t)
	agent := pgtest.NewAgent(t, pool)
	f := newFakeChain(30)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	tick(t, ix)
	f.setFinalized(15)
	token := ix.Tokens[0]
	sideBlock := types.CopyHeader(f.header(12))
	sideBlock.Extra = []byte("side")
	for name, bad := range map[string]types.Log{
		"side block":       transferLog(token, sideBlock, pgtest.RandomAddress(), agent.Wallet, 5, 1),
		"above the head":   transferLog(token, f.header(20), pgtest.RandomAddress(), agent.Wallet, 5, 2),
		"another contract": transferLog(pgtest.RandomAddress(), f.header(12), pgtest.RandomAddress(), agent.Wallet, 5, 3),
		"not a wallet":     transferLog(token, f.header(12), pgtest.RandomAddress(), pgtest.RandomAddress(), 5, 4),
	} {
		f.onFilter = func(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
			if q.BlockHash != nil {
				return f.filter(q)
			}
			return []types.Log{bad}, nil
		}
		if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrInconsistentLogs) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if ix.Halted() != nil {
		t.Fatalf("halted: %v", ix.Halted())
	}
	if c := loadCursor(t, ix); c.Number != 10 {
		t.Fatalf("cursor = %d", c.Number)
	}
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM chain_events WHERE chain_id = $1`, chainIDOf(t, ix).Int64()).Scan(&n); err != nil || n != 0 {
		t.Fatalf("events = %d, %v", n, err)
	}
	f.onFilter = nil
	if st := tick(t, ix); st.Cursor != 15 {
		t.Fatalf("stats = %+v", st)
	}
}

// Two indexers on one chain: the one that loses the compare-and-set rolls
// back its whole range (no second deposit) with ErrCursorMoved.
func TestIndexerCursorMovedRollsBack(t *testing.T) {
	pool := pgtest.Pool(t)
	agent := pgtest.NewAgent(t, pool)
	f := newFakeChain(20)
	f.setFinalized(10)
	ix1 := fakeIndexer(t, pool, f)
	ix1.RecordDeposits = true
	tick(t, ix1)
	dep := transferLog(ix1.Tokens[0], f.header(12), pgtest.RandomAddress(), agent.Wallet, 9, 7)
	f.logs = append(f.logs, dep)
	f.setFinalized(15)

	// ix2 reads its logs, then ix1 indexes the same range before ix2 commits.
	var once sync.Once
	racing := &fakeChain{headers: f.headers, finalized: 15, logs: f.logs}
	racing.onFilter = func(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
		once.Do(func() { tick(t, ix1) })
		return f.filter(q)
	}
	ix2 := &indexer.Indexer{DB: pool, Primary: indexer.Source{Head: f, Chain: racing}, Network: ix1.Network,
		Tokens: ix1.Tokens, RecordDeposits: true, Log: quiet()}
	if _, err := ix2.Tick(t.Context()); !errors.Is(err, indexer.ErrCursorMoved) {
		t.Fatalf("err = %v", err)
	}
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM ledger_transactions WHERE kind = 'fund' AND external_ref = $1`,
		indexer.EventRef(chainIDOf(t, ix1), dep.TxHash, dep.Index)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("deposits = %d, %v", n, err)
	}
	if c := loadCursor(t, ix1); c.Number != 15 || ix2.Halted() != nil {
		t.Fatalf("cursor = %d, halted %v", c.Number, ix2.Halted())
	}
}

// A block stored as finalized whose hash the node no longer reports, met
// while indexing a range, halts the indexer (I8).
func TestIndexerHaltsOnStoredBlockMismatch(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(20)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	ix.MaxRange = 2
	tick(t, ix)
	id := chainIDOf(t, ix).Int64()
	if err := store.InTx(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized)
			VALUES ($1, 12, $2, $3, 1012, true)`, id, common.Hash{0x12}.Bytes(), f.header(11).Hash().Bytes())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.setFinalized(15)
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrFinalizedHashMismatch) || ix.Halted() == nil {
		t.Fatalf("err = %v, halted = %v", err, ix.Halted())
	}
	if c := loadCursor(t, ix); c.Number != 10 {
		t.Fatalf("cursor = %d", c.Number)
	}
}

// eth_getLogs limits: a range the provider refuses is halved until it
// passes; a provider that refuses everything leaves the cursor behind, which
// is reported (Behind, Status) after StallAfter while the head moves.
func TestIndexerAdaptsRangeAndReportsLag(t *testing.T) {
	pool := pgtest.Pool(t)
	pgtest.NewAgent(t, pool)
	f := newFakeChain(200)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	clk := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	ix.Now, ix.StallAfter, ix.MaxRange = clk.Now, time.Minute, 100
	tick(t, ix)

	var widest atomic.Uint64
	f.onFilter = func(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
		if q.BlockHash == nil {
			n := q.ToBlock.Uint64() - q.FromBlock.Uint64() + 1
			if n > 8 {
				return nil, errors.New("block range is too wide (max 8)")
			}
			widest.Store(max(widest.Load(), n))
		}
		return f.filter(q)
	}
	f.setFinalized(60)
	if st := tick(t, ix); st.Cursor != 60 || st.Lag != 0 || widest.Load() > 8 {
		t.Fatalf("stats = %+v, widest accepted range %d", st, widest.Load())
	}

	f.onFilter = func(context.Context, ethereum.FilterQuery) ([]types.Log, error) {
		return nil, errors.New("rate limited")
	}
	for i := range 3 {
		f.setFinalized(uint64(70 + i))
		clk.Advance(40 * time.Second)
		st, err := ix.Tick(t.Context())
		if err == nil {
			t.Fatal("tick succeeded")
		}
		if want := i >= 1; st.Behind != want || ix.Status().Behind != want || st.Stalled {
			t.Fatalf("tick %d: %+v, status %+v", i, st, ix.Status())
		}
		if ix.Status().Lag != uint64(10+i) || ix.Status().Cursor != 60 {
			t.Fatalf("status = %+v", ix.Status())
		}
	}
	f.onFilter = nil
	if st := tick(t, ix); st.Behind || ix.Status().Behind || st.Cursor != 72 {
		t.Fatalf("after recovery: %+v", st)
	}
}

// A log backend that has not reached the range's last block may answer
// eth_getLogs by range with nothing: the range is committed only once the
// backend knows that block by hash.
func TestIndexerRefusesRangeTheLogBackendLacks(t *testing.T) {
	pool := pgtest.Pool(t)
	pgtest.NewAgent(t, pool)
	f := newFakeChain(20)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	tick(t, ix)
	f.onFilter = func(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
		if q.BlockHash != nil {
			return nil, errors.New("unknown block")
		}
		return nil, nil
	}
	f.setFinalized(15)
	if _, err := ix.Tick(t.Context()); err == nil || ix.Halted() != nil {
		t.Fatalf("err = %v, halted = %v", err, ix.Halted())
	}
	if c := loadCursor(t, ix); c.Number != 10 {
		t.Fatalf("cursor = %d", c.Number)
	}
	f.onFilter = nil
	if st := tick(t, ix); st.Cursor != 15 {
		t.Fatalf("stats = %+v", st)
	}
}

// With a quorum, every block stored as finalized (here the end of a range
// below the agreed head) must be the quorum RPC's block too.
func TestIndexerQuorumChecksStoredBlocks(t *testing.T) {
	pool := pgtest.Pool(t)
	a, b := newFakeChain(30), newFakeChain(30)
	a.setFinalized(20)
	b.setFinalized(20)
	b.rewrite(10, "fork")
	ix := fakeIndexer(t, pool, a)
	ix.Quorum = &indexer.Source{Name: "quorum", Head: b, Chain: b}
	ix.MaxRange = 10
	if _, err := ix.Tick(t.Context()); !errors.Is(err, indexer.ErrQuorumMismatch) || !errors.Is(ix.Halted(), indexer.ErrQuorumMismatch) {
		t.Fatalf("err = %v, halted = %v", err, ix.Halted())
	}
	if c := loadCursor(t, ix); c.Number != 0 {
		t.Fatalf("cursor = %d", c.Number)
	}
}

// Staging reads one header per new block (plus one), and staged blocks
// above a lagging node's latest block are kept, not counted as a reorg.
func TestIndexerStagingWalksDownAndKeepsAboveLaggingLatest(t *testing.T) {
	pool := pgtest.Pool(t)
	f := newFakeChain(31)
	f.setFinalized(10)
	ix := fakeIndexer(t, pool, f)
	ix.Staging = true
	if st := tick(t, ix); st.Staged != 20 {
		t.Fatalf("first staging tick = %+v", st)
	}
	staged := func() int {
		var n int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM chain_blocks WHERE chain_id = $1 AND NOT finalized`,
			chainIDOf(t, ix).Int64()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	lagging := uint64(25)
	f.setLatest(&lagging)
	f.reads.Store(0)
	if st := tick(t, ix); st.Staged != 0 || st.StagingDropped != 0 || staged() != 20 {
		t.Fatalf("lagging latest: %+v, staged rows %d", st, staged())
	}
	if r := f.reads.Load(); r != 2 { // the cursor block, and block 25
		t.Fatalf("header reads = %d", r)
	}
	f.setLatest(nil)
	f.extend(5)
	f.reads.Store(0)
	if st := tick(t, ix); st.Staged != 5 || st.StagingDropped != 0 || staged() != 25 {
		t.Fatalf("new blocks: %+v, staged rows %d", st, staged())
	}
	if r := f.reads.Load(); r != 7 { // the cursor block, 35..31, and 30
		t.Fatalf("header reads = %d", r)
	}
}
