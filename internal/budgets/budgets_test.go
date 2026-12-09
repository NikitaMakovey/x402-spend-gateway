package budgets_test

import (
	"context"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

const origin = "https://seller.example"

type fx struct {
	pool  *pgxpool.Pool
	agent agents.Agent
	asset ledger.Asset
	payTo common.Address
	day   time.Time
	// originMax is the origin limit hold passes to budgets.Lock.
	originMax *big.Int
}

// newFx: an agent with a policy (so its holds must be budgeted), funds and a
// fresh token.
func newFx(t *testing.T) *fx {
	t.Helper()
	pool := pgtest.Pool(t)
	f := &fx{pool: pool, agent: pgtest.NewAgent(t, pool), payTo: pgtest.RandomAddress(), day: budgets.Period(time.Now())}
	f.asset = ledger.Asset{Network: "eip155:1337", Token: pgtest.RandomAddress()}
	pgtest.PutPolicy(t, pool, f.agent.ID, pgtest.OpenRules(origin, f.payTo))
	f.tx(t, func(tx pgx.Tx) error {
		_, err := ledger.Fund(context.Background(), tx, ledger.FundRequest{
			Wallet: f.agent.Wallet, Asset: f.asset, Amount: big.NewInt(1_000_000), ExternalRef: "fund:" + uuid.NewString(),
		})
		return err
	})
	return f
}

func (f *fx) tx(t *testing.T, fn func(pgx.Tx) error) {
	t.Helper()
	if err := store.InTx(context.Background(), f.pool, fn); err != nil {
		t.Fatal(err)
	}
}

// hold creates an authorized intent with a hold, budgeted on f.day with the
// given daily limit; it bypasses the policy evaluation on purpose (the
// database backstop is under test).
func (f *fx) hold(ctx context.Context, tx pgx.Tx, amount, limit int64, period *time.Time) (uuid.UUID, error) {
	if period != nil {
		if _, err := budgets.Lock(ctx, tx, f.agent.ID, *period, big.NewInt(limit), origin, f.originMax); err != nil {
			return uuid.Nil, err
		}
	}
	in, err := intents.Create(ctx, tx, intents.New{
		AgentID: f.agent.ID, ResourceURL: origin + "/x", Origin: origin, Scheme: "exact", Network: f.asset.Network,
		Asset: f.asset.Token, PayTo: f.payTo, Amount: big.NewInt(amount), PeriodStart: period, PolicyVersion: 1,
	})
	if err != nil {
		return uuid.Nil, err
	}
	if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
		return uuid.Nil, err
	}
	_, err = ledger.Hold(ctx, tx, ledger.HoldRequest{IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: big.NewInt(amount)})
	return in.ID, err
}

// The CHECK constraint is the last line of I2: even a writer that skips the
// policy cannot hold past the day's limit.
func TestCheckRejectsHoldAboveLimit(t *testing.T) {
	f := newFx(t)
	f.tx(t, func(tx pgx.Tx) error {
		_, err := f.hold(context.Background(), tx, 60, 100, &f.day)
		return err
	})
	err := store.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		_, err := f.hold(context.Background(), tx, 41, 100, &f.day)
		return err
	})
	if !budgets.IsBackstop(err) {
		t.Fatalf("hold above the limit: err = %v", err)
	}
	// Exactly at the limit is fine.
	f.tx(t, func(tx pgx.Tx) error {
		_, err := f.hold(context.Background(), tx, 40, 100, &f.day)
		return err
	})
	b, err := budgets.Get(context.Background(), f.pool, f.agent.ID, f.day)
	if err != nil || b.Held.Int64() != 100 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
}

func TestCounterpartyCheckRejectsHoldAboveOriginLimit(t *testing.T) {
	f := newFx(t)
	f.originMax = big.NewInt(10)
	err := store.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		_, err := f.hold(context.Background(), tx, 11, 1000, &f.day)
		return err
	})
	if !budgets.IsBackstop(err) {
		t.Fatalf("hold above the origin limit: err = %v", err)
	}
}

