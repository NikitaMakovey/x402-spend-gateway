package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

// rulesJSON builds a policy for the env's seller origin; pins are payTo
// addresses, extra is spliced into the origin object.
func rulesJSON(perPayment, daily int64, threshold string, origin string, extra string, pins ...common.Address) policy.Rules {
	ps := make([]string, len(pins))
	for i, p := range pins {
		ps[i] = fmt.Sprintf("%q", p.Hex())
	}
	th := ""
	if threshold != "" {
		th = fmt.Sprintf(`,"mandate_threshold":%q`, threshold)
	}
	raw := fmt.Sprintf(`{"per_payment_max":"%d","daily_max":"%d"%s,"origins":[{"origin":%q,"pay_to":[%s]%s}]}`,
		perPayment, daily, th, origin, strings.Join(ps, ","), extra)
	r, err := policy.Parse([]byte(raw))
	if err != nil {
		panic(err)
	}
	return r
}

func thresholdRules(threshold int64, perPayment int64) func(e *gwEnv) policy.Rules {
	return func(e *gwEnv) policy.Rules {
		return rulesJSON(perPayment, 1_000_000, fmt.Sprint(threshold), e.origin, "", e.chain.Seller.Address)
	}
}

type approvalBody struct {
	Error               string `json:"error"`
	Reason              string `json:"reason"`
	MandateID           string `json:"mandate_id"`
	MandateStatus       string `json:"mandate_status"`
	Amount              string `json:"amount"`
	Origin              string `json:"origin"`
	PayTo               string `json:"pay_to"`
	SupersededMandateID string `json:"superseded_mandate_id"`
	IntentID            string `json:"intent_id"`
}

func decode(t *testing.T, r gwResponse) approvalBody {
	t.Helper()
	var b approvalBody
	if err := json.Unmarshal(r.Body, &b); err != nil {
		t.Fatalf("body %s: %v", r.Body, err)
	}
	return b
}

func (e *gwEnv) requireApproval(t *testing.T, r gwResponse) uuid.UUID {
	t.Helper()
	requireStatus(t, r, http.StatusConflict, gateway.CodeApprovalRequired)
	b := decode(t, r)
	id, err := uuid.Parse(b.MandateID)
	if err != nil || r.Header.Get(gateway.HeaderMandateID) != b.MandateID || b.MandateStatus != string(mandates.StatusPending) {
		t.Fatalf("approval body = %+v, header %q", b, r.Header.Get(gateway.HeaderMandateID))
	}
	return id
}

// requireProjectionMatchesLedger: the agent's budgets equal what the ledger
// says (budgets.Reconcile is empty), and spent + held stays within the limit
// on every day. It returns the usage summed over the agent's budget days
// (the days its intents were charged to, not the clock's: a test that runs
// across UTC midnight charges two days) with the latest day's limit.
func (e *gwEnv) requireProjectionMatchesLedger(t *testing.T) budgets.Budget {
	t.Helper()
	drift, err := budgets.Reconcile(t.Context(), e.pool, e.agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range drift {
		t.Errorf("budget drift: %s", d)
	}
	rows, err := e.pool.Query(t.Context(), `SELECT period_start FROM budgets WHERE agent_id = $1 ORDER BY period_start`, e.agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	days, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		t.Fatal(err)
	}
	total := budgets.Budget{AgentID: e.agent.ID, Spent: new(big.Int), Held: new(big.Int)}
	for _, day := range days {
		b, err := budgets.Get(t.Context(), e.pool, e.agent.ID, day)
		if err != nil || b.Limit == nil {
			t.Fatalf("budget %s: %+v, %v", day.Format(time.DateOnly), b, err)
		}
		if new(big.Int).Add(b.Spent, b.Held).Cmp(b.Limit) > 0 {
			t.Fatalf("%s: spent %s + held %s > limit %s", day.Format(time.DateOnly), b.Spent, b.Held, b.Limit)
		}
		total.Spent.Add(total.Spent, b.Spent)
		total.Held.Add(total.Held, b.Held)
		total.PeriodStart, total.Limit = b.PeriodStart, b.Limit
	}
	return total
}

// agentBudget is GET /v1/budget with the agent's key.
func (e *gwEnv) agentBudget(t *testing.T, key string) (int, budgets.Summary) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.gatewayURL+"/v1/budget", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var s budgets.Summary
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, s
}

