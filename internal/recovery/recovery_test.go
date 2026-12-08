package recovery_test

import (
	"context"
	"math/big"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recovery"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

type fixture struct {
	pool    *pgxpool.Pool
	key     *signer.PrivateKey
	agent   agents.Agent
	asset   ledger.Asset
	allow   config.Allowlist
	reserve func() uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := pgtest.Pool(t)
	ecdsaKey, _ := crypto.GenerateKey()
	key, _ := signer.ParsePrivateKey(hexutil.Encode(crypto.FromECDSA(ecdsaKey)))
	_, hash, _ := agents.NewAPIKey()
	agent, err := agents.Create(t.Context(), pool, t.Name(), hash, key.Address())
	if err != nil {
		t.Fatal(err)
	}
	payTo := pgtest.RandomAddress()
	pgtest.PutPolicy(t, pool, agent.ID, pgtest.OpenRules("https://s.example", payTo))
	token := pgtest.RandomAddress()
	network := "eip155:1337"
	allow := config.Allowlist{{Network: "eip155:1337", Address: strings.ToLower(token.Hex()), Decimals: 6,
		Domain: config.EIP712Domain{Name: "USDC", Version: "2"}}}
	asset := ledger.Asset{Network: network, Token: token}
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := ledger.Fund(t.Context(), tx, ledger.FundRequest{Wallet: key.Address(), Asset: asset,
			Amount: big.NewInt(100), ExternalRef: "fund:" + uuid.NewString()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	reserve := func() uuid.UUID {
		choice, err := requirements.Policy{Allowlist: allow}.Check(types.PaymentRequirements{
			Scheme: "exact", Network: network, Asset: token.Hex(), Amount: "10", PayTo: payTo.Hex(),
			MaxTimeoutSeconds: 60, Extra: map[string]any{"name": "USDC", "version": "2"},
		})
		if err != nil {
			t.Fatal(err)
		}
		var res payments.Reservation
		if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			res, err = payments.Reserve(t.Context(), tx, payments.ReserveRequest{AgentID: agent.ID, Wallet: key.Address(),
				URL: &url.URL{Scheme: "https", Host: "s.example", Path: "/x"}, Resource: &types.ResourceInfo{URL: "https://s.example/x"},
				Choices: []requirements.Choice{choice}, Now: time.Now()})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return res.Intent.ID
	}
	return &fixture{pool: pool, key: key, agent: agent, asset: asset, allow: allow, reserve: reserve}
}

// Crash after hold: the intent, the hold and the nonce are committed, the
// process dies before signing, and nobody retries. The job voids the hold
// once it is older than After, and leaves signed intents alone.
func TestVoidsStaleUnsignedHolds(t *testing.T) {
	f := newFixture(t)
	pool, key, asset, allow := f.pool, f.key, f.asset, f.allow
	unsigned, signed := f.reserve(), f.reserve()
	svc := &signer.Service{DB: pool, Keys: signer.NewKeyring(key), Allowlist: allow}
	if _, err := svc.SignIntent(t.Context(), signed); err != nil {
		t.Fatal(err)
	}
	if avail, _ := ledger.Available(t.Context(), pool, key.Address(), asset); avail.Int64() != 80 {
		t.Fatalf("available = %s after two holds", avail)
	}

	// Too young: untouched.
	job := &recovery.Job{DB: pool, After: time.Hour}
	if n, err := job.Tick(t.Context()); err != nil || n != 0 {
		t.Fatalf("tick = %d, %v", n, err)
	}

	job.After = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	n, err := job.Tick(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("voided %d", n)
	}
	in, _ := intents.Get(t.Context(), pool, unsigned)
	if in.State != intents.StateVoided || in.FailureReason != recovery.VoidReason {
		t.Fatalf("unsigned intent = %s (%q)", in.State, in.FailureReason)
	}
	if kind, _ := ledger.Resolution(t.Context(), pool, unsigned); kind != ledger.KindVoid {
		t.Fatalf("resolution = %q", kind)
	}
	if in, _ := intents.Get(t.Context(), pool, signed); in.State != intents.StateAuthorized {
		t.Fatalf("signed intent = %s, want authorized (the poller owns it)", in.State)
	}
	if avail, _ := ledger.Available(t.Context(), pool, key.Address(), asset); avail.Int64() != 90 {
		t.Fatalf("available = %s after the void", avail)
	}
	if tb, _ := ledger.TrialBalance(t.Context(), pool, asset); tb.Sign() != 0 {
		t.Fatalf("trial balance = %s", tb)
	}

	// The voided intent can never be signed afterwards.
	if _, err := svc.SignIntent(t.Context(), unsigned); err == nil {
		t.Fatal("signed a voided intent")
	}
	// Same nonce stays recorded: it is never reused.
	auth, _ := intents.GetAuthorization(t.Context(), pool, unsigned)
	if auth.Signature != nil {
		t.Fatal("voided authorization has a signature")
	}
}

// The job pins READ COMMITTED. With default_transaction_isolation set to
// REPEATABLE READ (per role or database), a job blocked on the intent row
// lock would otherwise read the authorization from its older snapshot, miss
// the signature committed meanwhile and void a signed intent.
func TestRecoveryIgnoresRepeatableReadDefault(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	id := f.reserve()

	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	rr, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Close()
	var iso string
	if err := rr.QueryRow(ctx, `SHOW default_transaction_isolation`).Scan(&iso); err != nil || iso != "repeatable read" {
		t.Fatalf("isolation = %q, %v", iso, err)
	}

	// The signer's side: lock the intent, attach the signature, commit later.
	signer, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signer.Rollback(ctx) }()
	if _, err := intents.GetForUpdate(ctx, signer, id); err != nil {
		t.Fatal(err)
	}
	if err := intents.AttachSignature(ctx, signer, id, []byte{9}); err != nil {
		t.Fatal(err)
	}

	job := &recovery.Job{DB: rr, After: time.Nanosecond}
	done := make(chan error, 1)
	go func() {
		_, err := job.Tick(ctx)
		done <- err
	}()
	waitForLockWaiters(t, f.pool, 1)
	if err := signer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	in, _ := intents.Get(ctx, f.pool, id)
	auth, _ := intents.GetAuthorization(ctx, f.pool, id)
	kind, _ := ledger.Resolution(ctx, f.pool, id)
	if in.State != intents.StateAuthorized || auth.Signature == nil || kind != "" {
		t.Fatalf("intent %s, signature %x, resolution %q: a signed intent was voided", in.State, auth.Signature, kind)
	}
}

// waitForLockWaiters waits until at least n backends wait on a lock.
func waitForLockWaiters(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d lock waiters after 10s, want %d", waiting, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Stored responses do not pile up: every tick deletes expired, unlocked
// idempotency keys (and the response bodies stored with them).
func TestTickDeletesExpiredIdempotencyKeys(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	var now time.Time
	idem := &idempotency.Store{DB: f.pool, TTL: time.Hour, Now: func() time.Time { return now }}
	complete := func(key string) {
		lock, _, err := idem.Begin(ctx, f.agent.ID, key, idempotency.RequestHash("GET", "https://s.example/"+key, nil))
		if err != nil {
			t.Fatal(err)
		}
		if err := lock.Complete(ctx, f.pool, idempotency.Response{Status: 200, Body: make([]byte, 1024)}); err != nil {
			t.Fatal(err)
		}
	}
	now = time.Now().Add(-2 * time.Hour)
	complete("old")
	now = time.Now()
	complete("fresh")

	job := &recovery.Job{DB: f.pool, Idempotency: idem}
	if _, err := job.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var keys []string
	rows, err := f.pool.Query(ctx, `SELECT key FROM idempotency_keys WHERE agent_id = $1 ORDER BY key`, f.agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if keys, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0] != "fresh" {
		t.Fatalf("keys after tick = %v, want [fresh]", keys)
	}
}