// An agent with a policy cannot get a hold that skips the budget.
func TestBudgetedAgentHoldNeedsPeriod(t *testing.T) {
	f := newFx(t)
	err := store.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		_, err := f.hold(context.Background(), tx, 1, 0, nil)
		return err
	})
	if !store.IsConstraint(err, store.CodeCheckViolation, "budgets_projection") {
		t.Fatalf("unbudgeted hold: err = %v", err)
	}
	// A period without a budget row is refused as well.
	err = store.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		in, err := intents.Create(context.Background(), tx, intents.New{
			AgentID: f.agent.ID, ResourceURL: origin + "/x", Origin: origin, Scheme: "exact", Network: f.asset.Network,
			Asset: f.asset.Token, PayTo: f.payTo, Amount: big.NewInt(1), PeriodStart: ptr(f.day.AddDate(0, 0, 7)), PolicyVersion: 1,
		})
		if err != nil {
			return err
		}
		if err := intents.Transition(context.Background(), tx, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
			return err
		}
		_, err = ledger.Hold(context.Background(), tx, ledger.HoldRequest{IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: big.NewInt(1)})
		return err
	})
	if !store.IsConstraint(err, store.CodeCheckViolation, "budgets_projection") {
		t.Fatalf("hold without a budget row: err = %v", err)
	}
}

// Only the projection trigger writes spent and held; rows cannot be deleted
// or re-keyed, and the intent's period is frozen once authorized.
func TestProjectionIsWrittenOnlyByTheLedger(t *testing.T) {
	f := newFx(t)
	var id uuid.UUID
	f.tx(t, func(tx pgx.Tx) error {
		var err error
		id, err = f.hold(context.Background(), tx, 10, 100, &f.day)
		return err
	})
	ctx := context.Background()
	for name, sql := range map[string]string{
		"budget spent":       `UPDATE budgets SET spent = spent + 1 WHERE agent_id = $1`,
		"budget held":        `UPDATE budgets SET held = 0 WHERE agent_id = $1`,
		"budget key":         `UPDATE budgets SET period_start = period_start + 1 WHERE agent_id = $1`,
		"budget delete":      `DELETE FROM budgets WHERE agent_id = $1`,
		"counterparty held":  `UPDATE counterparty_usage SET held = 0 WHERE agent_id = $1`,
		"counterparty key":   `UPDATE counterparty_usage SET origin = 'https://other.example' WHERE agent_id = $1`,
		"counterparty del":   `DELETE FROM counterparty_usage WHERE agent_id = $1`,
		"insert with usage":  `INSERT INTO budgets (agent_id, period_start, spent, limit_amount) VALUES ($1, '2001-01-01', 5, 10)`,
		"intent period":      `UPDATE payment_intents SET period_start = period_start + 1 WHERE agent_id = $1`,
		"intent policy vers": `UPDATE payment_intents SET policy_version = 7 WHERE agent_id = $1`,
	} {
		if _, err := f.pool.Exec(ctx, sql, f.agent.ID); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
			t.Errorf("%s: err = %v, want insufficient_privilege", name, err)
		}
	}
	// Limits may change (policy updates), and only through the projection
	// does usage move.
	if _, err := f.pool.Exec(ctx, `UPDATE budgets SET limit_amount = 50 WHERE agent_id = $1`, f.agent.ID); err != nil {
		t.Fatal(err)
	}
	// Below usage, the CHECK refuses the limit.
	if _, err := f.pool.Exec(ctx, `UPDATE budgets SET limit_amount = 5 WHERE agent_id = $1`, f.agent.ID); !budgets.IsBackstop(err) {
		t.Fatalf("limit below usage: %v", err)
	}
	var day time.Time
	if err := f.pool.QueryRow(ctx, `SELECT period_start FROM payment_intents WHERE id = $1`, id).Scan(&day); err != nil || !day.Equal(f.day) {
		t.Fatalf("period = %s, %v", day, err)
	}
}

