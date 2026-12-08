package payments_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

const network = "eip155:1337"

// fx is an agent with its own wallet and token, funded in the ledger, so
// tests sharing the database never see each other's balances.
type fx struct {
	pool   *pgxpool.Pool
	agent  agents.Agent
	wallet common.Address
	token  common.Address
	allow  config.Allowlist
	payA   common.Address
	payB   common.Address
	origin string
}

func newFx(t testing.TB, funds int64) *fx {
	t.Helper()
	pool := pgtest.Pool(t)
	f := &fx{
		pool: pool, wallet: pgtest.RandomAddress(), token: pgtest.RandomAddress(),
		payA: pgtest.RandomAddress(), payB: pgtest.RandomAddress(),
		origin: "https://seller.example",
	}
	_, hash, _ := agents.NewAPIKey()
	var err error
	if f.agent, err = agents.Create(context.Background(), pool, t.Name(), hash, f.wallet); err != nil {
		t.Fatal(err)
	}
	f.allow = config.Allowlist{{Network: network, Address: strings.ToLower(f.token.Hex()), Decimals: 6,
		Domain: config.EIP712Domain{Name: "USDC", Version: "2"}}}
	if err := store.InTx(context.Background(), pool, func(tx pgx.Tx) error {
		_, err := ledger.Fund(context.Background(), tx, ledger.FundRequest{
			Wallet: f.wallet, Asset: f.asset(), Amount: big.NewInt(funds), ExternalRef: "fund:" + uuid.NewString(),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fx) asset() ledger.Asset { return ledger.Asset{Network: network, Token: f.token} }

// rules builds a policy for f.origin pinning payA and payB.
func (f *fx) rules(t testing.TB, perPayment, daily int64, extra string) policy.Rules {
	t.Helper()
	raw := fmt.Sprintf(`{"per_payment_max":"%d","daily_max":"%d","origins":[{"origin":%q,"pay_to":[%q,%q]%s}]}`,
		perPayment, daily, f.origin, f.payA.Hex(), f.payB.Hex(), extra)
	r, err := policy.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fx) put(t testing.TB, r policy.Rules) int { return pgtest.PutPolicy(t, f.pool, f.agent.ID, r) }

func (f *fx) choice(t testing.TB, amount int64, payTo common.Address) requirements.Choice {
	t.Helper()
	c, err := requirements.Policy{Allowlist: f.allow}.Check(types.PaymentRequirements{
		Scheme: "exact", Network: network, Asset: f.token.Hex(), Amount: big.NewInt(amount).String(),
		PayTo: payTo.Hex(), MaxTimeoutSeconds: 60, Extra: map[string]any{"name": "USDC", "version": "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *fx) url(path string) *url.URL {
	u, _ := url.Parse(f.origin + path)
	return u
}

func (f *fx) reserve(ctx context.Context, path string, now time.Time, resume uuid.UUID, choices ...requirements.Choice) (payments.Reservation, error) {
	return f.reserveRequest(ctx, path, now, resume, "GET", "", choices...)
}

// reserveRequest reserves for a request with a method and body; its request
// hash covers both, as the gateway's Idempotency-Key hash does.
func (f *fx) reserveRequest(ctx context.Context, path string, now time.Time, resume uuid.UUID, method, body string,
	choices ...requirements.Choice,
) (payments.Reservation, error) {
	var res payments.Reservation
	err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
		var err error
		res, err = payments.Reserve(ctx, tx, payments.ReserveRequest{
			AgentID: f.agent.ID, Wallet: f.wallet, URL: f.url(path), Choices: choices,
			Resource: &types.ResourceInfo{URL: f.origin + path}, Now: now, Resume: resume,
			Method: method, RequestHash: sha256.Sum256([]byte(method + " " + f.origin + path + "\n" + body)), Body: body,
		})
		return err
	})
	return res, err
}

func (f *fx) budget(t testing.TB, now time.Time) budgets.Budget {
	t.Helper()
	b, err := budgets.Get(context.Background(), f.pool, f.agent.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// requireProjectionMatchesLedger: budgets and counterparty_usage equal what
// the ledger says, for this agent.
func (f *fx) requireProjectionMatchesLedger(t testing.TB) {
	t.Helper()
	drift, err := budgets.Reconcile(context.Background(), f.pool, f.agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range drift {
		t.Errorf("drift: %s", d)
	}
}

func (f *fx) settle(t testing.TB, id uuid.UUID) {
	t.Helper()
	if err := f.trySettle(id); err != nil {
		t.Fatal(err)
	}
}

// trySettle posts the hold and settles the intent, as the finality poller
// does. It returns the error (for goroutines other than the test's).
func (f *fx) trySettle(id uuid.UUID) error {
	return store.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		in, err := intents.GetForUpdate(context.Background(), tx, id)
		if err != nil {
			return err
		}
		if _, err := ledger.Post(context.Background(), tx, ledger.PostRequest{IntentID: id, Origin: in.Origin, ExternalRef: "test-post:" + id.String()}); err != nil {
			return err
		}
		return intents.Transition(context.Background(), tx, id, intents.StateAuthorized, intents.StateSettled)
	})
}

func (f *fx) void(t testing.TB, id uuid.UUID) {
	t.Helper()
	if err := f.tryVoid(id); err != nil {
		t.Fatal(err)
	}
}

func (f *fx) tryVoid(id uuid.UUID) error {
	return store.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		if _, err := ledger.Void(context.Background(), tx, id, ""); err != nil {
			return err
		}
		return intents.Transition(context.Background(), tx, id, intents.StateAuthorized, intents.StateVoided)
	})
}

func denial(t testing.TB, err error) policy.Reason {
	t.Helper()
	var d *payments.DeniedError
	if !errors.As(err, &d) {
		t.Fatalf("err = %v, want *DeniedError", err)
	}
	return d.Reason
}

func (f *fx) countIntents(t testing.TB) (n, holds int) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `
		SELECT (SELECT count(*) FROM payment_intents WHERE agent_id = $1),
		       (SELECT count(*) FROM ledger_transactions l JOIN payment_intents i ON i.id = l.intent_id
		        WHERE i.agent_id = $1 AND l.kind = 'hold')`, f.agent.ID).Scan(&n, &holds); err != nil {
		t.Fatal(err)
	}
	return n, holds
}

func TestReserveWithoutPolicyIsDenied(t *testing.T) {
	f := newFx(t, 1000)
	_, err := f.reserve(t.Context(), "/x", time.Now(), uuid.Nil, f.choice(t, 10, f.payA))
	if denial(t, err) != policy.ReasonNoPolicy {
		t.Fatalf("reason = %v", err)
	}
	if n, holds := f.countIntents(t); n != 0 || holds != 0 {
		t.Fatalf("denied reservation left %d intents, %d holds", n, holds)
	}
}

// Every deny reason that depends on the database state, and that a denial
// writes nothing (no intent, no hold, budget unchanged).
func TestReserveDenials(t *testing.T) {
	f := newFx(t, 1_000_000)
	f.put(t, f.rules(t, 100, 250, `,"daily_max":"150"`))
	now := time.Now()

	ok, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 100, f.payA))
	if err != nil || ok.Outcome != payments.OutcomeAuthorized {
		t.Fatalf("first payment: %+v, %v", ok.Outcome, err)
	}
	for _, c := range []struct {
		name   string
		amount int64
		payTo  common.Address
		want   policy.Reason
	}{
		{"per payment", 101, f.payA, policy.ReasonPerPaymentLimit},
		{"payTo not pinned", 10, pgtest.RandomAddress(), policy.ReasonPayToNotAllowed},
		// 100 held at the origin; its limit is 150.
		{"origin limit, other pinned payTo", 51, f.payB, policy.ReasonOriginDailyLimit},
	} {
		_, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, c.amount, c.payTo))
		if got := denial(t, err); got != c.want {
			t.Errorf("%s: reason %s, want %s", c.name, got, c.want)
		}
	}
	if n, holds := f.countIntents(t); n != 1 || holds != 1 {
		t.Fatalf("denials wrote intents or holds: %d, %d", n, holds)
	}
	b := f.budget(t, now)
	if b.Held.Int64() != 100 || b.Spent.Sign() != 0 || b.Limit.Int64() != 250 {
		t.Fatalf("budget = %+v", b)
	}
	// A mismatched resource URL is refused as well.
	var res payments.Reservation
	err = store.InTx(t.Context(), f.pool, func(tx pgx.Tx) error {
		res, err = payments.Reserve(t.Context(), tx, payments.ReserveRequest{
			AgentID: f.agent.ID, Wallet: f.wallet, URL: f.url("/x"), Choices: []requirements.Choice{f.choice(t, 1, f.payA)},
			Resource: &types.ResourceInfo{URL: "https://other.example/x"}, Now: now,
		})
		return err
	})
	if denial(t, err) != policy.ReasonResourceURLMismatch {
		t.Fatalf("resource mismatch: %+v %v", res, err)
	}
	f.requireProjectionMatchesLedger(t)
}

