package mandates_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

const origin = "https://seller.example"

func terms(amount int64, payTo common.Address) mandates.Terms {
	return mandates.Terms{
		Scheme: "exact", Network: "eip155:1337", Asset: common.HexToAddress("0x41e94eb019c0762f9bfcf9fb1e58725bfb0e7582"),
		PayTo: payTo, Amount: big.NewInt(amount), Origin: origin, ResourceURL: origin + "/x",
		Method: "POST", RequestHash: sha256.Sum256([]byte("POST " + origin + "/x")),
	}
}

func TestHash(t *testing.T) {
	payTo := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	base := terms(100, payTo)
	h := mandates.Hash(base)
	if h != mandates.Hash(terms(100, payTo)) {
		t.Fatal("hash is not deterministic")
	}
	for name, mutate := range map[string]func(*mandates.Terms){
		"amount":   func(x *mandates.Terms) { x.Amount = big.NewInt(101) },
		"payTo":    func(x *mandates.Terms) { x.PayTo = common.HexToAddress("0xb2") },
		"asset":    func(x *mandates.Terms) { x.Asset = common.HexToAddress("0xc3") },
		"network":  func(x *mandates.Terms) { x.Network = "eip155:137" },
		"origin":   func(x *mandates.Terms) { x.Origin = "https://other.example" },
		"resource": func(x *mandates.Terms) { x.ResourceURL = origin + "/y" },
		"scheme":   func(x *mandates.Terms) { x.Scheme = "upto" },
		"method":   func(x *mandates.Terms) { x.Method = "DELETE" },
		"request":  func(x *mandates.Terms) { x.RequestHash[0] ^= 1 },
		// Length prefixes: moving bytes between fields changes the hash.
		"split": func(x *mandates.Terms) { x.Origin, x.ResourceURL = origin+"/", "x" },
	} {
		x := terms(100, payTo)
		mutate(&x)
		if mandates.Hash(x) == h {
			t.Errorf("%s change keeps the hash", name)
		}
	}
}

type fx struct {
	pool  *pgxpool.Pool
	agent agents.Agent
	payTo common.Address
}

func newFx(t *testing.T) *fx {
	t.Helper()
	pool := pgtest.Pool(t)
	return &fx{pool: pool, agent: pgtest.NewAgent(t, pool), payTo: pgtest.RandomAddress()}
}

