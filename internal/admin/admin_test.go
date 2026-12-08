package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/admin"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

type env struct {
	srv      *httptest.Server
	client   *admin.Client
	adminKey string
	wallet   common.Address
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := pgtest.Pool(t)
	wallet := pgtest.RandomAddress()
	srv, err := admin.New(admin.Config{
		DB: pool, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultWallet: wallet,
		CanSign: func(a common.Address) bool { return a != common.HexToAddress("0xdead") },
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	_, key, err := admin.CreateKey(context.Background(), pool, "ops-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	return &env{srv: hs, client: &admin.Client{BaseURL: hs.URL, Key: key}, adminKey: key, wallet: wallet}
}

func (e *env) raw(t *testing.T, method, path, key string, body string) (int, string) {
	t.Helper()
	if key == "" {
		return e.rawHeader(t, method, path, "", "", body)
	}
	return e.rawHeader(t, method, path, "Authorization", "Bearer "+key, body)
}

// rawHeader sends one request with an optional header (name "" for none).
func (e *env) rawHeader(t *testing.T, method, path, name, value, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), method, e.srv.URL+path, strings.NewReader(body))
	if name != "" {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func apiErr(t *testing.T, err error) *admin.APIError {
	t.Helper()
	var e *admin.APIError
	if !errors.As(err, &e) {
		t.Fatalf("err = %v, want *admin.APIError", err)
	}
	return e
}

const rules = `{"per_payment_max":"100","daily_max":"1000","mandate_threshold":"50",
	"origins":[{"origin":"https://seller.example","pay_to":["0x00000000000000000000000000000000000000a1"]}]}`

// I9: an agent key never works on the admin API (403), on any route,
// including changing its own policy, whether it comes as a bearer token or
// in the agent API's X-Agent-Key header; no or unknown keys get 401, and an
// admin key outside Authorization does not authenticate.
func TestAgentKeyIsForbidden(t *testing.T) {
	e := newEnv(t)
	created, err := e.client.CreateAgent(t.Context(), "bot", "")
	if err != nil {
		t.Fatal(err)
	}
	agentKey, self := created.APIKey, created.Agent.ID.String()
	mid := uuid.NewString()
	routes := []struct{ method, path, body string }{
		{"POST", "/admin/v1/agents", `{"name":"evil"}`},
		{"POST", "/admin/v1/agents/" + self + "/rotate-key", ""},
		{"GET", "/admin/v1/agents/" + self + "/policy", ""},
		{"PUT", "/admin/v1/agents/" + self + "/policy", rules},
		{"GET", "/admin/v1/agents/" + self + "/policies", ""},
		{"GET", "/admin/v1/agents/" + self + "/budget", ""},
		{"GET", "/admin/v1/mandates", ""},
		{"GET", "/admin/v1/mandates/" + mid, ""},
		{"POST", "/admin/v1/mandates/" + mid + "/approve", "{}"},
		{"POST", "/admin/v1/mandates/" + mid + "/reject", "{}"},
	}
	for _, r := range routes {
		if code, body := e.raw(t, r.method, r.path, agentKey, r.body); code != http.StatusForbidden || !strings.Contains(body, `"forbidden"`) {
			t.Errorf("agent key %s %s = %d %s, want 403", r.method, r.path, code, body)
		}
		if code, body := e.rawHeader(t, r.method, r.path, "X-Agent-Key", agentKey, r.body); code != http.StatusForbidden || !strings.Contains(body, `"forbidden"`) {
			t.Errorf("agent key in X-Agent-Key %s %s = %d %s, want 403", r.method, r.path, code, body)
		}
		if code, _ := e.rawHeader(t, r.method, r.path, "X-Agent-Key", e.adminKey, r.body); code != http.StatusUnauthorized {
			t.Errorf("admin key in X-Agent-Key %s %s = %d, want 401", r.method, r.path, code)
		}
		for _, key := range []string{"", "sga_unknown", "garbage"} {
			if code, _ := e.raw(t, r.method, r.path, key, r.body); code != http.StatusUnauthorized {
				t.Errorf("key %q %s %s = %d, want 401", key, r.method, r.path, code)
			}
		}
	}
	// The agent's attempt changed nothing.
	if _, err := e.client.Policy(t.Context(), created.Agent.ID); apiErr(t, err).Status != http.StatusNotFound {
		t.Fatalf("policy after agent attempt: %v", err)
	}
}

// A leaked admin key can be revoked (spendgate admin-key-revoke): it gets
// 401 at once, cannot be un-revoked, and the operator's name can be given to
// a new key (rotation). Two unrevoked keys cannot share a name.
func TestAdminKeyRevokeAndRotate(t *testing.T) {
	e := newEnv(t)
	pool := pgtest.Pool(t)
	ctx := t.Context()
	name := "temp-" + uuid.NewString()
	k, key, err := admin.CreateKey(ctx, pool, name)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := e.raw(t, "GET", "/admin/v1/mandates", key, ""); code != http.StatusOK {
		t.Fatalf("fresh key = %d", code)
	}
	if _, _, err := admin.CreateKey(ctx, pool, name); !errors.Is(err, admin.ErrKeyDuplicate) {
		t.Fatalf("second unrevoked key with the same name: %v", err)
	}
	if err := admin.RevokeKey(ctx, pool, name); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.raw(t, "GET", "/admin/v1/mandates", key, ""); code != http.StatusUnauthorized {
		t.Fatalf("revoked key = %d", code)
	}
	if err := admin.RevokeKey(ctx, pool, name); !errors.Is(err, admin.ErrKeyNotFound) {
		t.Fatalf("revoking twice: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE admin_keys SET revoked_at = NULL WHERE id = $1`, k.ID); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
		t.Fatalf("un-revoking a key: %v", err)
	}
	// Rotation: a new key under the same name works, the old one does not.
	k2, key2, err := admin.CreateKey(ctx, pool, name)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := e.raw(t, "GET", "/admin/v1/mandates", key2, ""); code != http.StatusOK {
		t.Fatalf("rotated key = %d", code)
	}
	keys, err := admin.ListKeys(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	var seen int
	for _, lk := range keys {
		switch lk.ID {
		case k.ID:
			seen++
			if lk.RevokedAt == nil || lk.Name != name {
				t.Errorf("revoked key listed as %+v", lk)
			}
		case k2.ID:
			seen++
			if lk.RevokedAt != nil || lk.Name != name {
				t.Errorf("new key listed as %+v", lk)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("ListKeys = %+v", keys)
	}
}

func TestAgentsAndPolicies(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	created, err := e.client.CreateAgent(ctx, "bot", "")
	if err != nil {
		t.Fatal(err)
	}
	if created.Agent.Wallet != e.wallet.Hex() || !strings.HasPrefix(created.APIKey, agents.APIKeyPrefix) {
		t.Fatalf("created = %+v", created)
	}
	if _, err := e.client.CreateAgent(ctx, "twin", ""); apiErr(t, err).Status != http.StatusConflict {
		t.Fatalf("same wallet twice: %v", err)
	}
	if _, err := e.client.CreateAgent(ctx, "x", "0xdead"); apiErr(t, err).Status != http.StatusBadRequest {
		t.Fatalf("wallet without key: %v", err)
	}
	if _, err := e.client.CreateAgent(ctx, " ", ""); apiErr(t, err).Status != http.StatusBadRequest {
		t.Fatalf("empty name: %v", err)
	}

	pool := pgtest.Pool(t)
	rotated, err := e.client.RotateKey(ctx, created.Agent.ID)
	if err != nil || rotated.APIKey == created.APIKey {
		t.Fatalf("rotate = %+v, %v", rotated, err)
	}
	if _, err := agents.ByAPIKeyHash(ctx, pool, agents.HashAPIKey(created.APIKey)); !errors.Is(err, agents.ErrNotFound) {
		t.Fatalf("old key still resolves: %v", err)
	}
	if a, err := agents.ByAPIKeyHash(ctx, pool, agents.HashAPIKey(rotated.APIKey)); err != nil || a.ID != created.Agent.ID {
		t.Fatalf("new key: %+v, %v", a, err)
	}

	id := created.Agent.ID
	for _, bad := range []string{`{"daily_max":"1"}`, `{"per_payment_max":"1","daily_max":"1","origins":[],"typo":1}`, `not json`} {
		if _, err := e.client.PutPolicy(ctx, id, json.RawMessage(bad)); apiErr(t, err).Code != admin.CodeInvalidPolicy {
			t.Errorf("invalid policy %s: %v", bad, err)
		}
	}
	v1, err := e.client.PutPolicy(ctx, id, json.RawMessage(rules))
	if err != nil || v1.Version != 1 || !v1.Active || !strings.HasPrefix(v1.CreatedBy, "ops-") {
		t.Fatalf("put = %+v, %v", v1, err)
	}
	v2, err := e.client.PutPolicy(ctx, id, json.RawMessage(strings.Replace(rules, `"1000"`, `"2000"`, 1)))
	if err != nil || v2.Version != 2 {
		t.Fatalf("put v2 = %+v, %v", v2, err)
	}
	got, err := e.client.Policy(ctx, id)
	if err != nil || got.Version != 2 || got.Rules.DailyMax.String() != "2000" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	hist, err := e.client.PolicyHistory(ctx, id)
	if err != nil || len(hist) != 2 || hist[0].Version != 2 || !hist[0].Active || hist[1].Version != 1 || hist[1].Active ||
		hist[1].Rules.DailyMax.String() != "1000" {
		t.Fatalf("history = %+v, %v", hist, err)
	}
	if hist, err := e.client.PolicyHistory(ctx, pgtest.NewAgent(t, pgtest.Pool(t)).ID); err != nil || len(hist) != 0 {
		t.Fatalf("history without a policy = %+v, %v", hist, err)
	}
	sum, err := e.client.Budget(ctx, id, time.Time{})
	if err != nil || *sum.DailyMax != "2000" || *sum.Available != "2000" || *sum.MandateThreshold != "50" {
		t.Fatalf("budget = %+v, %v", sum, err)
	}
	if _, err := e.client.Budget(ctx, uuid.New(), time.Time{}); apiErr(t, err).Status != http.StatusNotFound {
		t.Fatalf("unknown agent: %v", err)
	}
	if code, _ := e.raw(t, "GET", "/admin/v1/agents/"+id.String()+"/budget?date=yesterday", e.adminKey, ""); code != http.StatusBadRequest {
		t.Fatalf("bad date = %d", code)
	}
	if code, _ := e.raw(t, "GET", "/admin/v1/agents/not-a-uuid/policy", e.adminKey, ""); code != http.StatusBadRequest {
		t.Fatalf("bad id = %d", code)
	}
	if code, _ := e.raw(t, "PUT", "/admin/v1/agents/"+uuid.NewString()+"/policy", e.adminKey, rules); code != http.StatusNotFound {
		t.Fatalf("policy for unknown agent = %d", code)
	}
}

func TestMandateDecisions(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	pool := pgtest.Pool(t)
	agent := pgtest.NewAgent(t, pool)
	pending := func(ttl time.Duration) mandates.Mandate {
		var m mandates.Mandate
		tm := mandates.Terms{Scheme: "exact", Network: "eip155:1337", Asset: pgtest.RandomAddress(), PayTo: pgtest.RandomAddress(),
			Amount: big.NewInt(500), Origin: "https://seller.example", ResourceURL: "https://seller.example/x",
			Method: "POST", RequestHash: [32]byte{1, 2, 3}}
		err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
			in, err := intents.Create(ctx, tx, intents.New{AgentID: agent.ID, ResourceURL: tm.ResourceURL, Origin: tm.Origin,
				Scheme: "exact", Network: tm.Network, Asset: tm.Asset, PayTo: tm.PayTo, Amount: tm.Amount})
			if err != nil {
				return err
			}
			if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateApprovalRequired); err != nil {
				return err
			}
			m, err = mandates.Create(ctx, tx, mandates.New{AgentID: agent.ID, IntentID: in.ID, Terms: tm, BodyPreview: `{"q":1}`,
				PolicyVersion: 1, ExpiresAt: time.Now().Add(ttl)})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	a, r, x := pending(time.Hour), pending(time.Hour), pending(time.Millisecond)
	time.Sleep(5 * time.Millisecond)

	list, err := e.client.Mandates(ctx, "pending", agent.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("list = %d, %v", len(list), err)
	}
	approved, err := e.client.Approve(ctx, a.ID, "looks right")
	if err != nil || approved.Status != mandates.StatusApproved || approved.Note != "looks right" || !strings.HasPrefix(approved.DecidedBy, "ops-") {
		t.Fatalf("approve = %+v, %v", approved, err)
	}
	if _, err := e.client.Approve(ctx, a.ID, ""); apiErr(t, err).Code != admin.CodeMandateNotPending {
		t.Fatalf("approve twice: %v", err)
	}
	rejected, err := e.client.Reject(ctx, r.ID, "")
	if err != nil || rejected.Status != mandates.StatusRejected {
		t.Fatalf("reject = %+v, %v", rejected, err)
	}
	if in, _ := intents.Get(ctx, pool, r.IntentID); in.State != intents.StateFailed {
		t.Fatalf("rejected intent = %s", in.State)
	}
	if _, err := e.client.Approve(ctx, x.ID, ""); apiErr(t, err).Code != admin.CodeMandateExpired {
		t.Fatalf("approve expired: %v", err)
	}
	if _, err := e.client.Approve(ctx, uuid.New(), ""); apiErr(t, err).Status != http.StatusNotFound {
		t.Fatalf("approve unknown: %v", err)
	}
	got, err := e.client.Mandate(ctx, a.ID)
	if err != nil || got.RequirementsHash != "0x"+common.Bytes2Hex(a.RequirementsHash[:]) || got.MaxAmount != "500" ||
		got.Method != "POST" || got.RequestHash != "0x"+common.Bytes2Hex(a.RequestHash[:]) || got.BodyPreview != `{"q":1}` {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if code, _ := e.raw(t, "GET", "/admin/v1/mandates?status=bogus", e.adminKey, ""); code != http.StatusBadRequest {
		t.Fatalf("bad status filter = %d", code)
	}
	if code, body := e.raw(t, "POST", "/admin/v1/mandates/"+a.ID.String()+"/approve", e.adminKey, `{"note":1}`); code != http.StatusBadRequest {
		t.Fatalf("bad body = %d %s", code, body)
	}
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(got)
	if !strings.Contains(buf.String(), `"resource_url":"https://seller.example/x"`) {
		t.Fatalf("view = %s", buf.String())
	}
}