// The policy picks among the seller's acceptable requirements: an unpinned
// payTo listed first does not block a pinned one listed second.
func TestReservePicksFirstAllowedRequirement(t *testing.T) {
	f := newFx(t, 1000)
	f.put(t, f.rules(t, 100, 1000, ""))
	res, err := f.reserve(t.Context(), "/x", time.Now(), uuid.Nil,
		f.choice(t, 10, pgtest.RandomAddress()), f.choice(t, 20, f.payB))
	if err != nil || res.Intent.PayTo != f.payB || res.Intent.Amount.Int64() != 20 {
		t.Fatalf("res = %+v, %v", res.Intent, err)
	}
	if res.Intent.PolicyVersion == nil || *res.Intent.PolicyVersion != 1 || res.Intent.PeriodStart == nil {
		t.Fatalf("intent budget fields = %v %v", res.Intent.PolicyVersion, res.Intent.PeriodStart)
	}
}

// Defect 4: rotating payTo among the origin's pinned addresses does not give
// a fresh limit; the counterparty is the origin.
func TestPayToRotationDoesNotBypassOriginLimit(t *testing.T) {
	f := newFx(t, 1_000_000)
	f.put(t, f.rules(t, 100, 10_000, `,"daily_max":"300"`))
	now := time.Now()
	paid := int64(0)
	for i, payTo := range []common.Address{f.payA, f.payB, f.payA, f.payB, f.payA} {
		res, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 100, payTo))
		if i < 3 {
			if err != nil {
				t.Fatalf("payment %d: %v", i, err)
			}
			paid += res.Intent.Amount.Int64()
			continue
		}
		if denial(t, err) != policy.ReasonOriginDailyLimit {
			t.Fatalf("payment %d to %s: %v", i, payTo, err)
		}
	}
	b := f.budget(t, now)
	if len(b.Counterparties) != 1 || b.Counterparties[0].Origin != f.origin || b.Counterparties[0].Held.Int64() != paid {
		t.Fatalf("counterparties = %+v", b.Counterparties)
	}
	f.requireProjectionMatchesLedger(t)
}

