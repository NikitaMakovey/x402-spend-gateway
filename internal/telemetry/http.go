package telemetry

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Listener names (the "listener" label and the server span name).
const (
	ListenerAgent   = "agent"
	ListenerAdmin   = "admin"
	ListenerMetrics = "metrics"
)

// AgentHandler is the agent listener's handler as `spendgate serve` builds
// it: traced as a public endpoint (an agent's traceparent only links) and
// measured. It never serves /metrics.
func AgentHandler(h http.Handler) http.Handler { return Handler(ListenerAgent, h, true) }

// AdminHandler is the admin listener's handler: traced, measured, and
// GET /metrics from reg in front of the admin API (no /metrics when reg is
// nil, e.g. with a separate metrics listener).
func AdminHandler(h http.Handler, reg *prometheus.Registry) http.Handler {
	if reg != nil {
		h = WithMetrics(h, reg)
	}
	return Handler(ListenerAdmin, h, false)
}

// MetricsHandler is a listener that serves only GET /metrics from reg
// (METRICS_ADDR): scrapers reach it without reaching the admin API.
func MetricsHandler(reg *prometheus.Registry) http.Handler {
	return Handler(ListenerMetrics, WithMetrics(http.NotFoundHandler(), reg), false)
}

// Handler instruments a listener's handler: an otelhttp server span per
// request (named after the route pattern, with spendgate.listener) and the
// spendgate_http_request_duration_seconds histogram.
//
// public marks a listener whose callers are not trusted to continue a trace
// (the agent API): their traceparent starts a new trace with a link instead
// of becoming the parent, so an agent cannot join or force-sample the
// gateway's traces. Request headers (API keys) are never span attributes.
func Handler(listener string, h http.Handler, public bool) http.Handler {
	return otelhttp.NewHandler(measure(listener, h), "spendgate."+listener,
		otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return public }),
		otelhttp.WithSpanOptions(trace.WithAttributes(attribute.String("spendgate.listener", listener))),
		// Scrapes and health checks are not traced (they are still measured).
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/metrics" && r.URL.Path != "/healthz" }))
}

// measure observes the request duration by route pattern. It must sit
// between otelhttp and the ServeMux: the mux writes the matched pattern
// into the *http.Request it is given, which is the one measure holds.
func measure(listener string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		route := r.Pattern
		if route == "" {
			route = "unmatched" // 404/405: never the raw path (unbounded)
		}
		HTTPDuration.With(prometheus.Labels{
			"listener": listener, "route": route, "code": statusLabel(sw.status),
		}).Observe(time.Since(start).Seconds())
	})
}

// statusLabel is the "code" label: a status code net/http knows (about 60),
// or "other". /v1/fetch passes the seller's status through, and a seller
// may answer any code from 100 to 999: unknown ones must not each become a
// series.
func statusLabel(code int) string {
	if http.StatusText(code) == "" {
		return "other"
	}
	return strconv.Itoa(code)
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status, w.wroteHeader = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Transport instruments the egress client: one client span per outbound
// request ("egress GET"), with url.full reduced to scheme, host and path by
// the redaction processor. No trace context is propagated: sellers are
// third parties and get no traceparent or baggage header from the gateway.
// Request and response headers (PAYMENT-SIGNATURE, PAYMENT-REQUIRED) are
// not recorded.
func Transport(rt http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(rt,
		otelhttp.WithPropagators(propagation.NewCompositeTextMapPropagator()),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return "egress " + r.Method }))
}
