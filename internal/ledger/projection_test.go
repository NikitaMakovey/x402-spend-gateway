package ledger_test

import (
	"context"
	"errors"
	"math/big"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

// projected reads an account's row in ledger_account_balances: its balance
// and entry count; ok is false when there is no row.
func (f *fixture) projected(code string) (balance, entries int64, ok bool) {
	f.t.Helper()
	var n pgtype.Numeric
	err := f.pool.QueryRow(context.Background(), `
		SELECT b.balance, b.entries FROM ledger_account_balances b JOIN ledger_accounts a ON a.id = b.account_id
		WHERE a.code = $1 AND a.network = $2 AND a.asset = $3`, code, f.asset.Network, f.asset.Token.Bytes()).Scan(&n, &entries)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, false
	}
	if err != nil {
		f.t.Fatal(err)
	}
	v, err := store.BigInt(n)
	if err != nil {
		f.t.Fatal(err)
	}
	return v.Int64(), entries, true
}

// expectProjection checks that the wallet and held rows equal the sums of
// their entries and that CheckProjection finds nothing on the network.
func (f *fixture) expectProjection() {
	f.t.Helper()
	for _, code := range []string{ledger.WalletAccount(f.agent.Wallet), ledger.HeldAccount(f.agent.ID)} {
		got, _, ok := f.projected(code)
		if want := f.balance(code); (ok || want != 0) && got != want {
			f.t.Fatalf("%s: projection %d (row %v), entries sum %d", code, got, ok, want)
		}
	}
	drift, err := ledger.CheckProjection(context.Background(), f.pool, f.asset.Network)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(drift) != 0 {
		f.t.Fatalf("projection drift: %v", drift)
	}
}