// Budgets move with the ledger: hold → held, post → held to spent, void →
// held released, and a voided amount can be spent again.
func TestBudgetFollowsHoldPostVoid(t *testing.T) {
	f := newFx(t, 1_000_000)
	f.put(t, f.rules(t, 100, 200, ""))
	now := time.Now()
	a, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 100, f.payA))
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 100, f.payA))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.budget(t, now); got.Held.Int64() != 200 || got.Spent.Sign() != 0 {
		t.Fatalf("after holds: %+v", got)
	}
	if _, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 1, f.payA)); denial(t, err) != policy.ReasonDailyLimit {
		t.Fatalf("full budget: %v", err)
	}

	f.settle(t, a.Intent.ID)
	got := f.budget(t, now)
	if got.Held.Int64() != 100 || got.Spent.Int64() != 100 || got.Counterparties[0].Spent.Int64() != 100 {
		t.Fatalf("after post: %+v %+v", got, got.Counterparties)
	}
	f.requireProjectionMatchesLedger(t)

	f.void(t, b.Intent.ID)
	got = f.budget(t, now)
	if got.Held.Sign() != 0 || got.Spent.Int64() != 100 || got.Counterparties[0].Held.Sign() != 0 {
		t.Fatalf("after void: %+v %+v", got, got.Counterparties)
	}
	f.requireProjectionMatchesLedger(t)
	// The voided 100 is available again.
	if _, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 100, f.payA)); err != nil {
		t.Fatalf("after void: %v", err)
	}
	// A new UTC day starts from zero.
	if _, err := f.reserve(t.Context(), "/x", now.Add(24*time.Hour), uuid.Nil, f.choice(t, 100, f.payA)); err != nil {
		t.Fatalf("next day: %v", err)
	}
	f.requireProjectionMatchesLedger(t)
}

