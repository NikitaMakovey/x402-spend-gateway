package store_test

import (
	"context"
	"io/fs"
	"math/big"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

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
