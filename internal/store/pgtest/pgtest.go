// Package pgtest gives a test binary one migrated, throwaway Postgres database.
//
// Use it from TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }
//
// and get the pool in a test with pgtest.Pool(t). The database comes from, in
// order of preference:
//
//   - SPENDGATE_TEST_DATABASE_URL: an existing server (e.g. `make up`); a fresh
//     database is created on it for this binary and dropped afterwards. The
//     concurrency tests open up to ~110 connections per test binary, and
//     `go test ./...` runs binaries in parallel: give the server a
//     max_connections well above the default 100;
//   - a postgres:17-alpine container started with testcontainers-go, with
//     max_connections = MaxConnections.
//
// When neither is available (no docker), tests calling Pool are skipped, unless
// SPENDGATE_REQUIRE_DB is set (CI sets it), in which case Main fails.
//
// Ledger tables are append-only, so tests cannot clean up after themselves:
// they must create their own agents, wallets and intents (see RandomAddress)
// and never assume an empty database.
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tclog "github.com/testcontainers/testcontainers-go/log"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Environment variables understood by Main.
const (
	EnvDatabaseURL = "SPENDGATE_TEST_DATABASE_URL"
	EnvRequireDB   = "SPENDGATE_REQUIRE_DB"
)

// Image is the Postgres image used when no external database is configured.
// Same major version as docker-compose.yml.
const Image = "postgres:17-alpine"

// MaxConnections is the container's max_connections: room for a test that
// runs a hundred transactions at once next to the shared pool.
const MaxConnections = 300

var (
	pool       *pgxpool.Pool
	skipReason string
)

// Main provisions the database, runs the tests and tears everything down. It
// returns the exit code for os.Exit.
func Main(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	dsn, teardown, err := provision(ctx)
	if err == nil {
		pool, err = store.Open(ctx, dsn)
	}
	if err == nil {
		err = store.Migrate(ctx, pool)
	}
	cancel()

	if err != nil {
		if pool != nil {
			pool.Close()
			pool = nil
		}
		if teardown != nil {
			teardown()
		}
		if os.Getenv(EnvRequireDB) != "" {
			fmt.Fprintf(os.Stderr, "pgtest: %s is set but the database is unavailable: %v\n", EnvRequireDB, err)
			return 1
		}
		skipReason = fmt.Sprintf("postgres unavailable (set %s or start docker): %v", EnvDatabaseURL, err)
		return m.Run()
	}

	code := m.Run()
	pool.Close()
	teardown()
	return code
}

// Pool returns the migrated database pool, or skips the test when there is none.
func Pool(tb testing.TB) *pgxpool.Pool {
	tb.Helper()
	if pool == nil {
		if skipReason == "" {
			tb.Fatal("pgtest: Pool called without pgtest.Main in TestMain")
		}
		tb.Skip(skipReason)
	}
	return pool
}

// RandomAddress returns a random 20-byte address, for test isolation.
func RandomAddress() common.Address {
	var a common.Address
	_, _ = rand.Read(a[:]) // crypto/rand.Read never returns an error
	return a
}

// NewAgent registers an agent with a random API key and wallet.
func NewAgent(tb testing.TB, q store.DBTX) agents.Agent {
	tb.Helper()
	_, hash, err := agents.NewAPIKey()
	if err != nil {
		tb.Fatal(err)
	}
	a, err := agents.Create(context.Background(), q, tb.Name(), hash, RandomAddress())
	if err != nil {
		tb.Fatal(err)
	}
	return a
}

// Unlimited is a per-payment and daily limit no test reaches.
var Unlimited = func() policy.Amount {
	v, _ := new(big.Int).SetString("1000000000000000000000000000000", 10)
	return policy.NewAmount(v)
}()

// OpenRules is a policy that lets the agent pay origin at any of payTo
// without practical limits or mandates.
func OpenRules(origin string, payTo ...common.Address) policy.Rules {
	pins := make([]string, len(payTo))
	for i, p := range payTo {
		pins[i] = p.Hex()
	}
	raw, err := json.Marshal(map[string]any{
		"per_payment_max": Unlimited, "daily_max": Unlimited,
		"origins": []map[string]any{{"origin": origin, "pay_to": pins}},
	})
	if err != nil {
		panic(err)
	}
	r, err := policy.Parse(raw)
	if err != nil {
		panic(err)
	}
	return r
}

// PutPolicy stores rules as the agent's active policy and returns its version.
func PutPolicy(tb testing.TB, db store.TxBeginner, agentID uuid.UUID, rules policy.Rules) int {
	tb.Helper()
	var v policy.Version
	err := store.InTx(context.Background(), db, func(tx pgx.Tx) error {
		var err error
		v, err = policy.Put(context.Background(), tx, agentID, rules, "pgtest")
		return err
	})
	if err != nil {
		tb.Fatal(err)
	}
	return v.Version
}

