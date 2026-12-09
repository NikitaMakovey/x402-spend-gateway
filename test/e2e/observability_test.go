package e2e

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// TestGatewayObservability: a paid fetch produces one trace with the payment
// steps and the database queries, nothing secret in any span name, status,
// attribute, event or link (API key and its hash, the seller URL's query,
// PAYMENT-SIGNATURE and the raw signature inside it, PAYMENT-RESPONSE), no trace context
// sent to the seller; the admin listener serves the metrics, the agent
// listener does not, and no metric names the agent.
func TestGatewayObservability(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := telemetry.NewTracerProvider(nil, rec)
	// The only test in this binary that installs a provider: the pool's
	// otelpgx tracer (created before the test) delegates to the first one.
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(noop.NewTracerProvider())
	})

	var (
		mu         sync.Mutex
		sellerSaw  []http.Header
		paymentSig string
	)
	e := newGateway(t, gwOptions{sellerWrap: func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			sellerSaw = append(sellerSaw, r.Header.Clone())
			if v := r.Header.Get(gateway.HeaderPaymentSignature); v != "" {
				paymentSig = v
			}
			mu.Unlock()
			h.ServeHTTP(w, r)
		})
	}})
	paymentsBefore := counterValue(t, e, `spendgate_payments_total{result="submitted",scheme="exact"}`)

	const querySecret = "s3cr3t-seller-token"
	res := e.fetch(t, "obs-1", gateway.FetchRequest{URL: e.sellerURL + "?seller_token=" + querySecret})
	if res.Status != http.StatusOK {
		t.Fatalf("paid fetch: %d %s", res.Status, res.Body)
	}
	paymentResponse := res.Header.Get(gateway.HeaderPaymentResponse)

	// Traces.
	spans := rec.Ended()
	var root sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.SpanKind() == trace.SpanKindServer && s.Name() == "POST /v1/fetch" {
			root = s
		}
	}
	if root == nil {
		t.Fatalf("no server span for POST /v1/fetch among %d spans", len(spans))
	}
	names := map[string]int{}
	for _, s := range spans {
		if s.SpanContext().TraceID() == root.SpanContext().TraceID() {
			names[s.Name()]++
		}
	}
	for name, want := range map[string]int{
		"gateway.reserve": 1, "budgets.lock": 1, "policy.evaluate": 1, "ledger.hold": 1,
		"signer.sign_intent": 1, "gateway.send": 2, "egress GET": 2, "gateway.record_submission": 1,
	} {
		if names[name] != want {
			t.Errorf("trace has %d %q spans, want %d (all: %v)", names[name], name, want, names)
		}
	}
	var dbSpans int
	for _, s := range spans {
		if s.SpanContext().TraceID() == root.SpanContext().TraceID() && attrOf(s, "db.system.name") == "postgresql" {
			dbSpans++
		}
	}
	if dbSpans == 0 {
		t.Error("no otelpgx spans in the request's trace")
	}
	mu.Lock()
	keyHash := agents.HashAPIKey(e.apiKey)
	secrets := []string{e.apiKey, querySecret, paymentSig, paymentResponse,
		hex.EncodeToString(keyHash[:]), base64.StdEncoding.EncodeToString(keyHash[:])}
	// The raw signature inside PAYMENT-SIGNATURE (hex, with and without 0x):
	// the base64 header alone would miss it logged in decoded form.
	sigHex := payloadSignature(t, paymentSig)
	secrets = append(secrets, sigHex, strings.TrimPrefix(sigHex, "0x"))
	for _, h := range sellerSaw {
		for _, k := range []string{"Traceparent", "Tracestate", "Baggage"} {
			if h.Get(k) != "" {
				t.Errorf("the seller received %s", k)
			}
		}
	}
	mu.Unlock()
	if paymentSig == "" || paymentResponse == "" {
		t.Fatal("no payment headers to check")
	}
	for _, s := range spans {
		check := func(where, v string) {
			for _, secret := range secrets {
				if strings.Contains(strings.ToLower(v), strings.ToLower(secret)) {
					t.Errorf("span %q %s carries a secret", s.Name(), where)
				}
			}
		}
		check("name", s.Name())
		check("status description", s.Status().Description)
		for _, kv := range s.Attributes() {
			check("attribute "+string(kv.Key), kv.Value.String())
		}
		for _, ev := range s.Events() {
			check("event name", ev.Name)
			for _, kv := range ev.Attributes {
				check("event "+ev.Name+" attribute "+string(kv.Key), kv.Value.String())
			}
		}
		for _, l := range s.Links() {
			for _, kv := range l.Attributes {
				check("link attribute "+string(kv.Key), kv.Value.String())
			}
		}
	}

	// Metrics: admin listener only, low cardinality.
	body := scrape(t, e.adminURL+"/metrics", http.StatusOK)
	for _, want := range []string{
		`spendgate_intents{state="submitted"}`,
		`spendgate_ledger_transactions_total{kind="hold"}`,
		`spendgate_fetch_outcomes_total{outcome="ok"}`,
		`spendgate_http_request_duration_seconds_bucket{code="200",listener="agent",route="POST /v1/fetch",le="+Inf"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
	if got := counterValue(t, e, `spendgate_payments_total{result="submitted",scheme="exact"}`); got != paymentsBefore+1 {
		t.Errorf("payments_total went from %v to %v, want +1", paymentsBefore, got)
	}
	for _, leak := range []string{e.agent.ID.String(), e.origin, strings.ToLower(e.chain.Agent.Address.Hex())} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(leak)) {
			t.Errorf("/metrics names %q (agent, origin or wallet)", leak)
		}
	}
	scrape(t, e.gatewayURL+"/metrics", http.StatusNotFound)
}

// payloadSignature returns the EIP-3009 signature inside a PAYMENT-SIGNATURE
// header (base64 JSON, payload.signature).
func payloadSignature(t *testing.T, header string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Payload struct {
			Signature string `json:"signature"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Payload.Signature) < 130 {
		t.Fatalf("no signature in PAYMENT-SIGNATURE: %s", raw)
	}
	return p.Payload.Signature
}

func attrOf(s sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}
	return ""
}

func scrape(t *testing.T, url string, wantStatus int) string {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("GET %s = %d, want %d", url, resp.StatusCode, wantStatus)
	}
	return string(b)
}

// counterValue reads one series from the admin /metrics (0 if absent).
func counterValue(t *testing.T, e *gwEnv, series string) float64 {
	t.Helper()
	for _, line := range strings.Split(scrape(t, e.adminURL+"/metrics", http.StatusOK), "\n") {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			var f float64
			if _, err := fmt.Sscan(v, &f); err != nil {
				t.Fatal(err)
			}
			return f
		}
	}
	return 0
}