// I2 under concurrency: 100 goroutines reserve against one daily limit,
// while others post and void earlier holds. At every observation spent + held
// <= limit, the sum of open holds never exceeds the limit, every denial of
// the first wave was justified (the second wave races with voids, so its
// denials are only checked to be daily_limit), and afterwards the projection
// equals the ledger. The pool has a connection per worker, so all 100
// reservations are in flight at once and queue on the budget row lock.
func TestConcurrentReservationsNeverOverspend(t *testing.T) {
	const (
		workers = 100
		limit   = 10_000
	)
	f := newFx(t, 10_000_000) // the wallet is never the constraint
	cfg := f.pool.Config().Copy()
	cfg.MaxConns = workers + 4 // workers, observer, resolver, spare
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f.pool = pool
	f.put(t, f.rules(t, 1000, limit, ""))
	now := time.Now()
	// The first wave fills the budget; half of it is then posted and a
	// quarter voided while the second wave runs.
	first := runWave(t, f, now, workers, 0, 0)
	requireWithinLimit(t, f, now, limit)

	var (
		wg      sync.WaitGroup
		stop    atomic.Bool
		maxSeen atomic.Int64
	)
	wg.Go(func() { // observer; t.Fatal is not allowed off the test goroutine
		for !stop.Load() {
			b, err := budgets.Get(context.Background(), f.pool, f.agent.ID, now)
			if err != nil {
				t.Errorf("observer: %v", err)
				return
			}
			used := new(big.Int).Add(b.Spent, b.Held)
			if used.Int64() > maxSeen.Load() {
				maxSeen.Store(used.Int64())
			}
			if used.Cmp(big.NewInt(limit)) > 0 {
				t.Errorf("overspend observed: spent %s + held %s > %d", b.Spent, b.Held, limit)
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	wg.Go(func() { // resolver
		for i, id := range first.granted {
			var err error
			switch i % 4 {
			case 0, 1:
				err = f.trySettle(id)
			case 2:
				err = f.tryVoid(id)
			}
			if err != nil {
				t.Errorf("resolve %s: %v", id, err)
				return
			}
		}
	})
	// Spread over the resolutions, so voids free budget mid-wave.
	second := runWave(t, f, now, workers, 1, 300*time.Millisecond)
	stop.Store(true)
	wg.Wait()

	requireWithinLimit(t, f, now, limit)
	t.Logf("wave 1: %d granted (%d), %d denied; wave 2: %d granted (%d), %d denied; max observed usage %d",
		len(first.granted), first.sum, first.denied, len(second.granted), second.sum, second.denied, maxSeen.Load())
	if len(first.granted) == 0 || first.denied == 0 {
		t.Fatalf("the first wave should both fill and exhaust the budget: %+v", first)
	}
	f.requireProjectionMatchesLedger(t)
}

type wave struct {
	granted []uuid.UUID
	sum     int64
	denied  int
}

// runWave starts n goroutines at once, each reserving a pseudo-random amount.
// Every denial must be daily_limit. For the first wave (no resolutions run
// concurrently, so usage only grows) it also checks that every denial was
// justified against the usage after the wave.
func runWave(t *testing.T, f *fx, now time.Time, n int, seed uint64, jitter time.Duration) wave {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 42)) //nolint:gosec // reproducible test amounts, not secrets
	amounts := make([]int64, n)
	choices := make([]requirements.Choice, n)
	delays := make([]time.Duration, n)
	for i := range amounts {
		amounts[i] = 100 * (1 + rng.Int64N(10)) // 100..1000
		choices[i] = f.choice(t, amounts[i], f.payA)
		if jitter > 0 {
			delays[i] = time.Duration(rng.Int64N(int64(jitter)))
		}
	}
	var (
		mu     sync.Mutex
		w      wave
		denied []int64
		start  = make(chan struct{})
		wg     sync.WaitGroup
	)
	for i := range n {
		wg.Go(func() {
			<-start
			time.Sleep(delays[i])
			res, err := f.reserve(context.Background(), "/x", now, uuid.Nil, choices[i])
			mu.Lock()
			defer mu.Unlock()
			var d *payments.DeniedError
			switch {
			case err == nil:
				w.granted = append(w.granted, res.Intent.ID)
				w.sum += amounts[i]
			case errors.As(err, &d) && d.Reason == policy.ReasonDailyLimit:
				w.denied++
				denied = append(denied, amounts[i])
			default:
				t.Errorf("reserve %d: %v", amounts[i], err)
			}
		})
	}
	close(start)
	wg.Wait()
	if seed == 0 {
		// A request denied at usage u <= final had u + a > limit, hence
		// final + a > limit too.
		b := f.budget(t, now)
		final := new(big.Int).Add(b.Spent, b.Held).Int64()
		if final != w.sum {
			t.Fatalf("budget usage %d != sum of granted holds %d", final, w.sum)
		}
		for _, a := range denied {
			if final+a <= b.Limit.Int64() {
				t.Fatalf("denied %d although %d of %d was used", a, final, b.Limit)
			}
		}
	}
	return w
}

func requireWithinLimit(t *testing.T, f *fx, now time.Time, limit int64) {
	t.Helper()
	b := f.budget(t, now)
	if used := new(big.Int).Add(b.Spent, b.Held); used.Int64() > limit {
		t.Fatalf("spent %s + held %s > limit %d", b.Spent, b.Held, limit)
	}
	// And from the ledger itself: what this agent holds plus what it paid.
	held, err := ledger.Held(context.Background(), f.pool, f.agent.ID, f.asset())
	if err != nil {
		t.Fatal(err)
	}
	expense, err := ledger.Balance(context.Background(), f.pool, ledger.ExpenseAccount(f.origin), f.asset())
	if err != nil {
		t.Fatal(err)
	}
	if total := new(big.Int).Add(held, expense); total.Int64() > limit {
		t.Fatalf("ledger held %s + expense %s > limit %d", held, expense, limit)
	}
}

// Above the threshold: approval_required with a pending mandate, nothing held.
// Approval, then a retry with the same requirements, authorizes the same
// intent with a hold and consumes the mandate.
func TestMandateApproveThenResume(t *testing.T) {
	f := newFx(t, 1_000_000)
	f.put(t, f.rules(t, 1000, 10_000, ""))
	r := f.rules(t, 1000, 10_000, "")
	th := policy.AmountOf(500)
	r.MandateThreshold = &th
	f.put(t, r)
	now := time.Now()

	res, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 800, f.payA))
	if err != nil || res.Outcome != payments.OutcomeApprovalRequired || res.Mandate == nil {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if res.Intent.State != intents.StateApprovalRequired || res.Mandate.Status != mandates.StatusPending ||
		res.Mandate.MaxAmount.Int64() != 800 || res.Mandate.PolicyVersion != 2 {
		t.Fatalf("intent %s, mandate %+v", res.Intent.State, res.Mandate)
	}
	if _, holds := f.countIntents(t); holds != 0 {
		t.Fatal("approval_required placed a hold")
	}
	if b := f.budget(t, now); b.Held.Sign() != 0 {
		t.Fatalf("pending mandate reserved budget: %+v", b)
	}

	// Retry while pending: same mandate, nothing new.
	again, err := f.reserve(t.Context(), "/x", now, res.Intent.ID, f.choice(t, 800, f.payA))
	if err != nil || again.Outcome != payments.OutcomeApprovalRequired || again.Mandate.ID != res.Mandate.ID {
		t.Fatalf("pending retry = %+v, %v", again, err)
	}

	if _, err := mandates.Approve(t.Context(), f.pool, res.Mandate.ID, "ops", "ok", now); err != nil {
		t.Fatal(err)
	}
	paid, err := f.reserve(t.Context(), "/x", now.Add(time.Second), res.Intent.ID, f.choice(t, 800, f.payA))
	if err != nil || paid.Outcome != payments.OutcomeAuthorized || paid.Intent.ID != res.Intent.ID {
		t.Fatalf("approved retry = %+v, %v", paid, err)
	}
	if paid.Mandate == nil || paid.Mandate.ConsumedAt == nil || paid.Authorization.IntentID != res.Intent.ID {
		t.Fatalf("mandate %+v, authorization %+v", paid.Mandate, paid.Authorization)
	}
	if b := f.budget(t, now); b.Held.Int64() != 800 {
		t.Fatalf("budget after approval = %+v", b)
	}
	// A used mandate cannot authorize anything else.
	if _, err := f.reserve(t.Context(), "/x", now, res.Intent.ID, f.choice(t, 800, f.payA)); !errors.Is(err, payments.ErrNotResumable) {
		t.Fatalf("second use: %v", err)
	}
	f.requireProjectionMatchesLedger(t)
}

// Defect 9: the price changed after approval → the approved mandate is
// superseded, its intent failed, and a new pending mandate is required.
func TestMandatePriceChangedAfterApproval(t *testing.T) {
	f := newFx(t, 1_000_000)
	r := f.rules(t, 1000, 10_000, "")
	th := policy.AmountOf(500)
	r.MandateThreshold = &th
	f.put(t, r)
	now := time.Now()
	res, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 600, f.payA))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mandates.Approve(t.Context(), f.pool, res.Mandate.ID, "ops", "", now); err != nil {
		t.Fatal(err)
	}
	next, err := f.reserve(t.Context(), "/x", now, res.Intent.ID, f.choice(t, 700, f.payA))
	if err != nil || next.Outcome != payments.OutcomeApprovalRequired {
		t.Fatalf("price up: %+v, %v", next, err)
	}
	if next.Superseded == nil || next.Superseded.ID != res.Mandate.ID || next.Mandate.ID == res.Mandate.ID ||
		next.Intent.ID == res.Intent.ID || next.Mandate.Status != mandates.StatusPending {
		t.Fatalf("price up: superseded %+v, new %+v", next.Superseded, next.Mandate)
	}
	old, _ := mandates.Get(t.Context(), f.pool, res.Mandate.ID)
	oldIntent, _ := intents.Get(t.Context(), f.pool, res.Intent.ID)
	if old.Status != mandates.StatusSuperseded || oldIntent.State != intents.StateFailed {
		t.Fatalf("price up: old mandate %s, old intent %s", old.Status, oldIntent.State)
	}
	if _, holds := f.countIntents(t); holds != 0 {
		t.Fatal("a changed price was paid")
	}
}

