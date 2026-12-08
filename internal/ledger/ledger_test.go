package ledger_test

import (
	"context"
	"errors"
	"flag"
	"math/big"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) {
	// Each rapid check runs dozens of database transactions: default to 25
	// checks instead of 100. -rapid.checks or RAPID_CHECKS override it.
	flag.Parse()
	if _, env := os.LookupEnv("RAPID_CHECKS"); !env && !flagSet("rapid.checks") {
		_ = flag.Set("rapid.checks", "25")
	}
	os.Exit(pgtest.Main(m))
}

func flagSet(name string) (set bool) {
	flag.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

const origin = "https://seller.example"

// failer is the part of testing.TB that *rapid.T also implements.
type failer interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// fixture is an agent with a fresh token, so balances start at zero and
// tests do not see each other's entries.
type fixture struct {
	t     failer
	pool  *pgxpool.Pool
	agent agents.Agent
	asset ledger.Asset
}

func newFixture(t testing.TB) *fixture {
	t.Helper()
	pool := pgtest.Pool(t)
	return &fixture{
		t:     t,
		pool:  pool,
		agent: pgtest.NewAgent(t, pool),
		asset: ledger.Asset{Network: "eip155:80002", Token: pgtest.RandomAddress()},
	}
}

// intent creates an authorized intent (the state that carries a hold).
func (f *fixture) intent(amount int64) intents.Intent {
	f.t.Helper()
	ctx := context.Background()
	in, err := intents.Create(ctx, f.pool, intents.New{
		AgentID: f.agent.ID, ResourceURL: origin + "/paid", Origin: origin, Scheme: "exact",
		Network: f.asset.Network, Asset: f.asset.Token, PayTo: pgtest.RandomAddress(), Amount: big.NewInt(amount),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := intents.Transition(ctx, f.pool, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
		f.t.Fatal(err)
	}
	in.State = intents.StateAuthorized
	return in
}

func (f *fixture) tx(fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(context.Background(), f.pool, fn)
}

func (f *fixture) fund(amount int64) {
	f.t.Helper()
	err := f.tx(func(tx pgx.Tx) error {
		_, err := ledger.Fund(context.Background(), tx, ledger.FundRequest{
			Wallet: f.agent.Wallet, Asset: f.asset, Amount: big.NewInt(amount), ExternalRef: "fund:" + uuid.NewString(),
		})
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) hold(in intents.Intent) error {
	return f.tx(func(tx pgx.Tx) error {
		_, err := ledger.Hold(context.Background(), tx, ledger.HoldRequest{
			IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: in.Amount,
		})
		return err
	})
}

// post posts the hold and settles the intent in one transaction, as the
// finality poller does (the database requires both or neither).
func (f *fixture) post(id uuid.UUID) error {
	return f.postRef(id, "eip3009:"+id.String())
}

func (f *fixture) postRef(id uuid.UUID, ref string) error {
	return f.tx(func(tx pgx.Tx) error { return postTx(tx, id, ref) })
}

func postTx(tx pgx.Tx, id uuid.UUID, ref string) error {
	ctx := context.Background()
	if _, err := ledger.Post(ctx, tx, ledger.PostRequest{IntentID: id, Origin: origin, ExternalRef: ref}); err != nil {
		return err
	}
	return intents.Transition(ctx, tx, id, intents.StateAuthorized, intents.StateSettled)
}

// void voids the hold and the intent in one transaction.
func (f *fixture) void(id uuid.UUID) error {
	return f.tx(func(tx pgx.Tx) error {
		_, err := voidTx(tx, id)
		return err
	})
}

func voidTx(tx pgx.Tx, id uuid.UUID) (uuid.UUID, error) {
	ctx := context.Background()
	txID, err := ledger.Void(ctx, tx, id, "")
	if err != nil {
		return uuid.Nil, err
	}
	return txID, intents.Transition(ctx, tx, id, intents.StateAuthorized, intents.StateVoided)
}

func (f *fixture) balance(code string) int64 {
	f.t.Helper()
	v, err := ledger.Balance(context.Background(), f.pool, code, f.asset)
	if err != nil {
		f.t.Fatal(err)
	}
	return v.Int64()
}

// expect checks available, held and expense balances and the trial balance.
func (f *fixture) expect(available, held, expense int64) {
	f.t.Helper()
	got := [3]int64{
		f.balance(ledger.WalletAccount(f.agent.Wallet)),
		f.balance(ledger.HeldAccount(f.agent.ID)),
		f.balance(ledger.ExpenseAccount(origin)),
	}
	if want := [3]int64{available, held, expense}; got != want {
		f.t.Fatalf("available/held/expense = %v, want %v", got, want)
	}
	tb, err := ledger.TrialBalance(context.Background(), f.pool, f.asset)
	if err != nil {
		f.t.Fatal(err)
	}
	if tb.Sign() != 0 {
		f.t.Fatalf("trial balance = %s, want 0", tb)
	}
}

func TestHoldPost(t *testing.T) {
	f := newFixture(t)
	f.fund(1000)
	f.expect(1000, 0, 0)
	if got := f.balance(ledger.EquityFunding); got != 1000 {
		t.Fatalf("equity:funding = %d, want 1000 (credit-normal)", got)
	}

	in := f.intent(300)
	if err := f.hold(in); err != nil {
		t.Fatal(err)
	}
	f.expect(700, 300, 0)
	if k, err := ledger.Resolution(context.Background(), f.pool, in.ID); err != nil || k != "" {
		t.Fatalf("Resolution = %q, %v; want open", k, err)
	}

	if err := f.post(in.ID); err != nil {
		t.Fatal(err)
	}
	f.expect(700, 0, 300)
	if k, err := ledger.Resolution(context.Background(), f.pool, in.ID); err != nil || k != ledger.KindPost {
		t.Fatalf("Resolution = %q, %v; want post", k, err)
	}
}

func TestHoldVoid(t *testing.T) {
	f := newFixture(t)
	f.fund(1000)
	in := f.intent(300)
	if err := f.hold(in); err != nil {
		t.Fatal(err)
	}
	var voided uuid.UUID
	err := f.tx(func(tx pgx.Tx) (err error) {
		voided, err = voidTx(tx, in.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.expect(1000, 0, 0)

	entries, err := ledger.Entries(context.Background(), f.pool, voided)
	if err != nil {
		t.Fatal(err)
	}
	want := []ledger.Entry{
		{Account: ledger.WalletAccount(f.agent.Wallet), Asset: f.asset, Side: ledger.Debit, Amount: big.NewInt(300)},
		{Account: ledger.HeldAccount(f.agent.ID), Asset: f.asset, Side: ledger.Credit, Amount: big.NewInt(300)},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v", entries)
	}
	for i := range want {
		e, w := entries[i], want[i]
		if e.Account != w.Account || e.Asset != w.Asset || e.Side != w.Side || e.Amount.Cmp(w.Amount) != 0 {
			t.Errorf("entry %d = %+v, want %+v", i, e, w)
		}
	}
}

// TestPostVoidExclusive: an intent is never both posted and voided (I12).
func TestPostVoidExclusive(t *testing.T) {
	f := newFixture(t)
	f.fund(1000)

	posted := f.intent(100)
	if err := f.hold(posted); err != nil {
		t.Fatal(err)
	}
	if err := f.post(posted.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.void(posted.ID); !errors.Is(err, ledger.ErrAlreadyPosted) {
		t.Fatalf("void after post: %v, want ErrAlreadyPosted", err)
	}
	if err := f.post(posted.ID); !errors.Is(err, ledger.ErrAlreadyPosted) {
		t.Fatalf("second post: %v, want ErrAlreadyPosted", err)
	}

	voided := f.intent(100)
	if err := f.hold(voided); err != nil {
		t.Fatal(err)
	}
	if err := f.void(voided.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.post(voided.ID); !errors.Is(err, ledger.ErrAlreadyVoided) || !errors.Is(err, ledger.ErrAlreadyResolved) {
		t.Fatalf("post after void: %v, want ErrAlreadyVoided", err)
	}
	f.expect(900, 0, 100)

	// The database enforces it too, without the Go pre-checks: a balanced
	// void for the posted intent is rejected by the unique index.
	err := f.tx(func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `
			INSERT INTO ledger_transactions (intent_id, kind, external_ref) VALUES ($1, 'void', $2)`,
			posted.ID, "raw:"+uuid.NewString())
		return err
	})
	if !store.IsConstraint(err, store.CodeUniqueViolation, "ledger_transactions_resolution_per_intent") {
		t.Fatalf("raw void after post: %v", err)
	}

	if err := f.post(f.intent(100).ID); !errors.Is(err, ledger.ErrNoHold) {
		t.Fatalf("post without hold: %v, want ErrNoHold", err)
	}
}

// TestConcurrentPostVoid races a post and a void past the Go pre-checks: the
// second waits on the unique index and fails once the first commits.
func TestConcurrentPostVoid(t *testing.T) {
	f := newFixture(t)
	f.fund(1000)
	in := f.intent(100)
	if err := f.hold(in); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	first, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(ctx) }()
	if err := postTx(first, in.ID, "eip3009:"+in.ID.String()); err != nil {
		t.Fatal(err)
	}

	voidErr := make(chan error, 1)
	go func() { voidErr <- f.void(in.ID) }()
	select {
	case err := <-voidErr:
		t.Fatalf("void finished while post was uncommitted: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-voidErr; !errors.Is(err, ledger.ErrAlreadyResolved) {
		t.Fatalf("racing void: %v, want ErrAlreadyResolved", err)
	}
	f.expect(900, 0, 100)
}

func TestHoldErrors(t *testing.T) {
	f := newFixture(t)
	f.fund(100)

	if err := f.hold(f.intent(101)); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("hold above balance: %v, want ErrInsufficientFunds", err)
	}
	in := f.intent(60)
	if err := f.hold(in); err != nil {
		t.Fatal(err)
	}
	if err := f.hold(in); !errors.Is(err, ledger.ErrDuplicateHold) {
		t.Fatalf("second hold: %v, want ErrDuplicateHold", err)
	}
	if err := f.hold(f.intent(41)); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("hold above available: %v, want ErrInsufficientFunds", err)
	}
	err := f.tx(func(tx pgx.Tx) error {
		_, err := ledger.Hold(context.Background(), tx, ledger.HoldRequest{
			IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: big.NewInt(0),
		})
		return err
	})
	if !errors.Is(err, ledger.ErrInvalidAmount) {
		t.Fatalf("zero hold: %v, want ErrInvalidAmount", err)
	}
	f.expect(40, 60, 0)
}

func TestExternalRefUnique(t *testing.T) {
	f := newFixture(t)
	f.fund(1000)
	a, b := f.intent(10), f.intent(10)
	for _, in := range []intents.Intent{a, b} {
		if err := f.hold(in); err != nil {
			t.Fatal(err)
		}
	}
	ref := "eip3009:" + uuid.NewString()
	if err := f.postRef(a.ID, ref); err != nil {
		t.Fatal(err)
	}
	// I5: the same onchain evidence cannot settle two intents.
	if err := f.postRef(b.ID, ref); !errors.Is(err, ledger.ErrDuplicateExternalRef) {
		t.Fatalf("reused external_ref: %v, want ErrDuplicateExternalRef", err)
	}
}

// TestConcurrentHoldsNoOverdraft: holds on one wallet serialize, so parallel
// holds never reserve more than was funded.
func TestConcurrentHoldsNoOverdraft(t *testing.T) {
	f := newFixture(t)
	f.fund(1000)
	const workers = 25 // 25 x 100 against 1000
	ins := make([]intents.Intent, workers)
	for i := range ins {
		ins[i] = f.intent(100)
	}
	var (
		wg               sync.WaitGroup
		mu               sync.Mutex
		ok, insufficient int
	)
	for _, in := range ins {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := f.hold(in)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ledger.ErrInsufficientFunds):
				insufficient++
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok != 10 || insufficient != workers-10 {
		t.Fatalf("holds ok = %d, insufficient = %d", ok, insufficient)
	}
	f.expect(0, 1000, 0)
}

// rawTx inserts an adjust transaction with arbitrary entries, bypassing the
// Go API, and commits.
func rawTx(f *fixture, entries ...rawEntry) error {
	return f.tx(func(tx pgx.Tx) error { return rawInsert(tx, "adjust", uuid.Nil, entries...) })
}

// rawInsert writes a ledger transaction of any kind with arbitrary entries.
func rawInsert(tx pgx.Tx, kind string, intentID uuid.UUID, entries ...rawEntry) error {
	ctx := context.Background()
	var intent *uuid.UUID
	if intentID != uuid.Nil {
		intent = &intentID
	}
	var txID uuid.UUID
	if err := tx.QueryRow(ctx, `
		INSERT INTO ledger_transactions (intent_id, kind, external_ref) VALUES ($1, $2, $3) RETURNING id`,
		intent, kind, "raw:"+uuid.NewString()).Scan(&txID); err != nil {
		return err
	}
	for _, e := range entries {
		var accountID int64
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_accounts (code, network, asset, normal_side) VALUES ($1, $2, $3, 'debit')
			ON CONFLICT DO NOTHING`, e.code, e.asset.Network, e.asset.Token.Bytes()); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			SELECT id FROM ledger_accounts WHERE code = $1 AND network = $2 AND asset = $3`,
			e.code, e.asset.Network, e.asset.Token.Bytes()).Scan(&accountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (tx_id, account_id, direction, amount) VALUES ($1, $2, $3, $4)`,
			txID, accountID, e.side, e.amount); err != nil {
			return err
		}
	}
	return nil
}

type rawEntry struct {
	code   string
	asset  ledger.Asset
	side   ledger.Side
	amount int64
}

func TestUnbalancedRejected(t *testing.T) {
	f := newFixture(t)
	other := ledger.Asset{Network: f.asset.Network, Token: pgtest.RandomAddress()}
	otherNet := ledger.Asset{Network: "eip155:137", Token: f.asset.Token}
	a, b := "adjust:a:"+uuid.NewString(), "adjust:b:"+uuid.NewString()

	for name, entries := range map[string][]rawEntry{
		"no entries":      nil,
		"single debit":    {{a, f.asset, ledger.Debit, 10}},
		"amounts differ":  {{a, f.asset, ledger.Debit, 10}, {b, f.asset, ledger.Credit, 9}},
		"assets differ":   {{a, f.asset, ledger.Debit, 10}, {b, other, ledger.Credit, 10}},
		"networks differ": {{a, f.asset, ledger.Debit, 10}, {b, otherNet, ledger.Credit, 10}},
		// Debits equal credits in total, but not per asset.
		"cross-asset": {
			{a, f.asset, ledger.Debit, 10}, {b, other, ledger.Credit, 10},
			{a, other, ledger.Debit, 10}, {b, f.asset, ledger.Credit, 7},
		},
	} {
		if err := rawTx(f, entries...); !ledger.IsUnbalanced(err) {
			t.Errorf("%s: err = %v, want unbalanced", name, err)
		}
	}

	if err := rawTx(f, rawEntry{a, f.asset, ledger.Debit, 10}, rawEntry{b, f.asset, ledger.Credit, 10}); err != nil {
		t.Fatalf("balanced raw transaction: %v", err)
	}
	if err := rawTx(f, rawEntry{a, f.asset, ledger.Debit, 0}, rawEntry{b, f.asset, ledger.Credit, 0}); !store.IsConstraint(err, store.CodeCheckViolation, "ledger_entries_amount_check") {
		t.Errorf("zero amounts: err = %v, want amount check", err)
	}
}

// TestLateEntryRejected: a committed ledger transaction is closed. Neither
// one entry (which would unbalance it) nor a balanced pair (which would
// rewrite history) can be appended by a later database transaction (I1).
func TestLateEntryRejected(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	ctx := context.Background()
	appendEntries := func(tx pgx.Tx, both bool) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (tx_id, account_id, direction, amount)
			SELECT e.tx_id, e.account_id, e.direction, 7
			FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
			WHERE e.tx_id = (SELECT e2.tx_id FROM ledger_entries e2 JOIN ledger_accounts a2 ON a2.id = e2.account_id
			                 WHERE a2.code = $1 AND a2.asset = $2 LIMIT 1)
			  AND (e.direction = 'debit' OR $3)`,
			ledger.WalletAccount(f.agent.Wallet), f.asset.Token.Bytes(), both)
		return err
	}
	for _, both := range []bool{false, true} {
		err := f.tx(func(tx pgx.Tx) error { return appendEntries(tx, both) })
		if !store.IsConstraint(err, store.CodeCheckViolation, "ledger_entries_same_transaction") {
			t.Fatalf("late entries (balanced pair: %v): err = %v, want ledger_entries_same_transaction", both, err)
		}
	}
	f.expect(100, 0, 0)

	// Entries written inside a savepoint of the creating transaction are
	// still its own.
	err := f.tx(func(tx pgx.Tx) error {
		var txID uuid.UUID
		if err := tx.QueryRow(ctx, `
			INSERT INTO ledger_transactions (kind, external_ref) VALUES ('adjust', $1) RETURNING id`,
			"raw:"+uuid.NewString()).Scan(&txID); err != nil {
			return err
		}
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		wallet, equity := ledger.WalletAccount(f.agent.Wallet), ledger.EquityFunding
		if _, err := sp.Exec(ctx, `
			INSERT INTO ledger_entries (tx_id, account_id, direction, amount)
			SELECT $1, a.id, CASE a.code WHEN $2 THEN 'debit' ELSE 'credit' END, 5
			FROM ledger_accounts a WHERE a.code IN ($2, $3) AND a.network = $4 AND a.asset = $5`,
			txID, wallet, equity, f.asset.Network, f.asset.Token.Bytes()); err != nil {
			return err
		}
		return sp.Commit(ctx)
	})
	if err != nil {
		t.Fatalf("entries in a savepoint: %v", err)
	}
	f.expect(105, 0, 0)
}

// TestAmountsAreUint256: numeric(78,0) holds up to 10^78-1, above 2^256-1;
// the schema caps amounts at uint256 as the chain does.
func TestAmountsAreUint256(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	maxU256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	over := new(big.Int).Add(maxU256, big.NewInt(1))

	newIntent := func(amount *big.Int) error {
		_, err := intents.Create(ctx, f.pool, intents.New{
			AgentID: f.agent.ID, ResourceURL: origin + "/paid", Origin: origin, Scheme: "exact",
			Network: f.asset.Network, Asset: f.asset.Token, PayTo: pgtest.RandomAddress(), Amount: amount,
		})
		return err
	}
	if err := newIntent(maxU256); err != nil {
		t.Fatalf("intent of 2^256-1: %v", err)
	}
	if err := newIntent(over); !store.IsConstraint(err, store.CodeCheckViolation, "payment_intents_amount_check") {
		t.Fatalf("intent of 2^256: %v", err)
	}
	fund := func(amount *big.Int) error {
		return f.tx(func(tx pgx.Tx) error {
			_, err := ledger.Fund(ctx, tx, ledger.FundRequest{
				Wallet: f.agent.Wallet, Asset: f.asset, Amount: amount, ExternalRef: "fund:" + uuid.NewString(),
			})
			return err
		})
	}
	if err := fund(over); !store.IsConstraint(err, store.CodeCheckViolation, "ledger_entries_amount_check") {
		t.Fatalf("fund of 2^256: %v", err)
	}
	if err := fund(maxU256); err != nil {
		t.Fatalf("fund of 2^256-1: %v", err)
	}
}

// TestDatabaseBindsHoldsToIntents: the database ties every hold, post and
// void to its intent, without the Go API (I3, I6, I12). A post or void must
// mirror the hold and commit with the intent becoming settled or voided, and
// an intent with a hold cannot become settled or voided without one.
func TestDatabaseBindsHoldsToIntents(t *testing.T) {
	f := newFixture(t)
	f.fund(1000)
	ctx := context.Background()
	wallet, held, expense := ledger.WalletAccount(f.agent.Wallet), ledger.HeldAccount(f.agent.ID), ledger.ExpenseAccount(origin)
	entries := func(dr, cr string, amount int64) []rawEntry {
		return []rawEntry{{dr, f.asset, ledger.Debit, amount}, {cr, f.asset, ledger.Credit, amount}}
	}
	transition := func(tx pgx.Tx, id uuid.UUID, to intents.State) error {
		return intents.Transition(ctx, tx, id, intents.StateAuthorized, to)
	}
	inconsistent := func(err error) bool {
		return store.IsConstraint(err, store.CodeCheckViolation, "ledger_intent_consistency")
	}

	// No hold: a post (here for an arbitrary amount) is refused, even with
	// the intent settled.
	noHold := f.intent(100)
	err := f.tx(func(tx pgx.Tx) error {
		if err := rawInsert(tx, "post", noHold.ID, entries(expense, held, 999_999)...); err != nil {
			return err
		}
		return transition(tx, noHold.ID, intents.StateSettled)
	})
	if !inconsistent(err) {
		t.Fatalf("post without a hold: %v", err)
	}

	// A hold must match the intent: amount, held:{agent}, wallet:{agent wallet}.
	for name, e := range map[string][]rawEntry{
		"amount":        entries(held, wallet, 99),
		"held account":  entries(ledger.HeldAccount(uuid.New()), wallet, 100),
		"wallet":        entries(held, ledger.WalletAccount(pgtest.RandomAddress()), 100),
		"reversed":      entries(wallet, held, 100),
		"other account": entries(held, ledger.EquityFunding, 100),
	} {
		in := f.intent(100)
		if err := f.tx(func(tx pgx.Tx) error { return rawInsert(tx, "hold", in.ID, e...) }); !inconsistent(err) {
			t.Errorf("hold with wrong %s: %v", name, err)
		}
	}

	in := f.intent(100)
	if err := f.hold(in); err != nil {
		t.Fatal(err)
	}
	f.expect(900, 100, 0)
	for name, tc := range map[string]struct {
		kind    string
		entries []rawEntry
		to      intents.State
	}{
		"post above the hold":       {"post", entries(expense, held, 999_999), intents.StateSettled},
		"post to another origin":    {"post", entries(ledger.ExpenseAccount("https://other.example"), held, 100), intents.StateSettled},
		"post from another account": {"post", entries(expense, ledger.HeldAccount(uuid.New()), 100), intents.StateSettled},
		"post, intent voided":       {"post", entries(expense, held, 100), intents.StateVoided},
		"post, intent unchanged":    {"post", entries(expense, held, 100), ""},
		"void to another wallet":    {"void", entries(ledger.WalletAccount(pgtest.RandomAddress()), held, 100), intents.StateVoided},
		"void below the hold":       {"void", entries(wallet, held, 1), intents.StateVoided},
		"void, intent settled":      {"void", entries(wallet, held, 100), intents.StateSettled},
	} {
		err := f.tx(func(tx pgx.Tx) error {
			if err := rawInsert(tx, tc.kind, in.ID, tc.entries...); err != nil {
				return err
			}
			if tc.to == "" {
				return nil
			}
			return transition(tx, in.ID, tc.to)
		})
		if !inconsistent(err) && !store.IsConstraint(err, store.CodeCheckViolation, "payment_intents_resolution") {
			t.Errorf("%s: err = %v, want a consistency violation", name, err)
		}
	}
	// The Go API, without the intent transition, is refused too.
	err = f.tx(func(tx pgx.Tx) error {
		_, err := ledger.Post(ctx, tx, ledger.PostRequest{IntentID: in.ID, Origin: origin, ExternalRef: "eip3009:" + uuid.NewString()})
		return err
	})
	if !inconsistent(err) {
		t.Fatalf("post without settling the intent: %v", err)
	}
	// And an intent with a hold cannot be settled or voided without the
	// ledger resolution.
	for _, to := range []intents.State{intents.StateSettled, intents.StateVoided} {
		err := f.tx(func(tx pgx.Tx) error { return transition(tx, in.ID, to) })
		if !store.IsConstraint(err, store.CodeCheckViolation, "payment_intents_resolution") {
			t.Errorf("%s without the ledger: %v", to, err)
		}
	}
	f.expect(900, 100, 0)

	// The matching raw void with the intent voided is accepted.
	err = f.tx(func(tx pgx.Tx) error {
		if err := rawInsert(tx, "void", in.ID, entries(wallet, held, 100)...); err != nil {
			return err
		}
		return transition(tx, in.ID, intents.StateVoided)
	})
	if err != nil {
		t.Fatalf("matching void: %v", err)
	}
	f.expect(1000, 0, 0)

	// A hold for an intent that ended without one is refused.
	failed, err := intents.Create(ctx, f.pool, intents.New{
		AgentID: f.agent.ID, ResourceURL: origin + "/paid", Origin: origin, Scheme: "exact",
		Network: f.asset.Network, Asset: f.asset.Token, PayTo: pgtest.RandomAddress(), Amount: big.NewInt(100),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := intents.Transition(ctx, f.pool, failed.ID, intents.StateCreated, intents.StateFailed); err != nil {
		t.Fatal(err)
	}
	if err := f.hold(failed); !inconsistent(err) {
		t.Fatalf("hold for a failed intent: %v", err)
	}
	f.expect(1000, 0, 0)
}

func TestAppendOnly(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	ctx := context.Background()
	for _, sql := range []string{
		`UPDATE ledger_entries SET amount = amount + 1`,
		`UPDATE ledger_transactions SET kind = 'adjust' WHERE kind = 'fund'`,
		`UPDATE ledger_accounts SET normal_side = 'credit'`,
		`DELETE FROM ledger_entries`,
		`DELETE FROM ledger_transactions`,
		`DELETE FROM ledger_accounts`,
		`TRUNCATE ledger_entries`,
		`TRUNCATE ledger_transactions, ledger_entries`,
		`TRUNCATE ledger_accounts CASCADE`,
	} {
		if _, err := f.pool.Exec(ctx, sql); !ledger.IsAppendOnlyViolation(err) {
			t.Errorf("%s: err = %v, want append-only violation", sql, err)
		}
	}
	f.expect(100, 0, 0)
}

// TestHoldAtomicWithCaller: a hold rolled back with the caller's transaction
// leaves no trace, and the intent can be held again.
func TestHoldAtomicWithCaller(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	in := f.intent(100)
	boom := errors.New("crash after hold")
	err := f.tx(func(tx pgx.Tx) error {
		if _, err := ledger.Hold(context.Background(), tx, ledger.HoldRequest{
			IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: in.Amount,
		}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	f.expect(100, 0, 0)
	if err := f.hold(in); err != nil {
		t.Fatal(err)
	}
	f.expect(0, 100, 0)
}

// TestHoldRefusesRepeatableRead: under one snapshot per transaction the
// balance check could miss a concurrent hold.
func TestHoldRefusesRepeatableRead(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	in := f.intent(10)
	ctx := context.Background()
	err := pgx.BeginTxFunc(ctx, f.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		_, err := ledger.Hold(ctx, tx, ledger.HoldRequest{
			IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: in.Amount,
		})
		return err
	})
	if err == nil {
		t.Fatal("Hold under REPEATABLE READ succeeded")
	}
	err = pgx.BeginTxFunc(ctx, f.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		_, err := ledger.Hold(ctx, tx, ledger.HoldRequest{
			IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: in.Amount,
		})
		return err
	})
	if err != nil {
		t.Fatalf("Hold under SERIALIZABLE: %v", err)
	}
	f.expect(90, 10, 0)
}