// DoD: above the threshold → 409 approval_required with a pending mandate and
// no hold → approve via the admin API → the retry with the same key pays on
// the simulated chain and settles; the budget follows the ledger throughout.
func TestGatewayMandateApproveThenPays(t *testing.T) {
	e := newGateway(t, gwOptions{rules: thresholdRules(price-1, price)})
	sellerBefore := balance(t, e.chain, e.chain.Seller.Address)

	first := e.fetch(t, "big-1", e.paidRequest())
	mid := e.requireApproval(t, first)
	if b := decode(t, first); b.Amount != fmt.Sprint(price) || b.Origin != e.origin || b.PayTo != strings.ToLower(e.chain.Seller.Address.Hex()) {
		t.Fatalf("approval body = %+v", b)
	}
	if ni, na, nh := e.counts(t); ni != 1 || na != 0 || nh != 0 || e.paidHits.Load() != 0 {
		t.Fatalf("pending: %d intents, %d nonces, %d holds, %d paid", ni, na, nh, e.paidHits.Load())
	}
	// The agent sees its limits, not the threshold (it could split a
	// purchase into payments just below it).
	if code, sum := e.agentBudget(t, e.apiKey); code != http.StatusOK || sum.Held != "0" || sum.MandateThreshold != nil ||
		sum.DailyMax == nil {
		t.Fatalf("budget = %d %+v", code, sum)
	}
	if sum, err := e.admin.Budget(t.Context(), e.agent.ID, time.Time{}); err != nil || sum.MandateThreshold == nil ||
		*sum.MandateThreshold != fmt.Sprint(price-1) {
		t.Fatalf("admin budget = %+v, %v", sum, err)
	}
	// The operator sees what the paid request does next to its price.
	if m, err := e.admin.Mandate(t.Context(), mid); err != nil || m.Method != http.MethodGet || m.ResourceURL != e.sellerURL ||
		len(m.RequestHash) != 66 {
		t.Fatalf("mandate view = %+v, %v", m, err)
	}
	// Retry while pending: the same mandate, nothing paid.
	if again := e.fetch(t, "big-1", e.paidRequest()); e.requireApproval(t, again) != mid {
		t.Fatal("pending retry created another mandate")
	}

	pending, err := e.admin.Mandates(t.Context(), "pending", e.agent.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != mid || pending[0].MaxAmount != fmt.Sprint(price) {
		t.Fatalf("pending mandates = %+v, %v", pending, err)
	}
	if _, err := e.admin.Approve(t.Context(), mid, "e2e"); err != nil {
		t.Fatal(err)
	}

	res := e.fetch(t, "big-1", e.paidRequest())
	if res.Status != http.StatusOK || !strings.Contains(string(res.Body), "paid content") {
		t.Fatalf("after approval: %d %s", res.Status, res.Body)
	}
	in, _ := e.onlyIntent(t)
	if res.Header.Get(gateway.HeaderIntentID) != in.ID.String() || e.paidHits.Load() != 1 {
		t.Fatalf("intent %s / header %s, paid %d", in.ID, res.Header.Get(gateway.HeaderIntentID), e.paidHits.Load())
	}
	wantDelta(t, "seller", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), +price)
	m, _ := e.admin.Mandate(t.Context(), mid)
	if m.Status != mandates.StatusApproved || m.ConsumedAt == nil {
		t.Fatalf("mandate after payment = %+v", m)
	}
	if b := e.requireProjectionMatchesLedger(t); b.Held.Int64() != price || b.Spent.Sign() != 0 {
		t.Fatalf("budget before finality = %+v", b)
	}

	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 1 {
		t.Fatalf("tick: %+v", st)
	}
	if b := e.requireProjectionMatchesLedger(t); b.Held.Sign() != 0 || b.Spent.Int64() != price {
		t.Fatalf("budget after settlement = %+v", b)
	}
	// The stored answer is replayed; nothing is paid twice.
	if again := e.fetch(t, "big-1", e.paidRequest()); again.Status != http.StatusOK || again.Header.Get(gateway.HeaderReplayed) != "true" {
		t.Fatalf("replay = %d %v", again.Status, again.Header)
	}
	if e.paidHits.Load() != 1 {
		t.Fatalf("paid %d times", e.paidHits.Load())
	}
}

