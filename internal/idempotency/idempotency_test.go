package idempotency_test

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

// clock is a settable fake clock.
type clock struct{ ns atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.ns.Store(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC).UnixNano())
	return c
}
func (c *clock) Now() time.Time          { return time.Unix(0, c.ns.Load()).UTC() }
func (c *clock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

type env struct {
	pool    *pgxpool.Pool
	clock   *clock
	store   *idempotency.Store
	agentID uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := pgtest.Pool(t)
	c := newClock()
	return &env{
		pool:    pool,
		clock:   c,
		store:   &idempotency.Store{DB: pool, TTL: 24 * time.Hour, LockTimeout: time.Minute, Now: c.Now},
		agentID: pgtest.NewAgent(t, pool).ID,
	}
}

var (
	hashA = idempotency.RequestHash(http.MethodGet, "https://seller.example/a", nil)
	hashB = idempotency.RequestHash(http.MethodGet, "https://seller.example/b", nil)
)

func (e *env) begin(t *testing.T, key string, hash [32]byte) (*idempotency.Lock, *idempotency.Response, error) {
	t.Helper()
	return e.store.Begin(context.Background(), e.agentID, key, hash)
}

func (e *env) mustLock(t *testing.T, key string, hash [32]byte) *idempotency.Lock {
	t.Helper()
	lock, replay, err := e.begin(t, key, hash)
	if err != nil || lock == nil || replay != nil {
		t.Fatalf("Begin = %v, %v, %v; want a lock", lock, replay, err)
	}
	return lock
}

func TestCompleteThenReplay(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	lock := e.mustLock(t, "k1", hashA)
	if lock.Recovered || lock.IntentID != uuid.Nil {
		t.Fatalf("fresh lock = %+v", lock)
	}

	// While locked, a retry is told to wait.
	if _, _, err := e.begin(t, "k1", hashA); !errors.Is(err, idempotency.ErrInProgress) {
		t.Fatalf("retry while locked: %v, want ErrInProgress", err)
	}

	resp := idempotency.Response{
		Status: http.StatusOK,
		Header: http.Header{"Payment-Response": {"eyJ..."}, "Content-Type": {"application/json"}},
		Body:   []byte(`{"ok":true}`),
	}
	if err := lock.Complete(ctx, e.pool, resp); err != nil {
		t.Fatal(err)
	}
	if err := lock.Complete(ctx, e.pool, resp); !errors.Is(err, idempotency.ErrLockLost) {
		t.Fatalf("second Complete: %v, want ErrLockLost", err)
	}

	e.clock.Advance(23 * time.Hour)
	lock2, replay, err := e.begin(t, "k1", hashA)
	if err != nil || lock2 != nil || replay == nil {
		t.Fatalf("replay Begin = %v, %v, %v", lock2, replay, err)
	}
	if replay.Status != resp.Status || string(replay.Body) != string(resp.Body) ||
		replay.Header.Get("Payment-Response") != "eyJ..." || replay.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("replay = %+v, want %+v", replay, resp)
	}

	// The same key with another agent is a different key.
	other := pgtest.NewAgent(t, e.pool)
	if l, _, err := e.store.Begin(ctx, other.ID, "k1", hashB); err != nil || l == nil {
		t.Fatalf("other agent, same key: %v, %v", l, err)
	}
}

