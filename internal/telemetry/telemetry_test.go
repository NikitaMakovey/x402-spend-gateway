package telemetry_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

func TestTracingEnabled(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want bool
		err  bool
	}{
		{name: "nothing set: off (unlike the spec default)", env: nil, want: false},
		{name: "endpoint set", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318"}, want: true},
		{name: "traces endpoint set", env: map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://c:4318/v1/traces"}, want: true},
		{name: "explicit otlp", env: map[string]string{"OTEL_TRACES_EXPORTER": "otlp"}, want: true},
		{name: "exporter none wins", env: map[string]string{"OTEL_TRACES_EXPORTER": "none", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4318"}},
		{name: "sdk disabled wins", env: map[string]string{"OTEL_SDK_DISABLED": "true", "OTEL_TRACES_EXPORTER": "otlp"}},
		{name: "unsupported exporter", env: map[string]string{"OTEL_TRACES_EXPORTER": "zipkin"}, err: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := telemetry.TracingEnabled(func(k string) string { return c.env[k] })
			if (err != nil) != c.err || got != c.want {
				t.Fatalf("TracingEnabled = %v, %v; want %v, error %v", got, err, c.want, c.err)
			}
		})
	}
}

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{ // #nosec G101 -- fake secrets that must be redacted
		"https://seller.example/paid?token=s3cr3t#frag": "https://seller.example/paid",
		"https://user:pw@seller.example:8443/a/b?":      "https://seller.example:8443/a/b",
		"https://seller.example/paid":                   "https://seller.example/paid",
		"https://seller.example/p?t='S3CRET":            "https://seller.example/p",
		`https://seller.example/p?t="S3CRET`:            "https://seller.example/p",
		"https://seller.example/p?t=<S3CRET>":           "https://seller.example/p",
		"https://seller.example/p#frag'S3CRET":          "https://seller.example/p",
		"%zz":                                           "REDACTED",
	} {
		if got := telemetry.RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// Free text (error messages, other attributes, span names): no part of a
// URL's query or fragment survives, whatever characters it contains.
func TestRedactText(t *testing.T) {
	for in, want := range map[string]string{ // #nosec G101 -- fake secrets that must be redacted
		"no url here":                        "no url here",
		"GET https://s.example/p?t=S3CRET":   "GET https://s.example/p",
		"https://s.example/p?t='S3CRET rest": "https://s.example/p rest",
		`https://s.example/p?t="S3CRET`:      "https://s.example/p",
		"https://s.example/p?t=<S3CRET> x":   "https://s.example/p x",
		"https://s.example/p#frag'S3CRET":    "https://s.example/p",
		"https://s.example/p'x?S3CRET":       "https://s.example/p'x",
		// Go's url.Error quotes the URL with %q: a quoted URL ends at the
		// closing unescaped quote, even with a space or quote in the query.
		`Get "https://s.example/p?t=\"S3CRET\" S3CRET": dial tcp: refused`:  `Get "https://s.example/p": dial tcp: refused`,
		`Get "https://u:S3CRET@s.example/p?a=b": EOF`:                       `Get "https://s.example/p": EOF`,
		"two https://a.example/?k=S3CRET and http://b.example/x#S3CRET end": "two https://a.example/ and http://b.example/x end",
		"weird 1http://a.example/?S3CRET":                                   "weird 1http://a.example/",
		"no scheme ://a.example/?S3CRET":                                    "no scheme ://a.example/",
	} {
		got := telemetry.RedactText(in)
		if got != want {
			t.Errorf("redactText(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(got, "S3CRET") {
			t.Errorf("redactText(%q) keeps the secret: %q", in, got)
		}
	}
}

// Tracer follows the global provider: a span started after a new provider
// is installed goes to that provider, not to the one cached before.
func TestTracerFollowsProvider(t *testing.T) {
	first := installTracer(t)
	_, s := telemetry.Start(context.Background(), "first")
	s.End()
	second := installTracer(t)
	_, s = telemetry.Start(context.Background(), "second")
	s.End()
	if n := len(first.Ended()); n != 1 {
		t.Errorf("first provider recorded %d spans, want 1", n)
	}
	if got := second.Ended(); len(got) != 1 || got[0].Name() != "second" {
		t.Errorf("second provider recorded %v", got)
	}
}

// installTracer makes a recording provider global for the test. Handlers
// and transports must be built after it (they take their tracer then).
func installTracer(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := telemetry.NewTracerProvider(nil, rec)
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	return rec
}

// requireNoSecret fails if the name, status description, any attribute or
// any event attribute of any span contains one of secrets.
func requireNoSecret(t *testing.T, spans []sdktrace.ReadOnlySpan, secrets ...string) {
	t.Helper()
	for _, s := range spans {
		check := func(where, v string) {
			for _, secret := range secrets {
				if strings.Contains(v, secret) {
					t.Errorf("span %q %s = %q carries a secret", s.Name(), where, v)
				}
			}
		}
		check("name", s.Name())
		check("status", s.Status().Description)
		for _, kv := range s.Attributes() {
			check("attribute "+string(kv.Key), kv.Value.String())
		}
		for _, ev := range s.Events() {
			for _, kv := range ev.Attributes {
				check("event "+ev.Name+" attribute "+string(kv.Key), kv.Value.String())
			}
		}
	}
}

func attr(s sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}
	return ""
}

// The egress client records a span without the URL's query or any payment
// header, and sends the seller no trace context.
func TestEgressSpanRedactedAndNotPropagated(t *testing.T) {
	rec := installTracer(t)
	var mu sync.Mutex
	var got http.Header
	seller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("PAYMENT-RESPONSE", "settled-secret-response")
		_, _ = io.WriteString(w, "ok")
	}))
	defer seller.Close()
	c := egress.New(egress.Options{AllowHTTP: true, AllowAnyPort: true,
		AllowPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})

	ctx, parent := telemetry.Start(context.Background(), "parent")
	req, err := c.NewRequest(ctx, http.MethodGet, seller.URL+"/paid?api_token=s3cr3t-query", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("PAYMENT-SIGNATURE", "payment-signature-secret")
	req.Header.Set("Authorization", "Bearer seller-bearer-secret")
	if _, err := c.Do(req); err != nil {
		t.Fatal(err)
	}
	parent.End()

	mu.Lock()
	defer mu.Unlock()
	for _, h := range []string{"Traceparent", "Tracestate", "Baggage"} {
		if v := got.Get(h); v != "" {
			t.Errorf("seller received %s: %q", h, v)
		}
	}
	spans := rec.Ended()
	var client sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.SpanKind() == trace.SpanKindClient {
			client = s
		}
	}
	if client == nil || client.Name() != "egress GET" {
		t.Fatalf("no egress client span in %d spans", len(spans))
	}
	if client.Parent().SpanID() != parent.SpanContext().SpanID() {
		t.Error("egress span is not a child of the caller's span")
	}
	if u := attr(client, "url.full"); u != seller.URL+"/paid" {
		t.Errorf("url.full = %q, want the URL without its query", u)
	}
	requireNoSecret(t, spans, "s3cr3t-query", "payment-signature-secret", "seller-bearer-secret", "settled-secret-response")
}