// DoD (defect 9): the seller raises the price after the approval → the
// approved mandate does not cover it: refused, the old mandate is superseded,
// a new one is pending, nothing is paid. Approving the new one pays.
func TestGatewayPriceIncreaseAfterApprove(t *testing.T) {
	const higher = 2 * price
	e := newGateway(t, gwOptions{rules: thresholdRules(price-1, higher), altPrice: higher})
	m1 := e.requireApproval(t, e.fetch(t, "k", e.paidRequest()))
	if _, err := e.admin.Approve(t.Context(), m1, ""); err != nil {
		t.Fatal(err)
	}

	e.useAlt.Store(true)
	refused := e.fetch(t, "k", e.paidRequest())
	m2 := e.requireApproval(t, refused)
	if b := decode(t, refused); m2 == m1 || b.SupersededMandateID != m1.String() || b.Amount != fmt.Sprint(higher) {
		t.Fatalf("price change answer = %+v", b)
	}
	if e.paidHits.Load() != 0 {
		t.Fatal("a changed price was paid")
	}
	if _, _, nh := e.counts(t); nh != 0 {
		t.Fatalf("%d holds", nh)
	}
	if old, _ := e.admin.Mandate(t.Context(), m1); old.Status != mandates.StatusSuperseded || old.ConsumedAt != nil {
		t.Fatalf("old mandate = %+v", old)
	}
	// The old approval cannot be reused for the old price either.
	if _, err := e.admin.Approve(t.Context(), m1, ""); err == nil {
		t.Fatal("superseded mandate approved again")
	}

	if _, err := e.admin.Approve(t.Context(), m2, ""); err != nil {
		t.Fatal(err)
	}
	res := e.fetch(t, "k", e.paidRequest())
	if res.Status != http.StatusOK || e.paidHits.Load() != 1 {
		t.Fatalf("after second approval: %d %s, paid %d", res.Status, res.Body, e.paidHits.Load())
	}
	id, _ := uuid.Parse(res.Header.Get(gateway.HeaderIntentID))
	in, err := intents.Get(t.Context(), e.pool, id)
	if err != nil || in.Amount.Int64() != higher {
		t.Fatalf("paid intent = %+v, %v", in, err)
	}
	e.requireProjectionMatchesLedger(t)
}

func TestGatewayMandateRejectedAndExpired(t *testing.T) {
	e := newGateway(t, gwOptions{rules: thresholdRules(price-1, price)})
	m := e.requireApproval(t, e.fetch(t, "rej", e.paidRequest()))
	if _, err := e.admin.Reject(t.Context(), m, "not today"); err != nil {
		t.Fatal(err)
	}
	rejected := e.fetch(t, "rej", e.paidRequest())
	requireStatus(t, rejected, http.StatusForbidden, gateway.CodeMandateRejected)
	if again := e.fetch(t, "rej", e.paidRequest()); again.Status != http.StatusForbidden || !bytesEqual(again.Body, rejected.Body) {
		t.Fatalf("rejected replay = %d %s", again.Status, again.Body)
	}

	m = e.requireApproval(t, e.fetch(t, "exp", e.paidRequest()))
	e.gwClock.Advance(mandates.DefaultTTL + time.Minute)
	if _, err := e.recovery.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.admin.Mandate(t.Context(), m); got.Status != mandates.StatusExpired {
		t.Fatalf("mandate after expiry = %s", got.Status)
	}
	requireStatus(t, e.fetch(t, "exp", e.paidRequest()), http.StatusGone, gateway.CodeMandateExpired)
	if e.paidHits.Load() != 0 {
		t.Fatalf("paid %d", e.paidHits.Load())
	}
	// A new key asks for a new approval.
	e.requireApproval(t, e.fetch(t, "exp-2", e.paidRequest()))
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }

// DoD (I9): an agent key on the admin API is 403; the admin routes do not
// exist on the agent listener; an admin key is not an agent key.
func TestGatewayAgentKeyOnAdminAPI(t *testing.T) {
	e := newGateway(t, gwOptions{})
	do := func(base, method, path, key, body string) int {
		req, _ := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	self := e.agent.ID.String()
	open := `{"per_payment_max":"1000000000","daily_max":"1000000000","origins":[]}`
	for _, r := range []struct{ method, path, body string }{
		{"PUT", "/admin/v1/agents/" + self + "/policy", open},
		{"GET", "/admin/v1/mandates", ""},
		{"POST", "/admin/v1/agents", `{"name":"x"}`},
		{"GET", "/admin/v1/agents/" + self + "/budget", ""},
	} {
		if code := do(e.adminURL, r.method, r.path, e.apiKey, r.body); code != http.StatusForbidden {
			t.Errorf("agent key on admin %s %s = %d, want 403", r.method, r.path, code)
		}
		for _, key := range []string{e.admin.Key, e.apiKey} {
			if code := do(e.gatewayURL, r.method, r.path, key, r.body); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
				t.Errorf("admin route %s %s on the agent listener = %d", r.method, r.path, code)
			}
		}
	}
	requireStatus(t, e.fetchAs(t, e.admin.Key, "k", e.paidRequest()), http.StatusUnauthorized, gateway.CodeUnauthorized)
	if code, _ := e.agentBudget(t, e.admin.Key); code != http.StatusUnauthorized {
		t.Fatalf("admin key on /v1/budget = %d", code)
	}
	// The agent's attempt did not change its policy.
	if v, err := e.admin.Policy(t.Context(), e.agent.ID); err != nil || v.Version != 1 {
		t.Fatalf("policy = %+v, %v", v, err)
	}
}