func TestMismatchedRequest(t *testing.T) {
	e := newEnv(t)
	lock := e.mustLock(t, "k", hashA)
	// Mismatch wins over in-progress and over replay: the client has a bug.
	if _, _, err := e.begin(t, "k", hashB); !errors.Is(err, idempotency.ErrMismatch) {
		t.Fatalf("different hash while locked: %v, want ErrMismatch", err)
	}
	if err := lock.Complete(context.Background(), e.pool, idempotency.Response{Status: 200}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.begin(t, "k", hashB); !errors.Is(err, idempotency.ErrMismatch) {
		t.Fatalf("different hash after completion: %v, want ErrMismatch", err)
	}
}

func TestInvalidKey(t *testing.T) {
	e := newEnv(t)
	for _, key := range []string{"", "has space", "tab\t", strings.Repeat("x", 256), "ключ"} {
		if _, _, err := e.begin(t, key, hashA); !errors.Is(err, idempotency.ErrInvalidKey) {
			t.Errorf("Begin(%q): %v, want ErrInvalidKey", key, err)
		}
	}
	if !idempotency.ValidKey(strings.Repeat("x", 255)) || !idempotency.ValidKey("9f8b-ab_c.~") {
		t.Error("valid keys rejected")
	}
}

// TestStaleLockRecovery: when the holder dies after creating the intent, a
// retry past LockTimeout takes the key over and resumes the same intent; the
// dead holder can no longer complete it.
func TestStaleLockRecovery(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	dead := e.mustLock(t, "k", hashA)
	intentID := newIntent(t, e.pool, e.agentID)

	// The intent and the recovery point commit together.
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error { return dead.SetIntent(ctx, tx, intentID) })
	if err != nil {
		t.Fatal(err)
	}

	e.clock.Advance(59 * time.Second)
	if _, _, err := e.begin(t, "k", hashA); !errors.Is(err, idempotency.ErrInProgress) {
		t.Fatalf("before LockTimeout: %v, want ErrInProgress", err)
	}
	e.clock.Advance(2 * time.Second)
	lock := e.mustLock(t, "k", hashA)
	if !lock.Recovered || lock.IntentID != intentID {
		t.Fatalf("recovered lock = %+v, want intent %s", lock, intentID)
	}

	if err := dead.Complete(ctx, e.pool, idempotency.Response{Status: 500}); !errors.Is(err, idempotency.ErrLockLost) {
		t.Fatalf("dead holder Complete: %v, want ErrLockLost", err)
	}
	if err := dead.SetIntent(ctx, e.pool, intentID); !errors.Is(err, idempotency.ErrLockLost) {
		t.Fatalf("dead holder SetIntent: %v, want ErrLockLost", err)
	}
	if err := lock.Complete(ctx, e.pool, idempotency.Response{Status: 200}); err != nil {
		t.Fatal(err)
	}
}

// TestSetIntentRollsBack: a recovery point written in a rolled-back
// transaction does not survive, so a retry does not resume a phantom intent.
func TestSetIntentRollsBack(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	lock := e.mustLock(t, "k", hashA)
	intentID := newIntent(t, e.pool, e.agentID)
	boom := errors.New("crash before commit")
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		if err := lock.SetIntent(ctx, tx, intentID); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if err := lock.Release(ctx, e.pool); err != nil {
		t.Fatal(err)
	}
	retry := e.mustLock(t, "k", hashA)
	if !retry.Recovered || retry.IntentID != uuid.Nil {
		t.Fatalf("retry = %+v, want no recovery point", retry)
	}
}

func TestReleaseAllowsRetry(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	lock := e.mustLock(t, "k", hashA)
	if err := lock.Release(ctx, e.pool); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(ctx, e.pool); !errors.Is(err, idempotency.ErrLockLost) {
		t.Fatalf("second Release: %v, want ErrLockLost", err)
	}
	retry := e.mustLock(t, "k", hashA)
	if !retry.Recovered {
		t.Fatal("retry after release not marked Recovered")
	}
	if _, _, err := e.begin(t, "k", hashB); !errors.Is(err, idempotency.ErrMismatch) {
		t.Fatalf("released key keeps its request hash: %v", err)
	}
}

