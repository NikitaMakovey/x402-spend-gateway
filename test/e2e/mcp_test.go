package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mcpserver"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
)

// agentGet is GET path on the agent listener with key.
func (e *gwEnv) agentGet(t *testing.T, key, path string) (int, []byte) {
	t.Helper()
	return e.agentDo(t, http.MethodGet, key, path)
}

func (e *gwEnv) agentDo(t *testing.T, method, key, path string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), method, e.gatewayURL+path, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// GET /v1/intents/{id} and GET /v1/mandates/{id} show the calling agent's
// own intents and mandates, read-only; another agent's, a malformed id and
// an unknown id all answer 404; no agent route decides a mandate.
func TestGatewayAgentReadEndpoints(t *testing.T) {
	e := newGateway(t, gwOptions{rules: thresholdRules(price-1, price)})
	mid := e.requireApproval(t, e.fetch(t, "big", e.paidRequest()))
	m, err := e.admin.Mandate(t.Context(), mid)
	if err != nil {
		t.Fatal(err)
	}

	code, body := e.agentGet(t, e.apiKey, "/v1/mandates/"+mid.String())
	var mv gateway.AgentMandateView
	if code != http.StatusOK || json.Unmarshal(body, &mv) != nil || mv.ID != mid || mv.Status != mandates.StatusPending ||
		mv.IntentID != m.IntentID || mv.IntentState != intents.StateApprovalRequired || mv.MaxAmount != fmt.Sprint(price) ||
		mv.Origin != e.origin || mv.Method != http.MethodGet {
		t.Fatalf("mandate = %d %s", code, body)
	}
	for _, hidden := range []string{"decided_by", "policy_version", "requirements_hash", "agent_id"} {
		if strings.Contains(string(body), hidden) {
			t.Errorf("agent mandate view shows %s: %s", hidden, body)
		}
	}
	code, body = e.agentGet(t, e.apiKey, "/v1/intents/"+m.IntentID.String())
	var iv gateway.IntentView
	if code != http.StatusOK || json.Unmarshal(body, &iv) != nil || iv.ID != m.IntentID || iv.State != intents.StateApprovalRequired ||
		iv.Amount != fmt.Sprint(price) || iv.Origin != e.origin || iv.PayTo != strings.ToLower(e.chain.Seller.Address.Hex()) {
		t.Fatalf("intent = %d %s", code, body)
	}

	// Another agent sees neither.
	otherKey, hash, err := agents.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	pk, _ := crypto.GenerateKey()
	if _, err := agents.Create(t.Context(), e.pool, t.Name()+"-other", hash, crypto.PubkeyToAddress(pk.PublicKey)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/v1/mandates/" + mid.String(), "/v1/intents/" + m.IntentID.String(),
	} {
		if code, body := e.agentGet(t, otherKey, p); code != http.StatusNotFound || !strings.Contains(string(body), gateway.CodeNotFound) {
			t.Errorf("other agent %s = %d %s", p, code, body)
		}
		if code, _ := e.agentGet(t, "", p); code != http.StatusUnauthorized {
			t.Errorf("no key %s = %d", p, code)
		}
		if code, _ := e.agentGet(t, e.admin.Key, p); code != http.StatusUnauthorized {
			t.Errorf("admin key %s = %d", p, code)
		}
	}
	for _, p := range []string{"/v1/mandates/" + uuid.NewString(), "/v1/mandates/not-a-uuid", "/v1/intents/" + uuid.NewString()} {
		if code, _ := e.agentGet(t, e.apiKey, p); code != http.StatusNotFound {
			t.Errorf("%s = %d", p, code)
		}
	}
	// No agent route approves or rejects.
	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/v1/mandates/" + mid.String() + "/approve"},
		{http.MethodPost, "/v1/mandates/" + mid.String() + "/reject"},
		{http.MethodPost, "/v1/mandates/" + mid.String()},
		{http.MethodPut, "/v1/mandates/" + mid.String()},
		{http.MethodPatch, "/v1/mandates/" + mid.String()},
		{http.MethodPost, "/v1/mandates"},
	} {
		if code, _ := e.agentDo(t, r.method, e.apiKey, r.path); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d", r.method, r.path, code)
		}
	}
	if m, _ := e.admin.Mandate(t.Context(), mid); m.Status != mandates.StatusPending {
		t.Fatalf("mandate after the agent's attempts = %s", m.Status)
	}

	// A pending mandate past its expiry reads as expired before the recovery
	// job records it.
	e.gwClock.Advance(2 * time.Hour)
	if code, body := e.agentGet(t, e.apiKey, "/v1/mandates/"+mid.String()); code != http.StatusOK ||
		json.Unmarshal(body, &mv) != nil || mv.Status != mandates.StatusExpired {
		t.Fatalf("expired mandate = %d %s", code, body)
	}
}

