// Package telemetry wires OpenTelemetry tracing and Prometheus metrics into
// the gateway.
//
// Tracing is off unless the standard OTEL_* environment asks for it (see
// TracingEnabled): without it every tracer is the global no-op one, so the
// spans placed around the payment steps cost a context lookup and nothing is
// exported. Metrics are a Prometheus registry served on the admin listener
// or on a metrics-only listener (METRICS_ADDR), never on the agent
// listener, with label sets bounded by code: no agent ids, URLs, origins or
// addresses.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// ScopeName is the instrumentation scope of the gateway's own spans.
const ScopeName = "github.com/NikitaMakovey/x402-spend-gateway"

// tracerCache is the gateway's tracer and the global provider it came from.
type tracerCache struct {
	tp trace.TracerProvider
	t  trace.Tracer
}

var cachedTracer atomic.Pointer[tracerCache]

// Tracer returns the gateway's tracer from the global provider (a no-op
// until SetupTracing installs one). It is cached per provider:
// otel.Tracer takes the provider's mutex and a map lookup on every call,
// and Start runs about ten times per paid request. Reading the global
// provider is an atomic load; a new provider (SetupTracing, or a test
// installing its recorder) gets a new tracer.
func Tracer() trace.Tracer {
	tp := otel.GetTracerProvider()
	if c := cachedTracer.Load(); c != nil && c.tp == tp {
		return c.t
	}
	t := tp.Tracer(ScopeName)
	cachedTracer.Store(&tracerCache{tp: tp, t: t})
	return t
}

// Start starts an internal span named name.
func Start(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return Tracer().Start(ctx, name, trace.WithAttributes(attrs...))
}

// End records err (if any) on span and ends it. Use with a named error
// result: defer func() { telemetry.End(span, err) }().
func End(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// TracingEnabled reports whether the OTEL_* environment asks for trace
// export. Off by default, unlike the OpenTelemetry spec's default of "otlp":
// the gateway exports only when an OTLP endpoint is configured
// (OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) or
// OTEL_TRACES_EXPORTER=otlp is explicit. OTEL_SDK_DISABLED=true and
// OTEL_TRACES_EXPORTER=none always turn it off.
func TracingEnabled(getenv func(string) string) (bool, error) {
	if strings.EqualFold(strings.TrimSpace(getenv("OTEL_SDK_DISABLED")), "true") {
		return false, nil
	}
	switch exp := strings.ToLower(strings.TrimSpace(getenv("OTEL_TRACES_EXPORTER"))); exp {
	case "none":
		return false, nil
	case "otlp":
		return true, nil
	case "":
		return getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "", nil
	default:
		return false, fmt.Errorf("telemetry: OTEL_TRACES_EXPORTER=%q is not supported (otlp or none)", exp)
	}
}

// otlpProtocol is OTEL_EXPORTER_OTLP_TRACES_PROTOCOL, else
// OTEL_EXPORTER_OTLP_PROTOCOL, else the spec default http/protobuf.
func otlpProtocol(getenv func(string) string) string {
	for _, k := range []string{"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_EXPORTER_OTLP_PROTOCOL"} {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return strings.ToLower(v)
		}
	}
	return "http/protobuf"
}

// SetupTracing installs a global tracer provider that exports over OTLP
// when TracingEnabled, and the W3C trace-context and baggage propagators.
// The exporter reads the rest of the standard environment itself
// (endpoint, headers, TLS, timeout, compression), as do the sampler
// (OTEL_TRACES_SAMPLER, OTEL_TRACES_SAMPLER_ARG), the batch span processor
// (OTEL_BSP_*) and the resource (OTEL_SERVICE_NAME, OTEL_RESOURCE_ATTRIBUTES;
// service.name defaults to serviceName). The returned shutdown flushes
// pending spans; it is a no-op when tracing is off.
func SetupTracing(ctx context.Context, serviceName, version string) (shutdown func(context.Context) error, enabled bool, err error) {
	noop := func(context.Context) error { return nil }
	enabled, err = TracingEnabled(os.Getenv)
	if err != nil || !enabled {
		return noop, false, err
	}
	var exp sdktrace.SpanExporter
	switch p := otlpProtocol(os.Getenv); p {
	case "http/protobuf":
		exp, err = otlptracehttp.New(ctx)
	case "grpc":
		exp, err = otlptracegrpc.New(ctx)
	default:
		return noop, false, fmt.Errorf("telemetry: OTLP protocol %q is not supported (http/protobuf or grpc)", p)
	}
	if err != nil {
		return noop, false, fmt.Errorf("telemetry: otlp exporter: %w", err)
	}
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", serviceName), attribute.String("service.version", version)),
		resource.WithTelemetrySDK(),
		resource.WithFromEnv(), // OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES win
	)
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return noop, false, fmt.Errorf("telemetry: resource: %w", err)
	}
	tp := NewTracerProvider(res, sdktrace.NewBatchSpanProcessor(exp))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp.Shutdown, true, nil
}

// NewTracerProvider returns an SDK tracer provider whose processors (the
// exporter's batcher, or a test recorder) see every span redacted: see
// Redact. res may be nil.
func NewTracerProvider(res *resource.Resource, processors ...sdktrace.SpanProcessor) *sdktrace.TracerProvider {
	opts := []sdktrace.TracerProviderOption{}
	if res != nil {
		opts = append(opts, sdktrace.WithResource(res))
	}
	for _, p := range processors {
		opts = append(opts, sdktrace.WithSpanProcessor(redactingProcessor{next: p}))
	}
	return sdktrace.NewTracerProvider(opts...)
}