func provision(ctx context.Context) (dsn string, teardown func(), err error) {
	if base := os.Getenv(EnvDatabaseURL); base != "" {
		return createDatabase(ctx, base)
	}
	return startContainer(ctx)
}

// createDatabase creates a uniquely named database on an existing server.
func createDatabase(ctx context.Context, base string) (string, func(), error) {
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		return "", nil, err
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		_ = admin.Close(ctx)
		return "", nil, err
	}
	name := "spendgate_test_" + hex.EncodeToString(suffix[:])
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		_ = admin.Close(ctx)
		return "", nil, err
	}
	u, err := url.Parse(base)
	if err != nil {
		_ = admin.Close(ctx)
		return "", nil, fmt.Errorf("%s must be a URL: %w", EnvDatabaseURL, err)
	}
	u.Path = "/" + name
	teardown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	}
	return u.String(), teardown, nil
}

func startContainer(ctx context.Context) (dsn string, teardown func(), err error) {
	// testcontainers panics on some hosts without a docker socket.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("docker: %v", r)
		}
	}()
	// Container lifecycle logs drown test output; failures surface as errors.
	tclog.SetDefault(tclog.NewNoopLogger())
	provider, err := testcontainers.ProviderDefault.GetProvider()
	if err != nil {
		return "", nil, fmt.Errorf("docker: %w", err)
	}
	healthErr := provider.Health(ctx)
	_ = provider.Close()
	if healthErr != nil {
		return "", nil, fmt.Errorf("docker: %w", healthErr)
	}

	ctr, err := postgres.Run(ctx, Image,
		postgres.WithDatabase("spendgate"),
		postgres.WithUsername("spendgate"),
		postgres.WithPassword("spendgate"),
		postgres.BasicWaitStrategies(),
		testcontainers.WithCmdArgs("-c", fmt.Sprintf("max_connections=%d", MaxConnections)),
	)
	teardown = func() { _ = testcontainers.TerminateContainer(ctr) }
	if err != nil {
		teardown()
		return "", nil, err
	}
	dsn, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		teardown()
		return "", nil, err
	}
	return dsn, teardown, nil
}

// ServingRoleGrants are the grants of ADR-0004's serving role that the
// role tests need: it owns nothing, reads everything, appends to the ledger
// and the intent tables, and may update only the columns the application
// writes. {role} is replaced by the role name.
var ServingRoleGrants = []string{
	`GRANT SELECT ON ALL TABLES IN SCHEMA public TO {role}`,
	`GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO {role}`,
	`GRANT INSERT ON ledger_accounts, ledger_transactions, ledger_entries, payment_intents, intent_requirements,
	 authorizations, budgets, counterparty_usage TO {role}`,
	`GRANT UPDATE ON payment_intents, authorizations TO {role}`,
	`GRANT UPDATE (limit_amount, updated_at) ON budgets, counterparty_usage TO {role}`,
}

// RoleConn returns a connection that runs as a new role that owns nothing
// (SET ROLE), with the given grants ({role} is replaced by its name). The
// connection and the role are dropped when the test ends, with whatever the
// role created (temporary tables, functions). The test is skipped when the
// test database user cannot create roles.
func RoleConn(tb testing.TB, grants ...string) *pgx.Conn {
	tb.Helper()
	p := Pool(tb)
	ctx := context.Background()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	role := "sg_test_" + hex.EncodeToString(suffix[:])
	if _, err := p.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN"); err != nil {
		if pgErr, ok := store.PgError(err); ok && pgErr.Code == store.CodeInsufficientPrivilege {
			tb.Skipf("pgtest: cannot create a role: %v", err)
		}
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		ctx := context.Background()
		if _, err := p.Exec(ctx, "DROP OWNED BY "+role); err != nil {
			tb.Errorf("pgtest: drop owned by %s: %v", role, err)
		}
		if _, err := p.Exec(ctx, "DROP ROLE "+role); err != nil {
			tb.Errorf("pgtest: drop role %s: %v", role, err)
		}
	})
	for _, g := range grants {
		if _, err := p.Exec(ctx, strings.ReplaceAll(g, "{role}", role)); err != nil {
			tb.Fatalf("pgtest: %s: %v", g, err)
		}
	}
	c, err := p.Acquire(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	// Hijacked: closed at the end instead of returned to the pool, so the
	// role's session state (temporary objects, SET ROLE) dies with it.
	conn := c.Hijack()
	tb.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "SET ROLE "+role); err != nil {
		tb.Fatal(err)
	}
	return conn
}