// TestProjectionGuardedAgainstServingRole: a role that owns nothing, even
// with UPDATE on every column of budgets (more than ADR-0004 grants), cannot
// move spent/held from a trigger of its own on a temporary table (trigger
// depth 2, which the guard alone used to accept), nor attach the projection
// functions to one; its normal holds still project (the projection runs as
// the owner).
func TestProjectionGuardedAgainstServingRole(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.tx(t, func(tx pgx.Tx) error {
		_, err := f.hold(ctx, tx, 10, 100, &f.day)
		return err
	})
	conn := pgtest.RoleConn(t, append(pgtest.ServingRoleGrants, `GRANT UPDATE ON budgets, counterparty_usage TO {role}`)...)
	denied := func(what string, err error) {
		t.Helper()
		if !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
			t.Errorf("%s: err = %v, want insufficient_privilege", what, err)
		}
	}
	_, err := conn.Exec(ctx, `UPDATE budgets SET held = 0 WHERE agent_id = $1`, f.agent.ID)
	denied("direct update", err)
	if _, err := conn.Exec(ctx, `
		CREATE FUNCTION pg_temp.reset() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			UPDATE public.budgets SET spent = 0, held = 0;
			UPDATE public.counterparty_usage SET spent = 0, held = 0;
			RETURN NULL;
		END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `CREATE TEMP TABLE poke (x int)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `CREATE TRIGGER poke AFTER INSERT ON poke FOR EACH STATEMENT EXECUTE FUNCTION pg_temp.reset()`); err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, `INSERT INTO poke VALUES (1)`)
	denied("reset from a temporary table's trigger", err)
	for _, fn := range []string{"budgets_project", "budgets_project_channel"} {
		_, err := conn.Exec(ctx, `CREATE TRIGGER p_`+fn+` AFTER INSERT ON poke FOR EACH ROW EXECUTE FUNCTION public.`+fn+`()`)
		denied("attach "+fn, err)
	}

	// Normal holds, as a role with exactly the serving role's grants
	// (UPDATE on limit_amount and updated_at only): the budget moves.
	serving := pgtest.RoleConn(t, pgtest.ServingRoleGrants...)
	if err := pgx.BeginFunc(ctx, serving, func(tx pgx.Tx) error {
		_, err := f.hold(ctx, tx, 15, 100, &f.day)
		return err
	}); err != nil {
		t.Fatalf("hold as the serving role: %v", err)
	}
	var spent, held int64
	if err := f.pool.QueryRow(ctx, `SELECT spent::bigint, held::bigint FROM budgets WHERE agent_id = $1`, f.agent.ID).Scan(&spent, &held); err != nil {
		t.Fatal(err)
	}
	if spent != 0 || held != 25 {
		t.Fatalf("budget spent %d held %d, want 0 and 25", spent, held)
	}
	drift, err := budgets.Reconcile(ctx, f.pool, f.agent.ID)
	if err != nil || len(drift) != 0 {
		t.Fatalf("reconcile: %v %v", drift, err)
	}
}

