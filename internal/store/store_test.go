package store_test

import (
	"context"
	"io/fs"
	"math/big"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

func TestMigrationsEmbedded(t *testing.T) {
	names, err := fs.Glob(store.Migrations(), "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) < 3 {
		t.Fatalf("embedded migrations = %v, want at least 3", names)
	}
}

// TestMigrateDownUp checks that every Down migration reverses its Up, and that
// Migrate is idempotent.
func TestMigrateDownUp(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()

	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, db, store.Migrations())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.DownTo(ctx, 0); err != nil {
		t.Fatalf("down: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name <> 'goose_db_version'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d tables left after migrating down", n)
	}
	for range 2 {
		if err := store.Migrate(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	v, err := p.GetDBVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(p.ListSources())); v != want {
		t.Fatalf("db version = %d, want %d", v, want)
	}
}

func TestBigInt(t *testing.T) {
	huge, _ := new(big.Int).SetString("115792089237316195423570985008687907853269984665640564039457584007913129639935", 10)
	for _, tc := range []struct {
		in   pgtype.Numeric
		want *big.Int
		ok   bool
	}{
		{store.Numeric(big.NewInt(42)), big.NewInt(42), true},
		{store.Numeric(huge), huge, true},
		{pgtype.Numeric{Int: big.NewInt(15), Exp: 3, Valid: true}, big.NewInt(15000), true},
		{pgtype.Numeric{Int: big.NewInt(15000), Exp: -3, Valid: true}, big.NewInt(15), true},
		{pgtype.Numeric{Int: big.NewInt(15001), Exp: -3, Valid: true}, nil, false},
		{pgtype.Numeric{}, nil, false},
		{pgtype.Numeric{NaN: true, Valid: true}, nil, false},
	} {
		got, err := store.BigInt(tc.in)
		if (err == nil) != tc.ok {
			t.Errorf("BigInt(%+v) err = %v, want ok=%v", tc.in, err, tc.ok)
			continue
		}
		if tc.ok && got.Cmp(tc.want) != 0 {
			t.Errorf("BigInt(%+v) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// TestNumericRoundTrip sends the largest uint256 through numeric(78,0).
func TestNumericRoundTrip(t *testing.T) {
	pool := pgtest.Pool(t)
	maxU256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	var n pgtype.Numeric
	if err := pool.QueryRow(context.Background(), `SELECT $1::numeric(78,0)`, store.Numeric(maxU256)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	got, err := store.BigInt(n)
	if err != nil {
		t.Fatal(err)
	}
	if got.Cmp(maxU256) != 0 {
		t.Fatalf("round trip = %s, want %s", got, maxU256)
	}
}

// TestBalanceProjectionBackfill: migration 00008 backfills the account
// balance projection from a ledger that already has history, and the
// trigger maintains it from there.
func TestBalanceProjectionBackfill(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, db, store.Migrations())
	if err != nil {
		t.Fatal(err)
	}
	agent := pgtest.NewAgent(t, pool)
	asset := ledger.Asset{Network: "eip155:80002", Token: pgtest.RandomAddress()}
	fund := func(amount int64) {
		t.Helper()
		if err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
			_, err := ledger.Fund(ctx, tx, ledger.FundRequest{Wallet: agent.Wallet, Asset: asset,
				Amount: big.NewInt(amount), ExternalRef: "backfill:" + uuid.NewString()})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	projected := func() (balance string, entries int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT b.balance::text, b.entries FROM ledger_account_balances b JOIN ledger_accounts a ON a.id = b.account_id
			WHERE a.code = $1 AND a.network = $2 AND a.asset = $3`,
			ledger.WalletAccount(agent.Wallet), asset.Network, asset.Token.Bytes()).Scan(&balance, &entries); err != nil {
			t.Fatal(err)
		}
		return balance, entries
	}

	if _, err := p.DownTo(ctx, 7); err != nil {
		t.Fatalf("down to 7: %v", err)
	}
	for _, v := range []int64{100, 20, 3} {
		fund(v) // history written before the projection exists
	}
	// A legacy overdrawn wallet (possible before 00008: only Hold checked
	// the balance) makes the migration fail and name it, instead of failing
	// some later transaction; a balanced correction lets it through.
	overdrawn := ledger.WalletAccount(pgtest.RandomAddress())
	adjust := func(walletSide string, amount int64) {
		t.Helper()
		if err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO ledger_accounts (code, network, asset, normal_side)
				VALUES ($1, $2, $3, 'debit'), ('adjust:legacy', $2, $3, 'debit') ON CONFLICT DO NOTHING`,
				overdrawn, asset.Network, asset.Token.Bytes()); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				WITH t AS (INSERT INTO ledger_transactions (kind, external_ref) VALUES ('adjust', $1) RETURNING id)
				INSERT INTO ledger_entries (tx_id, account_id, direction, amount)
				SELECT t.id, a.id, CASE WHEN a.code = $2 THEN $5 WHEN $5 = 'debit' THEN 'credit' ELSE 'debit' END, $6
				FROM t, ledger_accounts a
				WHERE a.code IN ($2, 'adjust:legacy') AND a.network = $3 AND a.asset = $4`,
				"legacy:"+uuid.NewString(), overdrawn, asset.Network, asset.Token.Bytes(), walletSide, amount)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	adjust("credit", 5)
	if _, err := p.UpTo(ctx, 8); err == nil || !strings.Contains(err.Error(), "negative balances: "+overdrawn) {
		t.Fatalf("up to 8 with an overdrawn wallet: err = %v, want the backfill check naming %s", err, overdrawn)
	}
	adjust("debit", 5)
	if _, err := p.UpTo(ctx, 8); err != nil {
		t.Fatalf("up to 8: %v", err)
	}
	if b, n := projected(); b != "123" || n != 3 {
		t.Fatalf("backfilled wallet = %s over %d entries, want 123 over 3", b, n)
	}
	fund(1000)
	if b, n := projected(); b != "1123" || n != 4 {
		t.Fatalf("wallet after a new fund = %s over %d entries, want 1123 over 4", b, n)
	}
	if drift, err := ledger.CheckProjection(ctx, pool, ""); err != nil || len(drift) != 0 {
		t.Fatalf("projection drift after backfill: %v, %v", drift, err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
}

// TestTriggerFunctionsPinSearchPath: every trigger function runs with
// search_path pinned to its schema and pg_temp last, so a temporary table
// cannot shadow a ledger or budget table inside a trigger (migration 00008;
// CREATE OR REPLACE FUNCTION in a later migration drops the setting).
// SECURITY DEFINER functions are not executable by PUBLIC.
func TestTriggerFunctionsPinSearchPath(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	rows, err := pool.Query(ctx, `
		SELECT p.proname FROM pg_proc p
		WHERE p.pronamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())
		  AND p.prorettype = 'trigger'::regtype
		  AND NOT coalesce(p.proconfig @> ARRAY['search_path=' || quote_ident(current_schema()) || ', pg_temp'], false)
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) != 0 {
		t.Errorf("trigger functions without a pinned search_path: %v", bad)
	}
	rows, err = pool.Query(ctx, `
		SELECT p.proname FROM pg_proc p
		WHERE p.pronamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())
		  AND p.prosecdef
		  AND (p.proacl IS NULL OR EXISTS (SELECT 1 FROM aclexplode(p.proacl) x WHERE x.grantee = 0 AND x.privilege_type = 'EXECUTE'))
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	if bad, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	if len(bad) != 0 {
		t.Errorf("SECURITY DEFINER functions executable by PUBLIC: %v", bad)
	}
	var definers int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_proc WHERE prosecdef AND proname IN
		  ('budgets_project', 'budgets_project_channel', 'ledger_entries_project', 'ledger_accounts_balance_row')`).Scan(&definers); err != nil || definers != 4 {
		t.Errorf("SECURITY DEFINER projection functions = %d, %v; want 4", definers, err)
	}
}

// TestInTxRetryRunsDeadlockVictimAgain: two transactions lock two rows in
// opposite orders; the server aborts one as a deadlock victim, InTxRetry
// runs it again and both commit. Plain InTx returns the deadlock.
func TestInTxRetryRunsDeadlockVictimAgain(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	table := "deadlock_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := pool.Exec(ctx, `CREATE TABLE `+table+` (id int PRIMARY KEY, n int NOT NULL);
		INSERT INTO `+table+` VALUES (1, 0), (2, 0)`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP TABLE `+table) })

	for _, retry := range []bool{false, true} {
		var (
			wg       sync.WaitGroup
			barrier  sync.WaitGroup
			attempts [2]atomic.Int32
			errs     [2]error
		)
		barrier.Add(2)
		for i, order := range [][2]int{{1, 2}, {2, 1}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fn := func(tx pgx.Tx) error {
					first := attempts[i].Add(1) == 1
					if _, err := tx.Exec(ctx, `UPDATE `+table+` SET n = n + 1 WHERE id = $1`, order[0]); err != nil {
						return err
					}
					if first {
						barrier.Done()
						barrier.Wait() // both hold their first row
					}
					_, err := tx.Exec(ctx, `UPDATE `+table+` SET n = n + 1 WHERE id = $1`, order[1])
					return err
				}
				if retry {
					errs[i] = store.InTxRetry(ctx, pool, fn)
				} else {
					errs[i] = store.InTx(ctx, pool, fn)
				}
			}()
		}
		wg.Wait()
		deadlocks := 0
		for _, err := range errs {
			if store.IsRetryable(err) {
				deadlocks++
			} else if err != nil {
				t.Fatalf("retry %v: %v", retry, err)
			}
		}
		total := attempts[0].Load() + attempts[1].Load()
		switch {
		case !retry && (deadlocks != 1 || total != 2):
			t.Fatalf("InTx: %d deadlocks over %d attempts, want 1 over 2", deadlocks, total)
		case retry && (deadlocks != 0 || total != 3):
			t.Fatalf("InTxRetry: errors %v over %d attempts, want none over 3", errs, total)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT sum(n) FROM `+table).Scan(&n); err != nil || n != 6 {
		t.Fatalf("committed updates = %d, %v; want 6 (one transaction without retry, two with)", n, err)
	}
}