// A query (or fragment) with quotes or angle brackets is dropped whole from
// url.full and from error messages, through the real egress client.
func TestEgressSpanRedactsHostileQueries(t *testing.T) {
	rec := installTracer(t)
	seller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer seller.Close()
	c := egress.New(egress.Options{AllowHTTP: true, AllowAnyPort: true,
		AllowPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})
	// A closed port: the request fails and the error (which quotes the URL)
	// is recorded on the span.
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	sent := 0
	for _, base := range []string{seller.URL, closedURL} {
		for _, suffix := range []string{"?api_key='sk_live_S3CRET", `?t="sk_live_S3CRET`, "?t=<sk_live_S3CRET>", "#frag'sk_live_S3CRET"} {
			req, err := c.NewRequest(context.Background(), http.MethodGet, base+"/data"+suffix, nil)
			if err != nil {
				t.Fatalf("%s: refused before sending: %v", suffix, err)
			}
			_, _ = c.Do(req) // the closed port fails: its error quotes the URL
			sent++
		}
	}
	spans := rec.Ended()
	if len(spans) != sent {
		t.Fatalf("%d spans for %d requests", len(spans), sent)
	}
	for _, s := range spans {
		if u := attr(s, "url.full"); u != "" && !strings.HasSuffix(u, "/data") {
			t.Errorf("url.full = %q, want the URL without query or fragment", u)
		}
	}
	requireNoSecret(t, spans, "sk_live_S3CRET")
}