// Other requirement changes (payTo rotation, a cheaper price) also need a new
// approval; an expired mandate expires its intent.
func TestMandateOtherChangesAndExpiry(t *testing.T) {
	f := newFx(t, 1_000_000)
	r := f.rules(t, 1000, 10_000, "")
	th := policy.AmountOf(500)
	r.MandateThreshold = &th
	f.put(t, r)
	now := time.Now()

	res, _ := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 600, f.payA))
	if _, err := mandates.Approve(t.Context(), f.pool, res.Mandate.ID, "ops", "", now); err != nil {
		t.Fatal(err)
	}
	// payB is pinned too, but it is not what was approved.
	next, err := f.reserve(t.Context(), "/x", now, res.Intent.ID, f.choice(t, 600, f.payB))
	if err != nil || next.Outcome != payments.OutcomeApprovalRequired || next.Superseded == nil {
		t.Fatalf("payTo change: %+v, %v", next, err)
	}
	// Below the threshold now: no mandate needed, the new intent is paid.
	cheaper, err := f.reserve(t.Context(), "/x", now, next.Intent.ID, f.choice(t, 400, f.payB))
	if err != nil || cheaper.Outcome != payments.OutcomeAuthorized || cheaper.Superseded == nil {
		t.Fatalf("cheaper: %+v, %v", cheaper, err)
	}

	// Expiry: lazily on retry.
	res, _ = f.reserve(t.Context(), "/y", now, uuid.Nil, f.choice(t, 600, f.payA))
	late := now.Add(mandates.DefaultTTL + time.Second)
	exp, err := f.reserve(t.Context(), "/y", late, res.Intent.ID, f.choice(t, 600, f.payA))
	if err != nil || exp.Outcome != payments.OutcomeMandateExpired || exp.Mandate.Status != mandates.StatusExpired {
		t.Fatalf("expired: %+v, %v", exp, err)
	}
	if in, _ := intents.Get(t.Context(), f.pool, res.Intent.ID); in.State != intents.StateExpired {
		t.Fatalf("intent = %s", in.State)
	}
	// And by the job.
	res, _ = f.reserve(t.Context(), "/z", now, uuid.Nil, f.choice(t, 600, f.payA))
	if _, err := mandates.Approve(t.Context(), f.pool, res.Mandate.ID, "ops", "", now); err != nil {
		t.Fatal(err)
	}
	if n, err := mandates.ExpireDue(t.Context(), f.pool, late); err != nil || n < 1 {
		t.Fatalf("ExpireDue = %d, %v", n, err)
	}
	if m, _ := mandates.Get(t.Context(), f.pool, res.Mandate.ID); m.Status != mandates.StatusExpired {
		t.Fatalf("approved unused mandate after expiry = %s", m.Status)
	}
	// Rejected: the intent fails; the retry reports it.
	res, _ = f.reserve(t.Context(), "/w", now, uuid.Nil, f.choice(t, 600, f.payA))
	if _, err := mandates.Reject(t.Context(), f.pool, res.Mandate.ID, "ops", "too expensive", now); err != nil {
		t.Fatal(err)
	}
	if in, _ := intents.Get(t.Context(), f.pool, res.Intent.ID); in.State != intents.StateFailed {
		t.Fatalf("rejected intent = %s", in.State)
	}
	f.requireProjectionMatchesLedger(t)
}