// DoD (defect 4): the seller rotates payTo. An address the policy does not
// pin is refused; pinned addresses share the origin's daily limit, so the
// rotation does not open a fresh limit.
func TestGatewayPayToRotationDoesNotBypassOriginLimit(t *testing.T) {
	rotated := pgtest.RandomAddress()
	e := newGateway(t, gwOptions{altPrice: price, altPayTo: rotated})

	// Only the original payTo pinned: the rotated one is refused.
	if _, err := e.admin.PutPolicy(t.Context(), e.agent.ID,
		mustJSON(t, rulesJSON(price, 1_000_000, "", e.origin, fmt.Sprintf(`,"daily_max":"%d"`, 2*price), e.chain.Seller.Address))); err != nil {
		t.Fatal(err)
	}
	e.useAlt.Store(true)
	denied := e.fetch(t, "rot-0", e.paidRequest())
	requireStatus(t, denied, http.StatusForbidden, gateway.CodePolicyDenied)
	if b := decode(t, denied); b.Reason != string(policy.ReasonPayToNotAllowed) {
		t.Fatalf("reason = %q", b.Reason)
	}

	// Both pinned, origin limit 2 × price: two payments, alternating
	// payTo, then the origin is exhausted whichever address is asked.
	if _, err := e.admin.PutPolicy(t.Context(), e.agent.ID,
		mustJSON(t, rulesJSON(price, 1_000_000, "", e.origin, fmt.Sprintf(`,"daily_max":"%d"`, 2*price), e.chain.Seller.Address, rotated))); err != nil {
		t.Fatal(err)
	}
	e.useAlt.Store(false)
	if r := e.fetch(t, "rot-1", e.paidRequest()); r.Status != http.StatusOK {
		t.Fatalf("payment 1: %d %s", r.Status, r.Body)
	}
	e.useAlt.Store(true)
	if r := e.fetch(t, "rot-2", e.paidRequest()); r.Status != http.StatusOK {
		t.Fatalf("payment 2 (rotated payTo): %d %s", r.Status, r.Body)
	}
	for i, alt := range []bool{false, true} {
		e.useAlt.Store(alt)
		r := e.fetch(t, fmt.Sprintf("rot-%d", 3+i), e.paidRequest())
		requireStatus(t, r, http.StatusForbidden, gateway.CodePolicyDenied)
		if b := decode(t, r); b.Reason != string(policy.ReasonOriginDailyLimit) {
			t.Fatalf("payment %d: reason %q", 3+i, b.Reason)
		}
	}
	if balance(t, e.chain, rotated).Int64() != price || e.paidHits.Load() != 2 {
		t.Fatalf("rotated payTo got %s, paid %d", balance(t, e.chain, rotated), e.paidHits.Load())
	}
	code, sum := e.agentBudget(t, e.apiKey)
	if code != http.StatusOK || len(sum.Counterparties) != 1 || sum.Counterparties[0].Held != fmt.Sprint(2*price) ||
		*sum.Counterparties[0].Available != "0" {
		t.Fatalf("budget = %d %+v", code, sum)
	}
	e.requireProjectionMatchesLedger(t)
}