func TestExpiry(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	lock := e.mustLock(t, "k", hashA)
	if err := lock.Complete(ctx, e.pool, idempotency.Response{Status: 200}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(24 * time.Hour)
	// Expired: the key is forgotten, even for a different request.
	fresh := e.mustLock(t, "k", hashB)
	if fresh.Recovered || fresh.IntentID != uuid.Nil {
		t.Fatalf("lock on expired key = %+v, want fresh", fresh)
	}
	if err := fresh.Complete(ctx, e.pool, idempotency.Response{Status: 201}); err != nil {
		t.Fatal(err)
	}
	if _, replay, err := e.begin(t, "k", hashB); err != nil || replay == nil || replay.Status != 201 {
		t.Fatalf("replay after reuse = %v, %v", replay, err)
	}

	// DeleteExpired removes expired, unlocked keys only.
	e.mustLock(t, "locked", hashA)
	e.clock.Advance(25 * time.Hour)
	e.mustLock(t, "new", hashA) // takes the clock's "now"; not expired
	n, err := e.store.DeleteExpired(ctx, e.pool)
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("DeleteExpired removed %d keys", n)
	}
	var keys []string
	rows, err := e.pool.Query(ctx, `SELECT key FROM idempotency_keys WHERE agent_id = $1 ORDER BY key`, e.agentID)
	if err != nil {
		t.Fatal(err)
	}
	if keys, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	if strings.Join(keys, ",") != "locked,new" {
		t.Fatalf("keys after DeleteExpired = %v, want [locked new]", keys)
	}
}

// TestConcurrentSameKey: of many simultaneous requests with one key, exactly
// one proceeds; the rest are told it is in progress. After completion they
// all get the replay.
func TestConcurrentSameKey(t *testing.T) {
	e := newEnv(t)
	const n = 32
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		locks      []*idempotency.Lock
		inProgress int
	)
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lock, replay, err := e.store.Begin(context.Background(), e.agentID, "race", hashA)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, idempotency.ErrInProgress):
				inProgress++
			case err != nil:
				t.Error(err)
			case replay != nil:
				t.Error("unexpected replay")
			default:
				locks = append(locks, lock)
			}
		}()
	}
	close(start)
	wg.Wait()
	if len(locks) != 1 || inProgress != n-1 {
		t.Fatalf("locks = %d, in progress = %d", len(locks), inProgress)
	}
	if err := locks[0].Complete(context.Background(), e.pool, idempotency.Response{Status: 200, Body: []byte("once")}); err != nil {
		t.Fatal(err)
	}

	var replays atomic.Int32
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lock, replay, err := e.store.Begin(context.Background(), e.agentID, "race", hashA)
			if err != nil || lock != nil || replay == nil || string(replay.Body) != "once" {
				t.Errorf("after completion: %v, %v, %v", lock, replay, err)
				return
			}
			replays.Add(1)
		}()
	}
	wg.Wait()
	if replays.Load() != n {
		t.Fatalf("replays = %d, want %d", replays.Load(), n)
	}
}

func TestRequestHash(t *testing.T) {
	// Length prefixes keep different splits apart.
	if idempotency.RequestHash("GET", "ab", []byte("c")) == idempotency.RequestHash("GET", "a", []byte("bc")) {
		t.Fatal("hash collides across field boundaries")
	}
	if idempotency.RequestHash("GET", "u", nil) != idempotency.RequestHash("GET", "u", []byte{}) {
		t.Fatal("nil and empty body hash differently")
	}
	if idempotency.RequestHash("GET", "u", nil) == idempotency.RequestHash("POST", "u", nil) {
		t.Fatal("method ignored")
	}
}

func newIntent(t *testing.T, pool *pgxpool.Pool, agentID uuid.UUID) uuid.UUID {
	t.Helper()
	in, err := intents.Create(context.Background(), pool, intents.New{
		AgentID: agentID, ResourceURL: "https://seller.example/a", Origin: "https://seller.example",
		Scheme: "exact", Network: "eip155:80002", Asset: pgtest.RandomAddress(), PayTo: pgtest.RandomAddress(),
		Amount: big.NewInt(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	return in.ID
}