// pending creates an approval_required intent with a pending mandate.
func (f *fx) pending(t *testing.T, amount int64, ttl time.Duration) mandates.Mandate {
	t.Helper()
	var m mandates.Mandate
	tm := terms(amount, f.payTo)
	err := store.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		in, err := intents.Create(context.Background(), tx, intents.New{
			AgentID: f.agent.ID, ResourceURL: tm.ResourceURL, Origin: origin, Scheme: "exact", Network: tm.Network,
			Asset: tm.Asset, PayTo: f.payTo, Amount: tm.Amount,
		})
		if err != nil {
			return err
		}
		if err := intents.Transition(context.Background(), tx, in.ID, intents.StateCreated, intents.StateApprovalRequired); err != nil {
			return err
		}
		m, err = mandates.Create(context.Background(), tx, mandates.New{
			AgentID: f.agent.ID, IntentID: in.ID, Terms: tm, BodyPreview: mandates.Preview(`{"order":1}`),
			PolicyVersion: 1, ExpiresAt: time.Now().Add(ttl),
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func intentState(t *testing.T, pool *pgxpool.Pool, m mandates.Mandate) intents.State {
	t.Helper()
	in, err := intents.Get(context.Background(), pool, m.IntentID)
	if err != nil {
		t.Fatal(err)
	}
	return in.State
}

func TestLifecycle(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	now := time.Now()

	m := f.pending(t, 100, time.Hour)
	if m.Status != mandates.StatusPending || m.RequirementsHash != mandates.Hash(terms(100, f.payTo)) || m.MaxAmount.Int64() != 100 ||
		m.Method != "POST" || m.RequestHash != terms(100, f.payTo).RequestHash || m.BodyPreview != `{"order":1}` {
		t.Fatalf("created = %+v", m)
	}
	a, err := mandates.Approve(ctx, f.pool, m.ID, "ops", "fine", now)
	if err != nil || a.Status != mandates.StatusApproved || a.DecidedBy != "ops" || a.DecisionNote != "fine" || a.DecidedAt == nil {
		t.Fatalf("approve = %+v, %v", a, err)
	}
	// Decided once.
	if _, err := mandates.Reject(ctx, f.pool, m.ID, "ops2", "", now); !errors.Is(err, mandates.ErrNotPending) {
		t.Fatalf("reject after approve: %v", err)
	}
	if _, err := mandates.Approve(ctx, f.pool, m.ID, "ops2", "", now); !errors.Is(err, mandates.ErrNotPending) {
		t.Fatalf("approve twice: %v", err)
	}

	r := f.pending(t, 100, time.Hour)
	if r, err = mandates.Reject(ctx, f.pool, r.ID, "ops", "no", now); err != nil || r.Status != mandates.StatusRejected {
		t.Fatalf("reject = %+v, %v", r, err)
	}
	if s := intentState(t, f.pool, r); s != intents.StateFailed {
		t.Fatalf("rejected mandate's intent = %s", s)
	}

	// Expired before the decision: approving expires it.
	e := f.pending(t, 100, time.Hour)
	e, err = mandates.Approve(ctx, f.pool, e.ID, "ops", "", now.Add(2*time.Hour))
	if !errors.Is(err, mandates.ErrExpired) || e.Status != mandates.StatusExpired {
		t.Fatalf("late approve = %+v, %v", e, err)
	}
	if s := intentState(t, f.pool, e); s != intents.StateExpired {
		t.Fatalf("expired mandate's intent = %s", s)
	}

	if _, err := mandates.Approve(ctx, f.pool, m.ID, "", "", now); err == nil {
		t.Fatal("approve without decided_by")
	}
	list, err := mandates.List(ctx, f.pool, mandates.Filter{AgentID: f.agent.ID, Status: mandates.StatusApproved})
	if err != nil || len(list) != 1 || list[0].ID != m.ID {
		t.Fatalf("list = %+v, %v", list, err)
	}
	all, _ := mandates.List(ctx, f.pool, mandates.Filter{AgentID: f.agent.ID})
	if len(all) != 3 {
		t.Fatalf("list all = %d", len(all))
	}
}

// guard is the error a guard must raise: SQLSTATE and constraint ("" for
// any constraint name).
type guard struct{ code, constraint string }

var (
	immutable  = guard{store.CodeInsufficientPrivilege, ""}
	transition = guard{store.CodeCheckViolation, "mandates_transition"}
)

func requireGuard(t *testing.T, name string, err error, want guard) {
	t.Helper()
	if !store.IsConstraint(err, want.code, want.constraint) {
		t.Errorf("%s: err = %v, want SQLSTATE %s %s", name, err, want.code, want.constraint)
	}
}

// The database enforces the lifecycle for any writer, each rule with its
// own error (a typo in the SQL would not pass as a working guard).
func TestDatabaseGuards(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	m := f.pending(t, 100, time.Hour)

	// An intent cannot leave approval_required for authorized without its
	// approved mandate being used in the same transaction.
	err := intents.Transition(ctx, f.pool, m.IntentID, intents.StateApprovalRequired, intents.StateAuthorized)
	requireGuard(t, "authorized with a pending mandate", err, guard{store.CodeCheckViolation, "payment_intents_mandate"})
	for _, c := range []struct {
		name, sql string
		want      guard
	}{
		{"approve without decider", `UPDATE mandates SET status = 'approved' WHERE id = $1`, guard{store.CodeCheckViolation, "mandates_decision"}},
		{"pending to pending used", `UPDATE mandates SET consumed_at = now() WHERE id = $1`, transition},
		{"terms", `UPDATE mandates SET max_amount = max_amount * 2 WHERE id = $1`, immutable},
		{"method", `UPDATE mandates SET method = 'GET' WHERE id = $1`, immutable},
		{"request hash", `UPDATE mandates SET request_hash = sha256('y') WHERE id = $1`, immutable},
		{"body preview", `UPDATE mandates SET body_preview = '{}' WHERE id = $1`, immutable},
		{"expiry", `UPDATE mandates SET expires_at = expires_at + interval '1 day' WHERE id = $1`, immutable},
		{"hash", `UPDATE mandates SET requirements_hash = sha256('x') WHERE id = $1`, immutable},
		{"delete", `DELETE FROM mandates WHERE id = $1`, immutable},
	} {
		_, err := f.pool.Exec(ctx, c.sql, m.ID)
		requireGuard(t, c.name, err, c.want)
	}
	if _, err := mandates.Approve(ctx, f.pool, m.ID, "ops", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, sql string
		want      guard
	}{
		{"approved to rejected", `UPDATE mandates SET status = 'rejected' WHERE id = $1`, transition},
		{"approved to pending", `UPDATE mandates SET status = 'pending' WHERE id = $1`, transition},
		{"rewrite decision", `UPDATE mandates SET decided_by = 'mallory' WHERE id = $1`, immutable},
	} {
		_, err := f.pool.Exec(ctx, c.sql, m.ID)
		requireGuard(t, c.name, err, c.want)
	}
	// Approved and used in one transaction: allowed, then final.
	err = store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
		if err := mandates.Consume(ctx, tx, m.ID, time.Now()); err != nil {
			return err
		}
		return intents.Transition(ctx, tx, m.IntentID, intents.StateApprovalRequired, intents.StateAuthorized)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, sql string }{
		{"used to expired", `UPDATE mandates SET status = 'expired' WHERE id = $1`},
		{"used to superseded", `UPDATE mandates SET status = 'superseded' WHERE id = $1`},
		{"unuse", `UPDATE mandates SET consumed_at = NULL WHERE id = $1`},
	} {
		_, err := f.pool.Exec(ctx, c.sql, m.ID)
		requireGuard(t, c.name, err, immutable)
	}
	if err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error { return mandates.Consume(ctx, tx, m.ID, time.Now()) }); !errors.Is(err, mandates.ErrNotPending) {
		t.Fatalf("second use: %v", err)
	}

	// Inserting a mandate: pending only, for an approval_required intent of
	// the same agent with the same terms.
	const insertCopy = `
		INSERT INTO mandates (agent_id, intent_id, requirements_hash, max_amount, origin, pay_to, network, asset,
		                      resource_url, method, request_hash, policy_version, expires_at, status)
		SELECT agent_id, $2, requirements_hash, max_amount * $3, origin, pay_to, network, asset, resource_url,
		       method, request_hash, policy_version, expires_at, $4 FROM mandates WHERE id = $1`
	_, err = f.pool.Exec(ctx, insertCopy, m.ID, m.IntentID, 1, "pending")
	requireGuard(t, "second mandate for an authorized intent", err, guard{store.CodeCheckViolation, "mandates_guard"})
	// other's intent is approval_required: a mandate born approved, or one
	// approving less than the intent's amount, is refused too.
	other := f.pending(t, 100, time.Hour)
	if _, err := f.pool.Exec(ctx, `UPDATE mandates SET status = 'superseded' WHERE id = $1`, other.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.pool.Exec(ctx, insertCopy, m.ID, other.IntentID, 1, "approved")
	requireGuard(t, "mandate inserted approved", err, guard{store.CodeCheckViolation, "mandates_guard"})
}

func TestExpireDue(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	soon := f.pending(t, 100, time.Minute)
	approved := f.pending(t, 100, time.Minute)
	if _, err := mandates.Approve(ctx, f.pool, approved.ID, "ops", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	later := f.pending(t, 100, time.Hour)
	if _, err := mandates.ExpireDue(ctx, f.pool, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		m    mandates.Mandate
		want mandates.Status
		in   intents.State
	}{
		{soon, mandates.StatusExpired, intents.StateExpired},
		{approved, mandates.StatusExpired, intents.StateExpired},
		{later, mandates.StatusPending, intents.StateApprovalRequired},
	} {
		got, err := mandates.Get(ctx, f.pool, c.m.ID)
		if err != nil || got.Status != c.want || intentState(t, f.pool, c.m) != c.in {
			t.Errorf("mandate %s: %s (intent %s), want %s (%s)", c.m.ID, got.Status, intentState(t, f.pool, c.m), c.want, c.in)
		}
	}
	if _, err := mandates.Get(ctx, f.pool, f.agent.ID); !errors.Is(err, mandates.ErrNotFound) {
		t.Fatalf("Get(unknown) = %v", err)
	}
}

func TestPreview(t *testing.T) {
	long := strings.Repeat("é", mandates.MaxPreview) // 2 bytes each
	for _, c := range []struct{ body, want string }{
		{"", ""},
		{`{"q":"report"}`, `{"q":"report"}`},
		{"\xff\xfe", "[2 bytes, not UTF-8 text]"},
		{long, strings.Repeat("é", mandates.MaxPreview/2) + fmt.Sprintf("… [%d bytes]", len(long))},
	} {
		if got := mandates.Preview(c.body); got != c.want {
			t.Errorf("Preview(%.20q) = %.40q, want %.40q", c.body, got, c.want)
		}
	}
}