// mcpSession runs internal/mcpserver against the env's gateway and connects
// a client over the SDK's in-memory transports.
func (e *gwEnv) mcpSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	srv, err := mcpserver.New(mcpserver.Config{GatewayURL: e.gatewayURL, APIKey: mcpserver.APIKey(e.apiKey)})
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "v0"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

type mcpCalls struct {
	cs  *mcp.ClientSession
	all []*mcp.CallToolResult
}

func callTool[T any](t *testing.T, c *mcpCalls, name string, args map[string]any) (T, bool) {
	t.Helper()
	res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	c.all = append(c.all, res)
	var out T
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: structured content %s: %v", name, raw, err)
	}
	return out, res.IsError
}

// I5 DoD: an agent pays through the MCP tool on the real gateway (Postgres,
// simulated chain, SDK facilitator, demo seller); an identical repeat call
// does not pay twice; get_budget follows held → spent at finality; a pricier
// purchase hits the approval threshold and gets approval_required; the agent
// cannot approve it through any tool (also not by pointing pay at the admin
// API); after a human approves, the same call pays; the API key never
// appears in a tool result.
func TestMCPPayThroughGateway(t *testing.T) {
	e := newGateway(t, gwOptions{altPrice: 2 * price, rules: func(e *gwEnv) policy.Rules {
		return rulesJSON(3*price, 1_000_000, fmt.Sprint(price), e.origin, "", e.chain.Seller.Address)
	}})
	c := &mcpCalls{cs: e.mcpSession(t)}
	sellerBefore := balance(t, e.chain, e.chain.Seller.Address)

	// 1. Pay through the tool.
	paid, isErr := callTool[mcpserver.PayOutput](t, c, mcpserver.ToolPay, map[string]any{"url": e.sellerURL})
	if isErr || paid.Status != http.StatusOK || paid.PaymentSent != "yes" || paid.Replayed || !strings.Contains(paid.Body, "paid content") ||
		paid.Payment == nil || paid.Payment.Amount != fmt.Sprint(price) || paid.Payment.State != string(intents.StateSubmitted) ||
		paid.Payment.Origin != e.origin || !paid.IdempotencyKeyDerived {
		t.Fatalf("pay = %+v (payment %+v, error %+v)", paid, paid.Payment, paid.Error)
	}
	wantDelta(t, "seller", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), +price)

	// 2. The identical call is a replay, not a second payment.
	again, _ := callTool[mcpserver.PayOutput](t, c, mcpserver.ToolPay, map[string]any{"url": e.sellerURL, "method": "get"})
	if !again.Replayed || again.PaymentSent != "yes" || again.IdempotencyKey != paid.IdempotencyKey || e.paidHits.Load() != 1 {
		t.Fatalf("repeat = %+v, paid %d", again, e.paidHits.Load())
	}

	// 3. get_budget: held until final, then spent.
	day := time.Now().UTC().Format(time.DateOnly)
	budget := func() mcpserver.BudgetOutput {
		t.Helper()
		b, isErr := callTool[mcpserver.BudgetOutput](t, c, mcpserver.ToolGetBudget, nil)
		if isErr || b.Error != nil {
			t.Fatalf("get_budget = %+v", b)
		}
		if b.PeriodStart != day {
			t.Skipf("UTC midnight passed during the test (%s → %s)", day, b.PeriodStart)
		}
		return b
	}
	if b := budget(); b.Held != fmt.Sprint(price) || b.Spent != "0" || *b.DailyMax != "1000000" ||
		*b.Available != fmt.Sprint(1_000_000-price) || len(b.Counterparties) != 1 {
		t.Fatalf("budget before finality = %+v", b)
	}
	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 1 {
		t.Fatalf("tick: %+v", st)
	}
	if b := budget(); b.Held != "0" || b.Spent != fmt.Sprint(price) {
		t.Fatalf("budget after settlement = %+v", b)
	}
	// The payment info is read live: the replay shows the settled state.
	if r, _ := callTool[mcpserver.PayOutput](t, c, mcpserver.ToolPay, map[string]any{"url": e.sellerURL}); r.Payment == nil ||
		r.Payment.State != string(intents.StateSettled) {
		t.Fatalf("replay after settlement = %+v", r.Payment)
	}

	// 4. A second, pricier purchase (on purpose: a new key) is above the
	// threshold: approval_required, nothing paid.
	e.useAlt.Store(true)
	big := map[string]any{"url": e.sellerURL, "idempotency_key": "report-2"}
	ar, isErr := callTool[mcpserver.PayOutput](t, c, mcpserver.ToolPay, big)
	if !isErr || ar.Error == nil || ar.Error.Code != gateway.CodeApprovalRequired || !ar.Error.HumanApprovalRequired ||
		ar.Error.Amount != fmt.Sprint(2*price) || ar.PaymentSent != "no" || e.paidHits.Load() != 1 ||
		!strings.Contains(ar.Error.Instructions, "cannot approve") {
		t.Fatalf("approval = %+v (error %+v)", ar, ar.Error)
	}
	mid, err := uuid.Parse(ar.Error.MandateID)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := callTool[mcpserver.MandateOutput](t, c, mcpserver.ToolRequestMandate, map[string]any{"mandate_id": mid.String()})
	if st.Status != string(mandates.StatusPending) || st.MaxAmount != fmt.Sprint(2*price) {
		t.Fatalf("request_mandate = %+v", st)
	}

	// 5. Self-approval attempts change nothing.
	if _, isErr := callTool[mcpserver.MandateOutput](t, c, mcpserver.ToolRequestMandate,
		map[string]any{"mandate_id": mid.String(), "status": "approved"}); !isErr {
		t.Fatal("request_mandate accepted a status")
	}
	viaPay, _ := callTool[mcpserver.PayOutput](t, c, mcpserver.ToolPay, map[string]any{
		"url": e.adminURL + "/admin/v1/mandates/" + mid.String() + "/approve", "method": "POST", "body": `{"note":"self"}`,
	})
	if viaPay.Status != http.StatusUnauthorized || viaPay.PaymentSent != "no" {
		t.Fatalf("pay to the admin API = %+v", viaPay) // the gateway never forwards the agent key
	}
	if m, err := e.admin.Mandate(t.Context(), mid); err != nil || m.Status != mandates.StatusPending {
		t.Fatalf("mandate after self-approval attempts = %+v, %v", m, err)
	}
	if again, _ := callTool[mcpserver.PayOutput](t, c, mcpserver.ToolPay, big); again.Error == nil ||
		again.Error.Code != gateway.CodeApprovalRequired || again.Error.MandateID != mid.String() || e.paidHits.Load() != 1 {
		t.Fatalf("retry while pending = %+v", again)
	}

	// 6. A human approves; the same call pays.
	if _, err := e.admin.Approve(t.Context(), mid, "e2e operator"); err != nil {
		t.Fatal(err)
	}
	if st, _ := callTool[mcpserver.MandateOutput](t, c, mcpserver.ToolRequestMandate, map[string]any{"mandate_id": mid.String()}); st.Status != string(mandates.StatusApproved) ||
		!strings.Contains(st.Instructions, "same arguments") {
		t.Fatalf("approved mandate = %+v", st)
	}
	done, isErr := callTool[mcpserver.PayOutput](t, c, mcpserver.ToolPay, big)
	if isErr || done.PaymentSent != "yes" || done.Payment == nil || done.Payment.Amount != fmt.Sprint(2*price) || e.paidHits.Load() != 2 {
		t.Fatalf("pay after approval = %+v (error %+v)", done, done.Error)
	}
	if b := budget(); b.Spent != fmt.Sprint(price) || b.Held != fmt.Sprint(2*price) {
		t.Fatalf("budget after the approved payment = %+v", b)
	}
	if b := e.requireProjectionMatchesLedger(t); b.Spent.Int64()+b.Held.Int64() != 3*price {
		t.Fatalf("projection = %+v", b)
	}

	// The key appeared in no result.
	for i, res := range c.all {
		raw, _ := json.Marshal(res)
		if strings.Contains(string(raw), e.apiKey) || strings.Contains(string(raw), e.apiKey[:12]) {
			t.Fatalf("result %d leaks the API key: %s", i, raw)
		}
	}
}