// redactingProcessor hands next a redacted view of every ended span.
// Instrumentation libraries set attributes during and after a span's start
// (otelhttp's client attributes, error events), so redaction happens once
// the span has ended, before any exporter sees it.
type redactingProcessor struct{ next sdktrace.SpanProcessor }

func (p redactingProcessor) OnStart(ctx context.Context, s sdktrace.ReadWriteSpan) {
	p.next.OnStart(ctx, s)
}
func (p redactingProcessor) OnEnd(s sdktrace.ReadOnlySpan)        { p.next.OnEnd(Redact(s)) }
func (p redactingProcessor) Shutdown(ctx context.Context) error   { return p.next.Shutdown(ctx) }
func (p redactingProcessor) ForceFlush(ctx context.Context) error { return p.next.ForceFlush(ctx) }

// Redact returns s with values that may carry secrets rewritten:
//
//   - URL attributes (url.full, http.url, url.original) are reduced to
//     scheme, host and path by RedactURL as a whole value: the agent chose
//     the URL and a seller may take an API token in its query;
//   - url.query and url.fragment become "REDACTED" when non-empty;
//   - every other string attribute, event attribute (error messages quote
//     URLs), the status description and the span name lose everything
//     after "?" or "#" of each URL they contain, and its userinfo (see
//     redactText);
//   - http.request.header.* / http.response.header.* become "REDACTED":
//     never configured, but Authorization, X-Agent-Key, PAYMENT-SIGNATURE
//     must not leak if a library adds them.
//
// otelpgx records SQL text but not its parameters (WithIncludeQueryParameters
// is never set), so API key hashes, signatures and amounts stay out.
func Redact(s sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	r := redactedSpan{ReadOnlySpan: s, name: redactText(s.Name()), attrs: redactAttrs(s.Attributes()), status: s.Status()}
	r.status.Description = redactText(r.status.Description)
	for _, e := range s.Events() {
		e.Attributes = redactAttrs(e.Attributes)
		r.events = append(r.events, e)
	}
	return r
}

type redactedSpan struct {
	sdktrace.ReadOnlySpan
	name   string
	attrs  []attribute.KeyValue
	events []sdktrace.Event
	status sdktrace.Status
}

func (s redactedSpan) Name() string                     { return s.name }
func (s redactedSpan) Attributes() []attribute.KeyValue { return s.attrs }
func (s redactedSpan) Events() []sdktrace.Event         { return s.events }
func (s redactedSpan) Status() sdktrace.Status          { return s.status }

func redactAttrs(in []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(in))
	for _, kv := range in {
		key := string(kv.Key)
		switch {
		case key == "url.full" || key == "http.url" || key == "url.original":
			if v := kv.Value.AsString(); v != "" {
				kv = attribute.String(key, RedactURL(v))
			}
		case key == "url.query" || key == "url.fragment":
			if kv.Value.AsString() != "" {
				kv = attribute.String(key, "REDACTED")
			}
		case strings.HasPrefix(key, "http.request.header.") || strings.HasPrefix(key, "http.response.header."):
			kv = attribute.String(key, "REDACTED")
		case kv.Value.Type() == attribute.STRING:
			if v := redactText(kv.Value.AsString()); v != kv.Value.AsString() {
				kv = attribute.String(key, v)
			}
		}
		out = append(out, kv)
	}
	return out
}

// redactText rewrites every absolute URL ("scheme://...") inside free text
// (attribute values, error messages, span names): its userinfo is removed
// and everything from its first "?" or "#" up to the end of the URL is
// dropped. The end of a URL is the next whitespace, or, for a URL inside
// double quotes (Go's url.Error quotes with %q), the closing unescaped
// quote. Quotes, apostrophes and angle brackets inside the query do not end
// it, so no part of a query or fragment survives (a regexp stopping at
// those characters let "?k='secret" through as "'secret").
func redactText(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	var b strings.Builder
	for {
		i := strings.Index(s, "://")
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		start := i
		for start > 0 && isSchemeChar(s[start-1]) {
			start--
		}
		for start < i && !isAlpha(s[start]) { // a scheme starts with a letter
			start++
		}
		// start == i: "://" without a scheme is treated as a URL as well.
		b.WriteString(s[:start])
		quoted := start > 0 && s[start-1] == '"'
		end := urlEnd(s, start, quoted)
		u := s[start:end]
		cut := strings.IndexAny(u, "?#")
		if cut >= 0 {
			u = u[:cut]
		}
		b.WriteString(redactUserinfo(u))
		s = s[end:]
	}
}

// urlEnd is the index in s just past the URL starting at start.
func urlEnd(s string, start int, quoted bool) int {
	for j := start; j < len(s); j++ {
		switch c := s[j]; {
		case quoted && c == '\\' && j+1 < len(s):
			j++ // an escaped character, \" included
		case quoted && c == '"':
			return j
		case !quoted && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			return j
		}
	}
	return len(s)
}

// redactUserinfo removes "user:pw@" from a URL without query or fragment.
func redactUserinfo(u string) string {
	i := strings.Index(u, "://")
	rest := u[i+3:]
	host := rest
	if k := strings.IndexByte(rest, '/'); k >= 0 {
		host = rest[:k]
	}
	if k := strings.LastIndexByte(host, '@'); k >= 0 {
		return u[:i+3] + rest[k+1:]
	}
	return u
}

func isAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isSchemeChar(c byte) bool {
	return isAlpha(c) || c >= '0' && c <= '9' || c == '+' || c == '.' || c == '-'
}

// RedactURL keeps the scheme, host and path of raw (no userinfo, query or
// fragment); anything unparsable becomes "REDACTED".
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "REDACTED"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}