// Reconcile is empty for a consistent projection and reports a drift
// injected with the guard disabled (inside a rolled-back transaction).
func TestReconcileDetectsDrift(t *testing.T) {
	f := newFx(t)
	var a, b uuid.UUID
	f.tx(t, func(tx pgx.Tx) error {
		var err error
		if a, err = f.hold(context.Background(), tx, 10, 100, &f.day); err != nil {
			return err
		}
		b, err = f.hold(context.Background(), tx, 20, 100, &f.day)
		return err
	})
	f.tx(t, func(tx pgx.Tx) error {
		if _, err := ledger.Post(context.Background(), tx, ledger.PostRequest{IntentID: a, Origin: origin, ExternalRef: "post:" + a.String()}); err != nil {
			return err
		}
		return intents.Transition(context.Background(), tx, a, intents.StateAuthorized, intents.StateSettled)
	})
	if d, err := budgets.Reconcile(context.Background(), f.pool, f.agent.ID); err != nil || len(d) != 0 {
		t.Fatalf("consistent projection: %v, %v", d, err)
	}
	got, _ := budgets.Get(context.Background(), f.pool, f.agent.ID, f.day)
	if got.Spent.Int64() != 10 || got.Held.Int64() != 20 {
		t.Fatalf("budget = %+v", got)
	}

	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `ALTER TABLE budgets DISABLE TRIGGER budgets_guard`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE budgets SET held = held - 5 WHERE agent_id = $1`, f.agent.ID); err != nil {
		t.Fatal(err)
	}
	d, err := budgets.Reconcile(context.Background(), tx, f.agent.ID)
	if err != nil || len(d) != 1 || d[0].Origin != "" || d[0].Held.Int64() != 15 || d[0].LHeld.Int64() != 20 || d[0].LSpent.Int64() != 10 {
		t.Fatalf("drift = %v, %v", d, err)
	}
	// The open hold b is what the ledger holds for the day.
	if held, err := ledger.Held(context.Background(), f.pool, f.agent.ID, f.asset); err != nil || held.Int64() != 20 {
		t.Fatalf("ledger held = %v, %v (hold %s)", held, err, b)
	}
}

func TestSummarize(t *testing.T) {
	f := newFx(t)
	sum, err := budgets.Summarize(context.Background(), f.pool, f.agent.ID, f.day)
	if err != nil || sum.PolicyVersion == nil || sum.Spent != "0" || len(sum.Counterparties) != 1 || !sum.Counterparties[0].Allowed {
		t.Fatalf("summary = %+v, %v", sum, err)
	}
	// Without a policy: usage only, null limits.
	other := pgtest.NewAgent(t, f.pool)
	sum, err = budgets.Summarize(context.Background(), f.pool, other.ID, f.day)
	if err != nil || sum.PolicyVersion != nil || sum.DailyMax != nil || sum.Available != nil {
		t.Fatalf("summary without policy = %+v, %v", sum, err)
	}
	// Usage at an origin the policy dropped stays visible.
	f.tx(t, func(tx pgx.Tx) error {
		_, err := f.hold(context.Background(), tx, 10, 1_000_000, &f.day)
		return err
	})
	rules := pgtest.OpenRules("https://new.example", f.payTo)
	cap := policy.AmountOf(100)
	rules.DailyMax = cap
	pgtest.PutPolicy(t, f.pool, f.agent.ID, rules)
	sum, err = budgets.Summarize(context.Background(), f.pool, f.agent.ID, f.day)
	if err != nil || *sum.Available != "90" || len(sum.Counterparties) != 2 {
		t.Fatalf("summary = %+v, %v", sum, err)
	}
	if c := sum.Counterparties[1]; c.Origin != origin || c.Allowed || c.Held != "10" {
		t.Fatalf("dropped origin = %+v", c)
	}
}

func TestPeriod(t *testing.T) {
	// 23:30 at UTC-5 is the next UTC day.
	at := time.Date(2026, 12, 9, 23, 30, 0, 0, time.FixedZone("EST", -5*3600))
	if got := budgets.Period(at); !got.Equal(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("Period = %s", got)
	}
}

func ptr[T any](v T) *T { return &v }

// The trigger checks every budgeted hold against the agent's active policy,
// so a writer that skips the evaluation, or wrote a stale limit, cannot hold
// what the policy denies.
func TestHoldIsCheckedAgainstActivePolicy(t *testing.T) {
	f := newFx(t)
	pinned := f.payTo
	raw := `{"per_payment_max":"100","daily_max":"250","mandate_threshold":"80",
		"origins":[{"origin":"` + origin + `","pay_to":["` + pinned.Hex() + `"],"daily_max":"200"}]}`
	rules, err := policy.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	version := pgtest.PutPolicy(t, f.pool, f.agent.ID, rules)
	ctx := context.Background()
	// The stored limits are huge: only the policy check can refuse.
	const huge = 1_000_000
	hold := func(amount int64, mutate func(*intents.New)) error {
		return store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
			if _, err := budgets.Lock(ctx, tx, f.agent.ID, f.day, big.NewInt(huge), origin, big.NewInt(huge)); err != nil {
				return err
			}
			n := intents.New{
				AgentID: f.agent.ID, ResourceURL: origin + "/x", Origin: origin, Scheme: "exact", Network: f.asset.Network,
				Asset: f.asset.Token, PayTo: pinned, Amount: big.NewInt(amount), PeriodStart: &f.day, PolicyVersion: version,
			}
			if mutate != nil {
				mutate(&n)
			}
			in, err := intents.Create(ctx, tx, n)
			if err != nil {
				return err
			}
			if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
				return err
			}
			_, err = ledger.Hold(ctx, tx, ledger.HoldRequest{IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: n.Amount})
			return err
		})
	}
	for _, c := range []struct {
		name   string
		amount int64
		mutate func(*intents.New)
	}{
		{"stale policy version", 10, func(n *intents.New) { n.PolicyVersion = version - 1 }},
		{"unpinned payTo", 10, func(n *intents.New) { n.PayTo = pgtest.RandomAddress() }},
		{"unlisted origin", 10, func(n *intents.New) { n.Origin, n.ResourceURL = "https://other.example", "https://other.example/x" }},
		{"above per_payment_max", 101, nil},
		{"above the threshold without a mandate", 81, nil},
	} {
		if err := hold(c.amount, c.mutate); !budgets.IsBackstop(err) {
			t.Errorf("%s: err = %v, want the policy backstop", c.name, err)
		}
	}
	// Within every rule: accepted, up to the limits of the policy (not the
	// stored ones).
	for range 2 {
		if err := hold(80, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := hold(41, nil); !budgets.IsBackstop(err) { // origin daily_max 200
		t.Fatalf("above the origin daily_max: %v", err)
	}
	if err := hold(40, nil); err != nil {
		t.Fatal(err)
	}
	if err := hold(1, nil); !budgets.IsBackstop(err) {
		t.Fatalf("origin full: %v", err)
	}
	b, err := budgets.Get(ctx, f.pool, f.agent.ID, f.day)
	if err != nil || b.Held.Int64() != 200 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
}

// A pending mandate reserves nothing: the database refuses a hold for an
// intent waiting for approval (or one not yet authorized), budgeted or not.
func TestHoldNeedsAuthorizedIntent(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	for _, to := range []intents.State{intents.StateApprovalRequired, intents.StateCreated} {
		err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
			if _, err := budgets.Lock(ctx, tx, f.agent.ID, f.day, big.NewInt(1000), origin, nil); err != nil {
				return err
			}
			in, err := intents.Create(ctx, tx, intents.New{
				AgentID: f.agent.ID, ResourceURL: origin + "/x", Origin: origin, Scheme: "exact", Network: f.asset.Network,
				Asset: f.asset.Token, PayTo: f.payTo, Amount: big.NewInt(1), PeriodStart: &f.day, PolicyVersion: 1,
			})
			if err != nil {
				return err
			}
			if to != intents.StateCreated {
				if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, to); err != nil {
					return err
				}
			}
			_, err = ledger.Hold(ctx, tx, ledger.HoldRequest{IntentID: in.ID, AgentID: f.agent.ID, Wallet: f.agent.Wallet, Asset: f.asset, Amount: big.NewInt(1)})
			return err
		})
		if !store.IsConstraint(err, store.CodeCheckViolation, "budgets_projection") {
			t.Errorf("hold in %s: err = %v", to, err)
		}
	}
	// Not even without a budget period (an agent without a policy).
	other := pgtest.NewAgent(t, f.pool)
	unbudgeted := func(to intents.State) (uuid.UUID, error) {
		var id uuid.UUID
		err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
			if _, err := ledger.Fund(ctx, tx, ledger.FundRequest{Wallet: other.Wallet, Asset: f.asset, Amount: big.NewInt(10), ExternalRef: "fund:" + uuid.NewString()}); err != nil {
				return err
			}
			in, err := intents.Create(ctx, tx, intents.New{
				AgentID: other.ID, ResourceURL: origin + "/x", Origin: origin, Scheme: "exact", Network: f.asset.Network,
				Asset: f.asset.Token, PayTo: f.payTo, Amount: big.NewInt(1),
			})
			if err != nil {
				return err
			}
			id = in.ID
			if to != intents.StateCreated {
				if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, to); err != nil {
					return err
				}
			}
			_, err = ledger.Hold(ctx, tx, ledger.HoldRequest{IntentID: in.ID, AgentID: other.ID, Wallet: other.Wallet, Asset: f.asset, Amount: big.NewInt(1)})
			return err
		})
		return id, err
	}
	if _, err := unbudgeted(intents.StateApprovalRequired); !store.IsConstraint(err, store.CodeCheckViolation, "budgets_projection") {
		t.Fatalf("unbudgeted hold in approval_required: err = %v", err)
	}
	// An unbudgeted hold (no policy, the ledger's own use) cannot be given a
	// budget period afterwards: its post or void would move a day the hold
	// never reached, and the projection would drift from the ledger.
	id, err := unbudgeted(intents.StateCreated)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE payment_intents SET period_start = $2, policy_version = 1 WHERE id = $1`,
		id, f.day.Format(time.DateOnly)); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
		t.Fatalf("budget period added to a held intent: err = %v", err)
	}
}
