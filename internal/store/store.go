// Package store owns the Postgres schema (embedded goose migrations), the pgx
// connection pool and small helpers shared by the data packages (ledger,
// intents, idempotency, agents).
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrations returns the embedded SQL migrations.
func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		panic(err) // the embed pattern above guarantees the directory exists
	}
	return sub
}

// DBTX is the query surface shared by *pgxpool.Pool, *pgx.Conn and pgx.Tx.
// Read helpers accept it; operations that must be atomic with other writes
// take a pgx.Tx instead.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// TxBeginner starts transactions with options (*pgxpool.Pool, *pgx.Conn).
type TxBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// InTx runs fn in a READ COMMITTED transaction and commits if fn returns nil.
//
// Every transaction that moves money uses it, whatever the server's or the
// role's default_transaction_isolation: the row-lock-and-re-read protocol of
// the signer, the recovery job and the finality poller (lock the intent row,
// then read the authorization in a new statement) is only correct when each
// statement takes a fresh snapshot. Under REPEATABLE READ a worker blocked on
// the lock would read the authorization from its older snapshot and, for
// example, void an intent that was signed meanwhile.
func InTx(ctx context.Context, db TxBeginner, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

// RetryAttempts is how many times InTxRetry runs a transaction that the
// server aborted as a deadlock or a serialization failure.
const RetryAttempts = 3

// InTxRetry is InTx, run again (up to RetryAttempts in all) when the server
// aborts the transaction as a deadlock victim or a serialization failure
// (IsRetryable): the transaction rolled back, so running it again is safe
// as long as fn only talks to the database and resets whatever it captures
// at its start. The request path's reservations use it: since migration
// 00008 every ledger write holds row locks on the balance projection until
// COMMIT, and the lock order (ADR-0004) leaves rare cycles with the
// indexer's range transaction.
func InTxRetry(ctx context.Context, db TxBeginner, fn func(pgx.Tx) error) error {
	var err error
	for attempt := 1; ; attempt++ {
		err = InTx(ctx, db, fn)
		if err == nil || !IsRetryable(err) || attempt == RetryAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(time.Duration(attempt) * 10 * time.Millisecond):
		}
	}
}

// IsRetryable reports whether err is a deadlock (40P01) or a serialization
// failure (40001): the server rolled the transaction back, and the same
// transaction may succeed when run again.
func IsRetryable(err error) bool {
	pgErr, ok := PgError(err)
	return ok && (pgErr.Code == CodeDeadlockDetected || pgErr.Code == CodeSerializationFailure)
}

// Open connects a pool and pings the server. Queries are traced with
// otelpgx under the caller's span (SQL text only, never the parameters:
// key hashes, signatures and amounts stay out of traces); without a
// recording parent span, or with tracing off, nothing is recorded.
func Open(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: parse database URL: %w", err)
	}
	cfg.ConnConfig.Tracer = otelpgx.NewTracer()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: open pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return pool, nil
}

// Migrate applies all pending migrations. A Postgres advisory lock serializes
// concurrent callers, so every gateway replica may call it at startup.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()

	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("store: migration locker: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, Migrations(), goose.WithSessionLocker(locker))
	if err != nil {
		return fmt.Errorf("store: migration provider: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("store: migrate up: %w", err)
	}
	return nil
}

// Numeric converts a non-nil integer to a numeric(78,0) query argument.
func Numeric(v *big.Int) pgtype.Numeric {
	return pgtype.Numeric{Int: new(big.Int).Set(v), Exp: 0, Valid: true}
}

// BigInt converts a scanned numeric to an integer. It fails on NULL and on
// values with a fractional part.
func BigInt(n pgtype.Numeric) (*big.Int, error) {
	if !n.Valid {
		return nil, errors.New("store: numeric is NULL")
	}
	if n.NaN || n.InfinityModifier != pgtype.Finite {
		return nil, errors.New("store: numeric is not finite")
	}
	v := new(big.Int).Set(n.Int)
	switch {
	case n.Exp > 0:
		v.Mul(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n.Exp)), nil))
	case n.Exp < 0:
		var rem big.Int
		v.QuoRem(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-n.Exp)), nil), &rem)
		if rem.Sign() != 0 {
			return nil, fmt.Errorf("store: numeric %s has a fractional part", n.Int)
		}
	}
	return v, nil
}

// SQLSTATE codes the schema raises.
const (
	CodeUniqueViolation       = "23505"
	CodeCheckViolation        = "23514"
	CodeInsufficientPrivilege = "42501" // append-only and immutability triggers
	CodeDeadlockDetected      = "40P01"
	CodeSerializationFailure  = "40001"
)

// PgError returns the *pgconn.PgError wrapped in err, if any.
func PgError(err error) (*pgconn.PgError, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr, true
	}
	return nil, false
}

// IsConstraint reports whether err is a Postgres error with the given SQLSTATE
// and constraint (or unique index) name. An empty constraint matches any.
func IsConstraint(err error, code, constraint string) bool {
	pgErr, ok := PgError(err)
	return ok && pgErr.Code == code && (constraint == "" || pgErr.ConstraintName == constraint)
}