func mustJSON(t *testing.T, r policy.Rules) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// DoD (I2): 100 concurrent fetches, distinct keys, against a daily limit of
// five payments: exactly five are paid onchain, 95 are policy_denied, and the
// budget never exceeds the limit.
func TestGatewayConcurrentFetchesRespectDailyLimit(t *testing.T) {
	const n, allowed = 100, 5
	e := newGateway(t, gwOptions{rules: func(e *gwEnv) policy.Rules {
		return rulesJSON(price, allowed*price, "", e.origin, "", e.chain.Seller.Address)
	}})
	sellerBefore := balance(t, e.chain, e.chain.Seller.Address)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		status = map[string]int{}
		start  = make(chan struct{})
	)
	for i := range n {
		wg.Go(func() { // t.Fatal is not allowed here: fetch and this use t.Error
			<-start
			r := e.fetch(t, fmt.Sprintf("burst-%d", i), e.paidRequest())
			key := fmt.Sprint(r.Status)
			if r.Status == http.StatusForbidden {
				var b approvalBody
				if err := json.Unmarshal(r.Body, &b); err != nil {
					t.Errorf("body %s: %v", r.Body, err)
				}
				key += " " + b.Reason
			}
			mu.Lock()
			status[key]++
			mu.Unlock()
		})
	}
	close(start)
	wg.Wait()
	if status["200"] != allowed || status["403 "+string(policy.ReasonDailyLimit)] != n-allowed {
		t.Fatalf("statuses = %v", status)
	}
	if e.paidHits.Load() != allowed {
		t.Fatalf("seller saw %d paid requests", e.paidHits.Load())
	}
	wantDelta(t, "seller", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), allowed*price)
	b := e.requireProjectionMatchesLedger(t)
	if b.Held.Int64() != allowed*price || b.Limit.Int64() != allowed*price {
		t.Fatalf("budget = %+v", b)
	}
	e.requireLedgerMatchesChain(t)

	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != allowed {
		t.Fatalf("tick: %+v", st)
	}
	if b := e.requireProjectionMatchesLedger(t); b.Spent.Int64() != allowed*price || b.Held.Sign() != 0 {
		t.Fatalf("after settlement = %+v", b)
	}
	if available, _ := e.requireLedgerMatchesChain(t); available.Int64() != testchain.DefaultAgentFunds-allowed*price {
		t.Fatalf("available = %s", available)
	}
}

// GET /v1/budget is the agent's own view of today's limits and usage
// (without the mandate threshold); an unknown key gets 401.
func TestGatewayBudgetEndpoint(t *testing.T) {
	e := newGateway(t, gwOptions{rules: func(e *gwEnv) policy.Rules {
		return rulesJSON(price, 3*price, fmt.Sprint(2*price), e.origin, "", e.chain.Seller.Address)
	}})
	r := e.fetch(t, "a", e.paidRequest())
	if r.Status != http.StatusOK {
		t.Fatalf("pay: %d %s", r.Status, r.Body)
	}
	id, _ := uuid.Parse(r.Header.Get(gateway.HeaderIntentID))
	in, err := intents.Get(t.Context(), e.pool, id)
	if err != nil || in.PeriodStart == nil {
		t.Fatalf("intent = %+v, %v", in, err)
	}
	code, sum := e.agentBudget(t, e.apiKey)
	if code == http.StatusOK && sum.PeriodStart != in.PeriodStart.Format(time.DateOnly) {
		t.Skipf("UTC midnight passed between the payment (%s) and the budget read (%s)", in.PeriodStart.Format(time.DateOnly), sum.PeriodStart)
	}
	if code != http.StatusOK || sum.AgentID != e.agent.ID || *sum.PolicyVersion != 1 || *sum.DailyMax != fmt.Sprint(3*price) ||
		sum.Held != fmt.Sprint(price) || *sum.Available != fmt.Sprint(2*price) || *sum.PerPaymentMax != fmt.Sprint(price) ||
		sum.MandateThreshold != nil || len(sum.Counterparties) != 1 || sum.Counterparties[0].Origin != e.origin {
		t.Fatalf("budget = %d %+v", code, sum)
	}
	if code, _ := e.agentBudget(t, "sgk_unknownunknownunknown"); code != http.StatusUnauthorized {
		t.Fatalf("unknown key = %d", code)
	}
}

// Fail closed: an agent without a policy cannot pay; nothing is held or sent.
func TestGatewayAgentWithoutPolicyIsDenied(t *testing.T) {
	e := newGateway(t, gwOptions{noPolicy: true})
	r := e.fetch(t, "k", e.paidRequest())
	requireStatus(t, r, http.StatusForbidden, gateway.CodePolicyDenied)
	if b := decode(t, r); b.Reason != string(policy.ReasonNoPolicy) {
		t.Fatalf("reason = %q", b.Reason)
	}
	if ni, na, nh := e.counts(t); ni+na+nh != 0 || e.paidHits.Load() != 0 {
		t.Fatalf("%d intents, %d nonces, %d holds, %d paid", ni, na, nh, e.paidHits.Load())
	}
	if code, sum := e.agentBudget(t, e.apiKey); code != http.StatusOK || sum.PolicyVersion != nil || sum.DailyMax != nil {
		t.Fatalf("budget without policy = %d %+v", code, sum)
	}
	// Once an operator puts a policy, the same key pays (the denial was not
	// stored).
	if _, err := e.admin.PutPolicy(t.Context(), e.agent.ID, mustJSON(t, pgtest.OpenRules(e.origin, e.chain.Seller.Address))); err != nil {
		t.Fatal(err)
	}
	if r := e.fetch(t, "k", e.paidRequest()); r.Status != http.StatusOK {
		t.Fatalf("after policy: %d %s", r.Status, r.Body)
	}
}