// TestProjectionFollowsLedger: each projected account has a row from its
// creation, updated with every entry (balance and count); sinks are not
// projected.
func TestProjectionFollowsLedger(t *testing.T) {
	f := newFixture(t)
	wallet, held := ledger.WalletAccount(f.agent.Wallet), ledger.HeldAccount(f.agent.ID)
	f.fund(1000)
	if b, n, ok := f.projected(wallet); !ok || b != 1000 || n != 1 {
		t.Fatalf("wallet after fund: %d over %d entries (row %v)", b, n, ok)
	}
	a, b := f.intent(300), f.intent(200)
	if err := f.hold(a); err != nil {
		t.Fatal(err)
	}
	if err := f.hold(b); err != nil {
		t.Fatal(err)
	}
	if err := f.post(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.void(b.ID); err != nil {
		t.Fatal(err)
	}
	f.expect(700, 0, 300)
	for code, want := range map[string][2]int64{wallet: {700, 4}, held: {0, 4}} {
		if b, n, ok := f.projected(code); !ok || [2]int64{b, n} != want {
			t.Fatalf("%s: %d over %d entries (row %v), want %v", code, b, n, ok, want)
		}
	}
	for _, sink := range []string{ledger.ExpenseAccount(origin), ledger.EquityFunding} {
		if _, _, ok := f.projected(sink); ok {
			t.Fatalf("%s is projected", sink)
		}
	}
	f.expectProjection()
}

// TestProjectionGuarded: the projection is written only by the ledger
// triggers; direct writes are refused, the owner's included.
func TestProjectionGuarded(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	ctx := context.Background()
	for _, sql := range []string{
		`UPDATE ledger_account_balances SET balance = balance + 1`,
		`UPDATE ledger_account_balances SET entries = entries`,
		`DELETE FROM ledger_account_balances`,
		`TRUNCATE ledger_account_balances`,
		`INSERT INTO ledger_account_balances (account_id, class)
		 SELECT id, 'wallet' FROM ledger_accounts WHERE code = 'equity:funding' LIMIT 1`,
	} {
		_, err := f.pool.Exec(ctx, sql)
		if pgErr, ok := store.PgError(err); !ok || pgErr.Code != store.CodeInsufficientPrivilege {
			t.Errorf("%s: err = %v, want insufficient_privilege", sql, err)
		}
	}
	f.expect(100, 0, 0)
	f.expectProjection()
}

// TestNoOverdraftBackstop: a transaction that leaves a wallet below zero is
// refused at COMMIT even when it bypasses Hold's balance check.
func TestNoOverdraftBackstop(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	wallet := ledger.WalletAccount(f.agent.Wallet)
	sink := "adjust:overdraft:" + uuid.NewString()
	err := rawTx(f, rawEntry{sink, f.asset, ledger.Debit, 101}, rawEntry{wallet, f.asset, ledger.Credit, 101})
	if !ledger.IsOverdraft(err) {
		t.Fatalf("overdraft: err = %v, want ledger_no_overdraft", err)
	}
	// A negative intermediate state is fine when the transaction ends >= 0.
	err = rawTx(f,
		rawEntry{sink, f.asset, ledger.Debit, 150}, rawEntry{wallet, f.asset, ledger.Credit, 150},
		rawEntry{wallet, f.asset, ledger.Debit, 60}, rawEntry{sink, f.asset, ledger.Credit, 60})
	if err != nil {
		t.Fatalf("transaction ending at 10: %v", err)
	}
	f.expect(10, 0, 0)
	f.expectProjection()
}

// TestCheckProjectionDetectsDrift: a projection row that no longer equals
// its entries (written with the triggers disabled, as only a superuser can)
// is reported.
func TestCheckProjectionDetectsDrift(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	ctx := context.Background()
	wallet := ledger.WalletAccount(f.agent.Wallet)
	err := f.tx(func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ledger_account_balances b SET balance = balance + 7
			FROM ledger_accounts a WHERE a.id = b.account_id AND a.code = $1 AND a.network = $2 AND a.asset = $3`,
			wallet, f.asset.Network, f.asset.Token.Bytes()); err != nil {
			return err
		}
		drift, err := ledger.CheckProjection(ctx, tx, f.asset.Network)
		if err != nil {
			return err
		}
		if len(drift) != 1 || drift[0].Account != wallet || drift[0].Projected.Int64() != 107 || drift[0].Ledger.Int64() != 100 {
			t.Errorf("drift = %v", drift)
		}
		return errors.New("rollback")
	})
	if err == nil || err.Error() != "rollback" {
		t.Fatal(err)
	}
	f.expectProjection()
}

// TestProjectionUnderConcurrency: funds, holds, posts and voids on one
// wallet from many goroutines; afterwards every projected row equals its
// entries, nothing was overdrawn and the books balance.
func TestProjectionUnderConcurrency(t *testing.T) {
	f := newFixture(t)
	f.fund(5000)
	const workers, rounds = 16, 8
	var (
		wg               sync.WaitGroup
		mu               sync.Mutex
		funded, posted   int64 = 5000, 0
		insufficientSeen int
	)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(w), 7)) // #nosec G404 G115 -- test data; w is a small worker index
			for range rounds {
				amount := r.Int64N(700) + 1
				if r.IntN(4) == 0 {
					f.fundT(t, amount)
					mu.Lock()
					funded += amount
					mu.Unlock()
					continue
				}
				in := f.intentT(t, amount)
				err := f.hold(in)
				if errors.Is(err, ledger.ErrInsufficientFunds) {
					mu.Lock()
					insufficientSeen++
					mu.Unlock()
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				if r.IntN(2) == 0 {
					err = f.post(in.ID)
					if err == nil {
						mu.Lock()
						posted += amount
						mu.Unlock()
					}
				} else {
					err = f.void(in.ID)
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	f.expect(funded-posted, 0, posted)
	f.expectProjection()
	t.Logf("funded %d, posted %d, holds refused for funds %d", funded, posted, insufficientSeen)
}

// fundT and intentT are fund and intent for goroutines (t.Error, no Fatal).
func (f *fixture) fundT(t *testing.T, amount int64) {
	err := f.tx(func(tx pgx.Tx) error {
		_, err := ledger.Fund(context.Background(), tx, ledger.FundRequest{
			Wallet: f.agent.Wallet, Asset: f.asset, Amount: big.NewInt(amount), ExternalRef: "fund:" + uuid.NewString(),
		})
		return err
	})
	if err != nil {
		t.Error(err)
	}
}

func (f *fixture) intentT(t *testing.T, amount int64) intents.Intent {
	ctx := context.Background()
	in, err := intents.Create(ctx, f.pool, intents.New{
		AgentID: f.agent.ID, ResourceURL: origin + "/paid", Origin: origin, Scheme: "exact",
		Network: f.asset.Network, Asset: f.asset.Token, PayTo: pgtest.RandomAddress(), Amount: big.NewInt(amount),
	})
	if err == nil {
		err = intents.Transition(ctx, f.pool, in.ID, intents.StateCreated, intents.StateAuthorized)
	}
	if err != nil {
		t.Error(err)
	}
	in.State = intents.StateAuthorized
	return in
}

// TestProjectionGuardedAgainstServingRole: a role that owns nothing, with
// the serving role's grants (ADR-0004: SELECT only on the projection),
// cannot write the projection through the trigger functions (attached to a
// temporary table of its own), cannot shadow it with a temporary table of
// the same name inside the overdraft check, and its normal ledger writes
// still project.
func TestProjectionGuardedAgainstServingRole(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	conn := pgtest.RoleConn(t, pgtest.ServingRoleGrants...)
	ctx := context.Background()
	wallet := ledger.WalletAccount(f.agent.Wallet)
	var walletID int64
	if err := f.pool.QueryRow(ctx, `SELECT id FROM ledger_accounts WHERE code = $1 AND network = $2 AND asset = $3`,
		wallet, f.asset.Network, f.asset.Token.Bytes()).Scan(&walletID); err != nil {
		t.Fatal(err)
	}
	denied := func(what string, err error) {
		t.Helper()
		if pgErr, ok := store.PgError(err); !ok || pgErr.Code != store.CodeInsufficientPrivilege {
			t.Errorf("%s: err = %v, want insufficient_privilege", what, err)
		}
	}

	_, err := conn.Exec(ctx, `UPDATE ledger_account_balances SET balance = balance + 1`)
	denied("direct update", err)
	if _, err := conn.Exec(ctx, `CREATE TEMP TABLE fake (account_id bigint, direction text, amount numeric, code text)`); err != nil {
		t.Fatal(err)
	}
	for fn, ddl := range map[string]string{
		"ledger_entries_project": `CREATE TRIGGER fake_project AFTER INSERT ON fake REFERENCING NEW TABLE AS new_entries
			FOR EACH STATEMENT EXECUTE FUNCTION public.ledger_entries_project()`,
		"ledger_accounts_balance_row": `CREATE TRIGGER fake_row AFTER INSERT ON fake
			FOR EACH ROW EXECUTE FUNCTION public.ledger_accounts_balance_row()`,
	} {
		_, err := conn.Exec(ctx, ddl)
		denied("attach "+fn+" to a temporary table", err)
	}

	// Shadow: a temporary ledger_account_balances that says the wallet holds
	// a fortune. The overdraft check (and the projection trigger) must read
	// the real table.
	if _, err := conn.Exec(ctx, `
		CREATE TEMP TABLE ledger_account_balances (account_id bigint, class text, balance numeric, entries bigint);
		INSERT INTO ledger_account_balances VALUES (`+strconv.FormatInt(walletID, 10)+`, 'wallet', 1000000000000, 1)`); err != nil {
		t.Fatal(err)
	}
	sink := "adjust:overdraft:" + uuid.NewString()
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		return rawInsert(tx, "adjust", uuid.Nil, rawEntry{sink, f.asset, ledger.Debit, 500}, rawEntry{wallet, f.asset, ledger.Credit, 500})
	})
	if !ledger.IsOverdraft(err) {
		t.Fatalf("overdraft as the serving role with a shadow table: err = %v, want ledger_no_overdraft", err)
	}
	if _, err := conn.Exec(ctx, `DROP TABLE pg_temp.ledger_account_balances`); err != nil {
		t.Fatal(err)
	}

	// The normal path, as the serving role: a hold projects.
	in := f.intent(30)
	if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		_, err := ledger.Hold(ctx, tx, ledger.HoldRequest{IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: in.Amount})
		return err
	}); err != nil {
		t.Fatalf("hold as the serving role: %v", err)
	}
	f.expect(70, 30, 0)
	f.expectProjection()
}

// TestProjectedBalance: ProjectedBalance equals Balance for projected
// accounts (read from the row) and for the others (summed), and is zero for
// an account that does not exist.
func TestProjectedBalance(t *testing.T) {
	f := newFixture(t)
	f.fund(100)
	in := f.intent(40)
	if err := f.hold(in); err != nil {
		t.Fatal(err)
	}
	if err := f.post(in.ID); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for code, want := range map[string]int64{
		ledger.WalletAccount(f.agent.Wallet):         60,
		ledger.HeldAccount(f.agent.ID):               0,
		ledger.ExpenseAccount(origin):                -1, // shared sink: compared with Balance below
		ledger.WalletAccount(pgtest.RandomAddress()): 0,
	} {
		got, err := ledger.ProjectedBalance(ctx, f.pool, code, f.asset)
		if err != nil {
			t.Fatal(err)
		}
		sum, err := ledger.Balance(ctx, f.pool, code, f.asset)
		if err != nil {
			t.Fatal(err)
		}
		if got.Cmp(sum) != 0 || (want >= 0 && got.Int64() != want) {
			t.Errorf("%s: projected %s, sum %s, want %d", code, got, sum, want)
		}
	}
}
