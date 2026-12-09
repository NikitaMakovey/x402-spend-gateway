package recon_test

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	x402 "github.com/x402-foundation/x402/go/v2"
	x402types "github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/indexer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recon"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

// The reconciler's checks against real payments, injected discrepancies and
// wallet balances are in test/e2e (recon_test.go); these cover the window
// handling, outflow pairing, the posts branches (offline too), staleness and
// the run records, on hand-written chain data and a fake token.

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

var chainIDs atomic.Int64

func init() { chainIDs.Store(50_000) }

func TestRunNeedsACursor(t *testing.T) {
	r := &recon.Reconciler{DB: pgtest.Pool(t), Network: "eip155:49999"}
	if _, err := r.Run(t.Context(), recon.Window{}); !errors.Is(err, recon.ErrNoCursor) {
		t.Fatalf("err = %v", err)
	}
	from, at := uint64(1), time.Now()
	if _, err := r.Run(t.Context(), recon.Window{FromBlock: &from, ToTime: &at}); err == nil {
		t.Fatal("blocks and times together accepted")
	}
}

// Blocks 0..30 finalized at 1000 + 10*n (seconds); an unrecorded inflow into
// an agent wallet at block 10 and another at block 20. A time window selects
// the blocks whose timestamps fall inside it.
func TestRunWindows(t *testing.T) {
	pool := pgtest.Pool(t)
	id := chainIDs.Add(1)
	agent := pgtest.NewAgent(t, pool)
	token := pgtest.RandomAddress()
	hash := func(n int64) []byte { return crypto.Keccak256([]byte(strconv.FormatInt(n, 10))) }
	err := store.InTx(t.Context(), pool, func(tx pgx.Tx) error {
		for _, n := range []int64{0, 10, 20, 30} {
			if _, err := tx.Exec(t.Context(), `
				INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized)
				VALUES ($1, $2, $3, $4, $5, true)`, id, n, hash(n), hash(n+100), 1000+10*n); err != nil {
				return err
			}
		}
		for i, n := range []int64{10, 20} {
			if _, err := tx.Exec(t.Context(), `
				INSERT INTO chain_events (chain_id, tx_hash, log_index, block_number, block_hash, token, kind, from_addr, to_addr, value)
				VALUES ($1, $2, 0, $3, $4, $5, 'transfer', $6, $7, 5)`,
				id, hash(n+200+int64(i)), n, hash(n), token.Bytes(), pgtest.RandomAddress().Bytes(), agent.Wallet.Bytes()); err != nil {
				return err
			}
		}
		_, err := tx.Exec(t.Context(), `
			INSERT INTO indexer_cursor (chain_id, last_finalized_number, last_finalized_hash, start_number)
			VALUES ($1, 30, $2, 0)`, id, hash(30))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &recon.Reconciler{DB: pool, Network: "eip155:" + itoa(id), Tokens: []common.Address{token}}

	all, err := r.Run(t.Context(), recon.Window{})
	if err != nil {
		t.Fatal(err)
	}
	if all.Count(recon.KindUnrecordedInflow) != 2 || all.BalancesChecked || all.ToBlock != 30 || all.Cursor.Number != 30 {
		t.Fatalf("whole range = %+v", all)
	}
	for _, c := range []struct {
		name string
		w    recon.Window
		want int
	}{
		{"blocks 0..15", recon.Window{FromBlock: ptr(uint64(0)), ToBlock: ptr(uint64(15))}, 1},
		{"blocks 11..", recon.Window{FromBlock: ptr(uint64(11))}, 1},
		{"blocks to beyond the cursor", recon.Window{ToBlock: ptr(uint64(1_000))}, 2},
		{"time [1100, 1200)", recon.Window{FromTime: ptr(time.Unix(1100, 0)), ToTime: ptr(time.Unix(1200, 0))}, 1},
		{"time [1101, 1300)", recon.Window{FromTime: ptr(time.Unix(1101, 0)), ToTime: ptr(time.Unix(1300, 0))}, 1},
		{"time from 1201", recon.Window{FromTime: ptr(time.Unix(1201, 0))}, 0},
		{"time before everything", recon.Window{ToTime: ptr(time.Unix(999, 0))}, 0},
	} {
		rep, err := r.Run(t.Context(), c.w)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := rep.Count(recon.KindUnrecordedInflow); got != c.want {
			t.Errorf("%s: %d inflows (blocks %d..%d), want %d", c.name, got, rep.FromBlock, rep.ToBlock, c.want)
		}
	}
	var stored int
	if err := pool.QueryRow(t.Context(), `
		SELECT count(*) FROM recon_runs WHERE chain_id = $1 AND status = 'discrepancies' AND finished_at IS NOT NULL
		  AND summary->>'network' = $2`, id, r.Network).Scan(&stored); err != nil || stored < 5 {
		t.Fatalf("stored runs = %d, %v", stored, err)
	}
}

func ptr[T any](v T) *T { return &v }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// chainData writes finalized blocks (number → timestamp), with hashes
// derived from (chain id, number), and returns the hash function.
func chainData(t *testing.T, pool *pgxpool.Pool, id int64, blocks map[int64]int64) func(n int64) []byte {
	t.Helper()
	hash := func(n int64) []byte { return crypto.Keccak256([]byte(itoa(id) + "/" + itoa(n))) }
	if err := store.InTx(t.Context(), pool, func(tx pgx.Tx) error {
		for n, ts := range blocks {
			if _, err := tx.Exec(t.Context(), `
				INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized)
				VALUES ($1, $2, $3, $4, $5, true)`, id, n, hash(n), hash(n-1), ts); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return hash
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) error {
	t.Helper()
	return store.InTx(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), sql, args...)
		return err
	})
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if err := exec(t, pool, sql, args...); err != nil {
		t.Fatal(err)
	}
}

// Transfers out of an agent wallet: one with value zero (anyone can emit it
// with transferFrom), and a batch (one transaction) with an
// AuthorizationUsed, the transfer it authorized, and a second, plain
// transfer. Only the plain transfer and the authorization without an intent
// are onchain_no_intent.
func TestPlainOutflowsPairing(t *testing.T) {
	pool := pgtest.Pool(t)
	id := chainIDs.Add(1)
	agent := pgtest.NewAgent(t, pool)
	token, payee, other := pgtest.RandomAddress(), pgtest.RandomAddress(), pgtest.RandomAddress()
	hash := chainData(t, pool, id, map[int64]int64{0: 1000, 5: 1050, 6: 1060})
	poison, batch := common.Hash{0x01}, common.Hash{0x02}
	ins := func(tx common.Hash, idx, block int64, kind string, auth, nonce, from, to []byte, value any) {
		t.Helper()
		mustExec(t, pool, `
			INSERT INTO chain_events (chain_id, tx_hash, log_index, block_number, block_hash, token, kind, authorizer, nonce, from_addr, to_addr, value)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			id, tx.Bytes(), idx, block, hash(block), token.Bytes(), kind, auth, nonce, from, to, value)
	}
	w := agent.Wallet.Bytes()
	ins(poison, 0, 5, "transfer", nil, nil, w, other.Bytes(), 0)
	ins(batch, 0, 6, "authorization_used", w, common.Hash{0xaa}.Bytes(), nil, nil, nil)
	ins(batch, 1, 6, "transfer", nil, nil, w, payee.Bytes(), 5)
	ins(batch, 2, 6, "transfer", nil, nil, w, other.Bytes(), 7)
	mustExec(t, pool, `INSERT INTO indexer_cursor (chain_id, last_finalized_number, last_finalized_hash, start_number) VALUES ($1, 6, $2, 0)`,
		id, hash(6))

	r := &recon.Reconciler{DB: pool, Network: "eip155:" + itoa(id), Now: func() time.Time { return time.Unix(1060, 0) }}
	rep, err := r.Run(t.Context(), recon.Window{})
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	for _, d := range rep.Discrepancies {
		if d.Kind != recon.KindOnchainNoIntent {
			t.Fatalf("unexpected %+v", d)
		}
		refs[d.ChainRef] = true
	}
	chain := big.NewInt(id)
	want := map[string]bool{indexer.EventRef(chain, batch, 0): true, indexer.EventRef(chain, batch, 2): true}
	if len(refs) != len(want) || !refs[indexer.EventRef(chain, batch, 0)] || !refs[indexer.EventRef(chain, batch, 2)] {
		t.Fatalf("findings %v, want %v (not the zero-value transfer, not the authorized one)", refs, want)
	}
	if rep.Stale || rep.Status != "discrepancies" {
		t.Fatalf("status %q, stale %v", rep.Status, rep.Stale)
	}
}

// fakeToken answers authorizationState and balanceOf at any block hash.
type fakeToken struct {
	used     map[[2]common.Hash]bool
	balances map[common.Address]*big.Int
}

var (
	selAuthorizationState = crypto.Keccak256([]byte("authorizationState(address,bytes32)"))[:4]
	selBalanceOf          = crypto.Keccak256([]byte("balanceOf(address)"))[:4]
)

func (f *fakeToken) CallContractAtHash(_ context.Context, msg ethereum.CallMsg, _ common.Hash) ([]byte, error) {
	out := make([]byte, 32)
	switch {
	case bytes.HasPrefix(msg.Data, selAuthorizationState):
		k := [2]common.Hash{common.BytesToHash(msg.Data[4:36]), common.BytesToHash(msg.Data[36:68])}
		if f.used[k] {
			out[31] = 1
		}
	case bytes.HasPrefix(msg.Data, selBalanceOf):
		if v := f.balances[common.BytesToAddress(msg.Data[4:36])]; v != nil {
			v.FillBytes(out)
		}
	default:
		return nil, errors.New("fakeToken: unknown method")
	}
	return out, nil
}

func (f *fakeToken) setUsed(from common.Address, nonce [32]byte) {
	if f.used == nil {
		f.used = map[[2]common.Hash]bool{}
	}
	f.used[[2]common.Hash{common.BytesToHash(from.Bytes()), nonce}] = true
}

// postEnv is a network with one agent whose payment the ledger posted.
type postEnv struct {
	pool    *pgxpool.Pool
	id      int64
	network string
	agent   agents.Agent
	token   common.Address
	auth    intents.Authorization
	hash    func(int64) []byte
}

const sellerOrigin = "https://seller.example"

// newPostEnv reserves a payment as the gateway does (its authorization
// window starts at reservedAt), and posts it in the ledger now.
func newPostEnv(t *testing.T, reservedAt time.Time) *postEnv {
	t.Helper()
	pool := pgtest.Pool(t)
	id := chainIDs.Add(1)
	e := &postEnv{pool: pool, id: id, network: "eip155:" + itoa(id), agent: pgtest.NewAgent(t, pool), token: pgtest.RandomAddress()}
	payTo := pgtest.RandomAddress()
	pgtest.PutPolicy(t, pool, e.agent.ID, pgtest.OpenRules(sellerOrigin, payTo))
	asset := ledger.Asset{Network: e.network, Token: e.token}
	u, _ := url.Parse(sellerOrigin + "/paid")
	var intent intents.Intent
	if err := store.InTx(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := ledger.Fund(t.Context(), tx, ledger.FundRequest{
			Wallet: e.agent.Wallet, Asset: asset, Amount: big.NewInt(1_000), ExternalRef: "test:" + uuid.NewString(),
		}); err != nil {
			return err
		}
		res, err := payments.Reserve(t.Context(), tx, payments.ReserveRequest{
			AgentID: e.agent.ID, Wallet: e.agent.Wallet, URL: u, Resource: &x402types.ResourceInfo{URL: u.String()},
			Now: reservedAt,
			Choices: []requirements.Choice{{
				Requirement: x402types.PaymentRequirements{Scheme: "exact", Network: e.network, Asset: e.token.Hex(),
					Amount: "100", PayTo: payTo.Hex(), MaxTimeoutSeconds: 60},
				Asset: config.Asset{Network: x402.Network(e.network), Address: strings.ToLower(e.token.Hex()), Decimals: 6,
					Domain: config.EIP712Domain{Name: "USDC", Version: "2"}},
				Token: e.token, PayTo: payTo, Amount: big.NewInt(100), Window: time.Minute,
			}},
		})
		if err != nil {
			return err
		}
		e.auth, intent = res.Authorization, res.Intent
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Settled later, as the poller does.
	if err := store.InTx(t.Context(), pool, func(tx pgx.Tx) error {
		res := payments.Reservation{Intent: intent}
		if _, err := ledger.Post(t.Context(), tx, ledger.PostRequest{
			IntentID: res.Intent.ID, Origin: res.Intent.Origin,
			ExternalRef: payments.SettlementRef(big.NewInt(id), e.auth.From, e.auth.Nonce),
		}); err != nil {
			return err
		}
		return intents.Transition(t.Context(), tx, res.Intent.ID, intents.StateAuthorized, intents.StateSettled)
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

// chain stores blocks and points the cursor at the highest one (start: the
// lowest), as the indexer would.
func (e *postEnv) chain(t *testing.T, blocks map[int64]int64) {
	t.Helper()
	e.hash = chainData(t, e.pool, e.id, blocks)
	lo, hi := int64(-1), int64(-1)
	for n := range blocks {
		if lo < 0 || n < lo {
			lo = n
		}
		hi = max(hi, n)
	}
	mustExec(t, e.pool, `INSERT INTO indexer_cursor (chain_id, last_finalized_number, last_finalized_hash, start_number) VALUES ($1, $2, $3, $4)`,
		e.id, hi, e.hash(hi), lo)
}

func (e *postEnv) reconcile(t *testing.T, chain *fakeToken) recon.Report {
	t.Helper()
	r := &recon.Reconciler{DB: e.pool, Network: e.network, PostGrace: time.Nanosecond}
	if chain != nil {
		r.Chain = chain
	}
	rep, err := r.Run(t.Context(), recon.Window{})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// While the indexer catches up, its cursor row is fresh but the cursor
// block is old: a post newer than the cursor block is pending, not
// posted_not_onchain, and the run is stale. Once the cursor block is past
// the post, the missing AuthorizationUsed is reported (offline as well).
func TestPostsJudgedByCursorBlockTime(t *testing.T) {
	now := time.Now()
	e := newPostEnv(t, now)
	// Cursor created after the post (updated_at is fresh), at a block an
	// hour old.
	e.chain(t, map[int64]int64{0: now.Add(-2 * time.Hour).Unix(), 10: now.Add(-time.Hour).Unix()})
	for _, chain := range []*fakeToken{nil, {}} {
		rep := e.reconcile(t, chain)
		if rep.Count(recon.KindPostedNotOnchain) != 0 || rep.PendingPosts != 1 {
			t.Fatalf("catching up (chain %v): %+v", chain != nil, rep)
		}
		if !rep.Stale || rep.Clean() || rep.Status != "stale" || rep.CursorLag < 3500 {
			t.Fatalf("stale run: status %q, stale %v, lag %d", rep.Status, rep.Stale, rep.CursorLag)
		}
	}
	// The indexer reaches a block past the post.
	mustExec(t, e.pool, `INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized) VALUES ($1, 20, $2, $3, $4, true)`,
		e.id, e.hash(20), e.hash(19), now.Add(time.Minute).Unix())
	mustExec(t, e.pool, `UPDATE indexer_cursor SET last_finalized_number = 20, last_finalized_hash = $2 WHERE chain_id = $1`, e.id, e.hash(20))
	for _, chain := range []*fakeToken{nil, {}} {
		rep := e.reconcile(t, chain)
		if rep.Count(recon.KindPostedNotOnchain) != 1 || rep.PendingPosts != 0 || rep.Stale || rep.Status != "discrepancies" {
			t.Fatalf("past the post (chain %v): %+v", chain != nil, rep)
		}
	}
}

// The posts branches: canceled onchain, authorizationState true without an
// indexed event, an authorization that expired before the indexer's start
// block (forged post: reported with a chain client, pending without one;
// skipped when it did execute before the start).
func TestPostsBranches(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name       string
		preStart   bool
		cancel     bool
		used       bool
		offline    bool
		wantReason string // "" means no finding
		wantPend   int
	}{
		{name: "canceled", cancel: true, wantReason: "canceled"},
		{name: "used but not indexed", used: true, wantReason: "authorizationState is true"},
		{name: "expired before the start, unused", preStart: true, wantReason: "expired before the indexer's start block"},
		{name: "expired before the start, offline", preStart: true, offline: true, wantPend: 1},
		{name: "expired before the start, used before it", preStart: true, used: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPostEnv(t, now)
			start := now.Add(-10 * time.Minute)
			if tc.preStart {
				start = now.Add(time.Hour) // past validBefore (now + 1m)
			}
			e.chain(t, map[int64]int64{100: start.Unix(), 110: now.Add(2 * time.Hour).Unix()})
			if tc.cancel {
				mustExec(t, e.pool, `
					INSERT INTO chain_events (chain_id, tx_hash, log_index, block_number, block_hash, token, kind, authorizer, nonce)
					VALUES ($1, $2, 0, 110, $3, $4, 'authorization_canceled', $5, $6)`,
					e.id, common.Hash{0xcc}.Bytes(), e.hash(110), e.token.Bytes(), e.auth.From.Bytes(), e.auth.Nonce[:])
			}
			chain := &fakeToken{}
			if tc.used || tc.cancel {
				chain.setUsed(e.auth.From, e.auth.Nonce)
			}
			if tc.offline {
				chain = nil
			}
			r := &recon.Reconciler{DB: e.pool, Network: e.network, PostGrace: time.Nanosecond,
				Now: func() time.Time { return now.Add(2 * time.Hour) }}
			if chain != nil {
				r.Chain = chain
			}
			rep, err := r.Run(t.Context(), recon.Window{})
			if err != nil {
				t.Fatal(err)
			}
			if rep.PendingPosts != tc.wantPend {
				t.Fatalf("pending = %d, want %d", rep.PendingPosts, tc.wantPend)
			}
			if tc.wantReason == "" {
				if !rep.Clean() {
					t.Fatalf("want clean: %+v", rep)
				}
				return
			}
			if len(rep.Discrepancies) != 1 || rep.Discrepancies[0].Kind != recon.KindPostedNotOnchain ||
				!strings.Contains(rep.Discrepancies[0].Details["reason"].(string), tc.wantReason) {
				t.Fatalf("findings = %+v, want posted_not_onchain %q", rep.Discrepancies, tc.wantReason)
			}
		})
	}
}

// Runs are evidence: a failed run is recorded with its error; a finished run
// cannot be changed, deleted, or given more findings.
func TestRunsAreRecorded(t *testing.T) {
	pool := pgtest.Pool(t)
	id := chainIDs.Add(1)
	r := &recon.Reconciler{DB: pool, Network: "eip155:" + itoa(id)}
	if _, err := r.Run(t.Context(), recon.Window{}); !errors.Is(err, recon.ErrNoCursor) {
		t.Fatalf("err = %v", err)
	}
	var (
		status, msg string
		finished    bool
	)
	if err := pool.QueryRow(t.Context(), `
		SELECT status, error, finished_at IS NOT NULL FROM recon_runs WHERE chain_id = $1`, id).Scan(&status, &msg, &finished); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !finished || !strings.Contains(msg, "no cursor") {
		t.Fatalf("failed run = %q, %q, finished %v", status, msg, finished)
	}

	hash := chainData(t, pool, id, map[int64]int64{0: 1000})
	mustExec(t, pool, `INSERT INTO indexer_cursor (chain_id, last_finalized_number, last_finalized_hash, start_number) VALUES ($1, 0, $2, 0)`,
		id, hash(0))
	r.Now = func() time.Time { return time.Unix(1000, 0) }
	rep, err := r.Run(t.Context(), recon.Window{})
	if err != nil || rep.Status != "clean" {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	for name, sql := range map[string]string{
		"edit status":  `UPDATE recon_runs SET status = 'discrepancies' WHERE id = $1`,
		"edit summary": `UPDATE recon_runs SET summary = '{}' WHERE id = $1`,
		"delete":       `DELETE FROM recon_runs WHERE id = $1`,
		"add finding":  `INSERT INTO recon_discrepancies (run_id, kind, details) VALUES ($1, 'stuck_submitted', '{}')`,
	} {
		pgErr, ok := store.PgError(exec(t, pool, sql, rep.RunID))
		if !ok || pgErr.Code != store.CodeInsufficientPrivilege {
			t.Errorf("%s: err = %v, want insufficient_privilege", name, pgErr)
		}
	}
}