// After approval the policy (except the threshold) is evaluated again: a
// budget exhausted meanwhile denies the approved payment, and nothing is
// written, so it can be retried later.
func TestApprovedMandateStillChecksPolicy(t *testing.T) {
	f := newFx(t, 1_000_000)
	r := f.rules(t, 1000, 1000, "")
	th := policy.AmountOf(500)
	r.MandateThreshold = &th
	f.put(t, r)
	now := time.Now()
	res, _ := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 600, f.payA))
	if _, err := mandates.Approve(t.Context(), f.pool, res.Mandate.ID, "ops", "", now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reserve(t.Context(), "/other", now, uuid.Nil, f.choice(t, 500, f.payA)); err != nil {
		t.Fatal(err)
	}
	_, err := f.reserve(t.Context(), "/x", now, res.Intent.ID, f.choice(t, 600, f.payA))
	if denial(t, err) != policy.ReasonDailyLimit {
		t.Fatalf("err = %v", err)
	}
	if m, _ := mandates.Get(t.Context(), f.pool, res.Mandate.ID); m.Status != mandates.StatusApproved || m.ConsumedAt != nil {
		t.Fatalf("mandate after denial = %+v", m)
	}
}

// A new policy version applies to the next reservation, and a lowered daily
// limit blocks new holds without breaking the ones already made.
func TestPolicyVersionsAndLoweredLimit(t *testing.T) {
	f := newFx(t, 1_000_000)
	f.put(t, f.rules(t, 500, 1000, ""))
	now := time.Now()
	if _, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 500, f.payA)); err != nil {
		t.Fatal(err)
	}
	if v := f.put(t, f.rules(t, 500, 300, "")); v != 2 {
		t.Fatalf("version = %d", v)
	}
	if _, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 1, f.payA)); denial(t, err) != policy.ReasonDailyLimit {
		t.Fatalf("lowered limit: %v", err)
	}
	b := f.budget(t, now)
	if b.Held.Int64() != 500 || b.Limit.Int64() != 500 { // never below spent + held
		t.Fatalf("budget = %+v", b)
	}
	hist, err := policy.History(t.Context(), f.pool, f.agent.ID)
	if err != nil || len(hist) != 2 || hist[0].Version != 2 || !hist[0].Active || hist[1].Active {
		t.Fatalf("history = %+v, %v", hist, err)
	}
	raw, _ := json.Marshal(hist[0].Rules)
	if !strings.Contains(string(raw), `"daily_max":"300"`) {
		t.Fatalf("stored rules = %s", raw)
	}
}