// Server spans: API keys and query strings stay out; on the public (agent)
// listener an incoming traceparent does not become the parent.
func TestHandlerSpansAndMetrics(t *testing.T) {
	rec := installTracer(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/fetch", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusPaymentRequired) })
	// /v1/fetch passes the seller's status through: any code a seller makes
	// up is counted as "other", not as a series of its own.
	mux.HandleFunc("GET /seller-status", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(799) })
	for _, public := range []bool{true, false} {
		listener := map[bool]string{true: "test-public", false: "test-private"}[public]
		srv := httptest.NewServer(telemetry.Handler(listener, mux, public))
		incoming := trace.TraceID{1, 2, 3}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/fetch?key=sgk_query-secret", nil)
		req.Header.Set("Authorization", "Bearer sgk_header-secret")
		req.Header.Set("X-Agent-Key", "sgk_header-secret")
		req.Header.Set("Traceparent", "00-"+incoming.String()+"-0102030405060708-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		resp, err = http.Get(srv.URL + "/nope/" + "unbounded-path") // #nosec G107 -- test server
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		resp, err = http.Get(srv.URL + "/seller-status") // #nosec G107 -- test server
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		srv.Close()

		var server sdktrace.ReadOnlySpan
		for _, s := range rec.Ended() {
			if s.SpanKind() == trace.SpanKindServer && attr(s, "spendgate.listener") == listener && s.Name() == "POST /v1/fetch" {
				server = s
			}
		}
		if server == nil {
			for _, s := range rec.Ended() {
				t.Logf("span %q kind %v attrs %v", s.Name(), s.SpanKind(), s.Attributes())
			}
			t.Fatalf("%s: no server span", listener)
		}
		if joined := server.SpanContext().TraceID() == incoming; joined == public {
			t.Errorf("%s: span joined the caller's trace = %v", listener, joined)
		}
		if q := attr(server, "url.query"); q != "REDACTED" {
			t.Errorf("%s: url.query = %q", listener, q)
		}
		if c := histogramCount(t, listener, "POST /v1/fetch", "402"); c != 1 {
			t.Errorf("%s: histogram count for the route = %d, want 1", listener, c)
		}
		if c := histogramCount(t, listener, "unmatched", "404"); c != 1 {
			t.Errorf("%s: unmatched paths count = %d, want 1 (never labelled by raw path)", listener, c)
		}
		if c := histogramCount(t, listener, "GET /seller-status", "other"); c != 1 {
			t.Errorf("%s: an unknown status code count = %d, want 1 under code=\"other\"", listener, c)
		}
	}
	requireNoSecret(t, rec.Ended(), "sgk_query-secret", "sgk_header-secret")
}

func histogramCount(t *testing.T, listener, route, code string) uint64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(telemetry.HTTPDuration)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["listener"] == listener && labels["route"] == route && labels["code"] == code {
				return m.GetHistogram().GetSampleCount()
			}
		}
	}
	return 0
}

func TestChainCollector(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	st := telemetry.ChainStatus{}
	c := &telemetry.ChainCollector{Network: "eip155:80002", Status: func() telemetry.ChainStatus { return st }, Now: func() time.Time { return now }}
	// Before the first finalized head only the health flags are exported.
	if n := testutil.CollectAndCount(c); n != 3 {
		t.Fatalf("series before the first head = %d, want 3", n)
	}
	st = telemetry.ChainStatus{FinalizedNumber: 100, FinalizedTime: uint64(now.Unix() - 42), // #nosec G115 -- a positive Unix time
		LastAdvance: now.Add(-90 * time.Second),
		Cursor:      95, CursorLag: 5, Stalled: true}
	want := `
# HELP spendgate_chain_finalized_head_age_seconds Wall-clock time minus the finalized head's block timestamp (finality lag).
# TYPE spendgate_chain_finalized_head_age_seconds gauge
spendgate_chain_finalized_head_age_seconds{network="eip155:80002"} 42
# HELP spendgate_chain_finalized_head_unchanged_seconds Seconds since the finalized head last advanced (finality stall; ALERT after INDEXER_STALL_AFTER).
# TYPE spendgate_chain_finalized_head_unchanged_seconds gauge
spendgate_chain_finalized_head_unchanged_seconds{network="eip155:80002"} 90
# HELP spendgate_indexer_cursor_lag_blocks Blocks between the finalized head and the indexer cursor.
# TYPE spendgate_indexer_cursor_lag_blocks gauge
spendgate_indexer_cursor_lag_blocks{network="eip155:80002"} 5
# HELP spendgate_indexer_finality_stalled 1 if the finalized head has not advanced for INDEXER_STALL_AFTER.
# TYPE spendgate_indexer_finality_stalled gauge
spendgate_indexer_finality_stalled{network="eip155:80002"} 1
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want),
		"spendgate_chain_finalized_head_age_seconds", "spendgate_chain_finalized_head_unchanged_seconds",
		"spendgate_indexer_cursor_lag_blocks", "spendgate_indexer_finality_stalled"); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryAndMetricsRoute(t *testing.T) {
	reg, err := telemetry.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	telemetry.PolicyDenials.WithLabelValues("daily_limit").Inc()
	admin := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	srv := httptest.NewServer(telemetry.WithMetrics(admin, reg))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/metrics") // #nosec G107 -- test server
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `spendgate_policy_denials_total{reason="daily_limit"}`) {
		t.Fatalf("GET /metrics = %d:\n%s", resp.StatusCode, body)
	}
	resp, err = http.Get(srv.URL + "/admin/v1/mandates") // #nosec G107 -- test server
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("admin routes are not reached through WithMetrics: %d", resp.StatusCode)
	}
}