// A policy put while a reservation runs applies to it. The reservation reads
// the policy under the agent row lock (FOR SHARE), which conflicts with
// policy.Put's (FOR NO KEY UPDATE): a reservation started while a put is
// open waits for it and then evaluates the new version. Before, it read the
// old version without a lock, waited on the budget row, and held 5000 under
// a daily_max the operator had just lowered to 100 (rewriting the stored
// limit back up).
func TestReserveWaitsForConcurrentPolicyPut(t *testing.T) {
	f := newFx(t, 1_000_000)
	f.put(t, f.rules(t, 10_000, 10_000, ""))
	now := time.Now()
	if _, err := f.reserve(t.Context(), "/x", now, uuid.Nil, f.choice(t, 100, f.payA)); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	put, err := f.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = put.Rollback(context.Background()) }()
	if _, err := policy.Put(ctx, put, f.agent.ID, f.rules(t, 10_000, 100, ""), "ops"); err != nil {
		t.Fatal(err)
	}

	choice := f.choice(t, 5000, f.payA)
	type result struct {
		res payments.Reservation
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := f.reserve(context.Background(), "/x", now, uuid.Nil, choice)
		done <- result{res, err}
	}()
	waitForLockWait(t, f.pool)
	select {
	case r := <-done:
		t.Fatalf("the reservation did not wait for the open policy put: %s, %v", r.res.Outcome, r.err)
	default:
	}
	if err := put.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if got := denial(t, r.err); got != policy.ReasonDailyLimit {
		t.Fatalf("reason = %s (%v), want daily_limit under the new policy", got, r.err)
	}
	b := f.budget(t, now)
	if b.Held.Int64() != 100 || b.Limit.Int64() != 100 {
		t.Fatalf("budget = held %s limit %s, want 100 / 100 (v2)", b.Held, b.Limit)
	}
	if n, holds := f.countIntents(t); n != 1 || holds != 1 {
		t.Fatalf("the denied reservation wrote %d intents, %d holds", n, holds)
	}
	f.requireProjectionMatchesLedger(t)
}

// waitForLockWait returns once a session of this database waits for a lock.
func waitForLockWait(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := pool.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no session waited for a lock")
}

// A mandate shows the operator what the paid request does, and approves
// exactly that request: the same Idempotency-Key (same method, URL, headers
// and body) resumes it; any other request hash needs a new approval.
func TestMandateCoversTheRequest(t *testing.T) {
	f := newFx(t, 1_000_000)
	r := f.rules(t, 1000, 10_000, "")
	th := policy.AmountOf(500)
	r.MandateThreshold = &th
	f.put(t, r)
	now := time.Now()
	const body = `{"order":"delete-everything"}`
	res, err := f.reserveRequest(t.Context(), "/orders", now, uuid.Nil, "POST", body, f.choice(t, 600, f.payA))
	if err != nil || res.Outcome != payments.OutcomeApprovalRequired {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if res.Mandate.Method != "POST" || res.Mandate.BodyPreview != body || res.Mandate.RequestHash == ([32]byte{}) {
		t.Fatalf("mandate = %+v", res.Mandate)
	}
	if _, err := mandates.Approve(t.Context(), f.pool, res.Mandate.ID, "ops", "", now); err != nil {
		t.Fatal(err)
	}
	// Another body for the same URL and price is not what was approved.
	other, err := f.reserveRequest(t.Context(), "/orders", now, res.Intent.ID, "POST", `{"order":"report"}`, f.choice(t, 600, f.payA))
	if err != nil || other.Outcome != payments.OutcomeApprovalRequired || other.Superseded == nil || other.Superseded.ID != res.Mandate.ID {
		t.Fatalf("other body: %+v, %v", other, err)
	}
	// The approved request itself, under its new mandate once approved.
	if _, err := mandates.Approve(t.Context(), f.pool, other.Mandate.ID, "ops", "", now); err != nil {
		t.Fatal(err)
	}
	paid, err := f.reserveRequest(t.Context(), "/orders", now, other.Intent.ID, "POST", `{"order":"report"}`, f.choice(t, 600, f.payA))
	if err != nil || paid.Outcome != payments.OutcomeAuthorized || paid.Intent.ID != other.Intent.ID {
		t.Fatalf("approved request: %+v, %v", paid, err)
	}
	f.requireProjectionMatchesLedger(t)
}
