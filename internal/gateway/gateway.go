// Package gateway is the agent-facing HTTP API of the spend gateway.
//
// Agents do not talk to sellers directly. They POST a request description to
// /v1/fetch with their API key and an Idempotency-Key; the gateway performs
// it through the egress guard and, when the seller answers 402, pays with its
// own x402 `exact` client:
//
//  1. parse PAYMENT-REQUIRED (x402 v2) and keep the requirements the gateway
//     can pay (internal/requirements);
//  2. in one database transaction: lock the agent row (against a concurrent
//     policy put), the agent's budget and counterparty rows, read and
//     evaluate the agent's spend policy (internal/policy), then either
//     deny (403 policy_denied, nothing written), ask for a human mandate
//     (intent approval_required, 409 approval_required, nothing held or
//     signed), or create the intent (authorized), the ledger hold, the
//     EIP-3009 nonce and window generated here, and the idempotency recovery
//     point (internal/payments, I2, I3);
//  3. signer.SignIntent(intent): typed data from the database and the pinned
//     domain only (I10);
//  4. retry the request with PAYMENT-SIGNATURE, then mark the intent submitted
//     and store the seller's response under the Idempotency-Key, in one
//     transaction.
//
// The finality poller settles or voids the intent later; nothing here posts.
//
// A retry with the same key replays the stored response. A retry after a crash
// (the key's lock went stale) resumes the recorded intent: same nonce, same
// hold, same signature if one exists; never a new one (I4). A forward-proxy
// API was chosen over CONNECT: with CONNECT the gateway would see only TLS
// bytes and could neither read the 402 nor attach the payment.
//
// Mandates: a payment above the policy's mandate threshold is answered with
// 409 approval_required {mandate_id}. The response is not stored: the
// Idempotency-Key keeps the waiting intent as its recovery point, and the
// agent retries with the same key once an operator approved the mandate
// (internal/admin). The retry fetches the seller's requirements again, and
// pays only if their hash equals the approved one, the amount is within
// max_amount, the mandate has not expired and the policy (except the
// threshold) still allows it; changed requirements supersede the mandate and
// return a new approval_required. A new Idempotency-Key is a new payment.
//
// GET /v1/budget is the agent's read-only view of its limits and usage;
// GET /v1/intents/{id} and GET /v1/mandates/{id} show one of its own payments
// or mandates (another agent's answer 404, like a missing one). There is no
// agent route that creates, approves or rejects a mandate. The admin API is a
// separate handler on a separate listener; nothing here accepts admin
// credentials, and the agent cannot change its own policy.
package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/x402-foundation/x402/go/v2/types"
	"go.opentelemetry.io/otel/attribute"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// HTTP headers.
const (
	HeaderAgentKey         = "X-Agent-Key"
	HeaderIdempotencyKey   = "Idempotency-Key"
	HeaderReplayed         = "Idempotent-Replayed"
	HeaderIntentID         = "Spendgate-Intent-Id"
	HeaderError            = "Spendgate-Error"
	HeaderPaymentRequired  = "PAYMENT-REQUIRED"
	HeaderPaymentSignature = "PAYMENT-SIGNATURE"
	HeaderPaymentResponse  = "PAYMENT-RESPONSE"
)

// DefaultMaxRequestBytes bounds the /v1/fetch request body.
const DefaultMaxRequestBytes = 1 << 20

// Error codes returned in the "error" field and the Spendgate-Error header.
const (
	CodeUnauthorized         = "unauthorized"
	CodeAgentDisabled        = "agent_disabled"
	CodeBadRequest           = "bad_request"
	CodeURLNotAllowed        = "url_not_allowed"
	CodeHeaderNotAllowed     = "header_not_allowed"
	CodeCredentialInRequest  = "credential_in_request" // #nosec G101 -- an error code, not a credential
	CodeIdempotencyKey       = "idempotency_key_invalid"
	CodeIdempotencyMismatch  = "idempotency_key_reused"
	CodeInProgress           = "request_in_progress"
	CodeEgressBlocked        = "egress_blocked"
	CodeUpstreamError        = "upstream_error"
	CodeUpstreamTimeout      = "upstream_timeout"
	CodeResponseTooLarge     = "response_too_large"
	CodeInvalidPaymentReq    = "invalid_payment_required"
	CodePaymentRefused       = "payment_refused"
	CodeInsufficientFunds    = "insufficient_funds"
	CodeAuthorizationExpired = "authorization_expired"
	CodeIntentResolved       = "intent_resolved"
	CodePaymentNotDelivered  = "payment_not_delivered"
	CodePaymentPending       = "payment_pending"
	CodePolicyDenied         = "policy_denied"
	CodeApprovalRequired     = "approval_required"
	CodeMandateRejected      = "mandate_rejected"
	CodeMandateExpired       = "mandate_expired"
	CodeInternal             = "internal_error"
)

// HeaderMandateID carries the mandate of an approval_required answer.
const HeaderMandateID = "Spendgate-Mandate-Id"

// Hooks inject faults in tests. A hook that returns an error stops the
// request at that point as if the process had crashed: the handler answers
// 500 and leaves the idempotency lock held and every row as it was.
type Hooks struct {
	AfterReserve func(ctx context.Context, intentID uuid.UUID) error
	AfterSign    func(ctx context.Context, intentID uuid.UUID) error
	// AfterSend runs once the paid request got an answer, before the
	// submission is recorded.
	AfterSend func(ctx context.Context, intentID uuid.UUID) error
}

// Config configures a Server.
type Config struct {
	DB          finality.DB
	Egress      *egress.Client
	Policy      requirements.Policy
	Signer      *signer.Service
	Idempotency *idempotency.Store
	// Now is the clock for validity windows, budget periods and mandate
	// expiry; nil means time.Now.
	Now func() time.Time
	// MandateTTL is the lifetime of a new mandate; zero means
	// mandates.DefaultTTL.
	MandateTTL      time.Duration
	Log             *slog.Logger
	MaxRequestBytes int64
	TestHooks       Hooks
	// Batch configures batch-settlement payments; they are offered only
	// when Policy.BatchSettlement is set.
	Batch BatchConfig
}

// Server serves the agent API.
type Server struct {
	cfg Config
}

// New validates cfg and builds a Server.
func New(cfg Config) (*Server, error) {
	switch {
	case cfg.DB == nil:
		return nil, errors.New("gateway: DB is required")
	case cfg.Egress == nil:
		return nil, errors.New("gateway: Egress is required")
	case cfg.Signer == nil:
		return nil, errors.New("gateway: Signer is required")
	case cfg.Idempotency == nil:
		return nil, errors.New("gateway: Idempotency is required")
	case len(cfg.Policy.Allowlist) == 0:
		return nil, errors.New("gateway: empty allowlist")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.MaxRequestBytes <= 0 {
		cfg.MaxRequestBytes = DefaultMaxRequestBytes
	}
	return &Server{cfg: cfg}, nil
}

// Handler returns the agent API: GET /healthz, POST /v1/fetch, and the
// read-only GET /v1/budget, GET /v1/intents/{id} and GET /v1/mandates/{id}
// (the calling agent's own only).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", Healthz)
	mux.Handle("POST /v1/fetch", s.authenticate(http.HandlerFunc(s.fetch)))
	mux.Handle("GET /v1/budget", s.authenticate(http.HandlerFunc(s.budget)))
	mux.Handle("GET /v1/intents/{id}", s.authenticate(http.HandlerFunc(s.getIntent)))
	mux.Handle("GET /v1/mandates/{id}", s.authenticate(http.HandlerFunc(s.getMandate)))
	return mux
}

// budget answers the agent's own limits and usage for today (UTC). Read-only.
// The mandate threshold is left out: an agent that knows it could split a
// purchase into payments just below it, so no human ever sees them.
func (s *Server) budget(w http.ResponseWriter, r *http.Request) {
	agent, _ := r.Context().Value(agentKey{}).(agents.Agent)
	sum, err := budgets.Summarize(r.Context(), s.cfg.DB, agent.ID, s.cfg.Now())
	if err != nil {
		s.cfg.Log.Error("budget", "agent", agent.ID, "err", err)
		writeResponse(w, errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", nil), false)
		return
	}
	sum.MandateThreshold = nil
	raw, _ := json.Marshal(sum)
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	writeResponse(w, idempotency.Response{Status: http.StatusOK, Header: h, Body: raw}, false)
}

// Healthz answers {"status":"ok"}.
func Healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

type agentKey struct{}

// authenticate resolves the API key (Authorization: Bearer, or X-Agent-Key)
// to an active agent.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := apiKey(r)
		if key == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="spendgate"`)
			writeResponse(w, errorResponse(http.StatusUnauthorized, CodeUnauthorized, "missing API key", nil), false)
			return
		}
		hash := agents.HashAPIKey(key)
		agent, err := agents.ByAPIKeyHash(r.Context(), s.cfg.DB, hash)
		switch {
		case errors.Is(err, agents.ErrNotFound) ||
			(err == nil && subtle.ConstantTimeCompare(agent.APIKeyHash[:], hash[:]) != 1):
			w.Header().Set("WWW-Authenticate", `Bearer realm="spendgate", error="invalid_token"`)
			writeResponse(w, errorResponse(http.StatusUnauthorized, CodeUnauthorized, "invalid API key", nil), false)
			return
		case err != nil:
			s.cfg.Log.Error("authenticate", "err", err)
			writeResponse(w, errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", nil), false)
			return
		case agent.Status != agents.StatusActive:
			writeResponse(w, errorResponse(http.StatusForbidden, CodeAgentDisabled, "agent is disabled", nil), false)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), agentKey{}, agent)))
	})
}

func apiKey(r *http.Request) string {
	if v := r.Header.Get("Authorization"); v != "" {
		scheme, token, ok := strings.Cut(v, " ")
		if ok && strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(token)
		}
		return ""
	}
	return strings.TrimSpace(r.Header.Get(HeaderAgentKey))
}

// FetchRequest is the body of POST /v1/fetch.
type FetchRequest struct {
	URL     string            `json:"url"`
	Method  string            `json:"method,omitempty"` // default GET
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
}

var allowedMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// forbiddenHeaders cannot be set by the agent: hop-by-hop and framing headers,
// and the payment headers the gateway alone controls.
var forbiddenHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade", "Host", "Content-Length",
	HeaderPaymentSignature, "X-Payment", HeaderIdempotencyKey, HeaderAgentKey,
}

// hopByHop response headers are not forwarded to the agent.
var hopByHop = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Connection", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade", "Content-Length",
}

func (s *Server) fetch(w http.ResponseWriter, r *http.Request) {
	writeResponse := func(w http.ResponseWriter, resp idempotency.Response, replayed bool) {
		telemetry.FetchOutcomes.WithLabelValues(outcome(resp, replayed)).Inc()
		writeResponse(w, resp, replayed)
	}
	agent, _ := r.Context().Value(agentKey{}).(agents.Agent)
	var fr FetchRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.cfg.MaxRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fr); err != nil {
		writeResponse(w, errorResponse(http.StatusBadRequest, CodeBadRequest, "invalid JSON body: "+err.Error(), nil), false)
		return
	}
	if resp := s.validate(&fr, apiKey(r)); resp != nil {
		writeResponse(w, *resp, false)
		return
	}
	key := r.Header.Get(HeaderIdempotencyKey)
	if !idempotency.ValidKey(key) {
		writeResponse(w, errorResponse(http.StatusBadRequest, CodeIdempotencyKey,
			"Idempotency-Key header is required (1-255 printable ASCII characters)", nil), false)
		return
	}

	// Past this point the request may move money: finish it even if the agent
	// disconnects. Outbound calls are bounded by the egress timeouts.
	ctx := context.WithoutCancel(r.Context())
	lock, replay, err := s.cfg.Idempotency.Begin(ctx, agent.ID, key, fr.hash())
	switch {
	case errors.Is(err, idempotency.ErrMismatch):
		writeResponse(w, errorResponse(http.StatusUnprocessableEntity, CodeIdempotencyMismatch,
			"Idempotency-Key was used with a different request", nil), false)
		return
	case errors.Is(err, idempotency.ErrInProgress):
		w.Header().Set("Retry-After", "1")
		writeResponse(w, errorResponse(http.StatusConflict, CodeInProgress,
			"a request with this Idempotency-Key is in progress", nil), false)
		return
	case err != nil:
		s.cfg.Log.Error("idempotency begin", "agent", agent.ID, "err", err)
		writeResponse(w, errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", nil), false)
		return
	case replay != nil:
		writeResponse(w, *replay, true)
		return
	}

	x := &exchange{s: s, ctx: ctx, agent: agent, req: fr, lock: lock}
	var resp idempotency.Response
	if lock.IntentID != uuid.Nil {
		resp = x.resume()
	} else {
		resp = x.firstAttempt()
	}
	writeResponse(w, resp, false)
}

// outcome is the spendgate_fetch_outcomes_total label of an answer: the
// gateway's error code (a closed set: sellers' Spendgate-* headers are
// stripped), "replayed", or "ok" for a seller answer passed through.
func outcome(resp idempotency.Response, replayed bool) string {
	switch code := errorCode(resp); {
	case replayed:
		return "replayed"
	case code != "":
		return code
	default:
		return "ok"
	}
}

// apiKeyPattern matches an agent API key (agents.APIKeyPrefix) or an admin
// key ("sga_"), each followed by 43 base64url characters, or a long enough
// prefix of one.
var apiKeyPattern = regexp.MustCompile(`sg[ka]_[A-Za-z0-9_-]{16,}`)

// containsCredential reports whether the outbound request would carry the
// caller's own API key, or anything shaped like a gateway API key, to the
// seller. A prompt-injected agent could otherwise hand its key to a seller,
// which could then spend the wallet through the gateway. Best effort: it
// checks the raw and the percent-decoded URL, the header names and values,
// and the body.
func containsCredential(fr *FetchRequest, presented string) bool {
	parts := []string{fr.URL, fr.Body}
	if u, err := url.PathUnescape(fr.URL); err == nil {
		parts = append(parts, u)
	}
	if u, err := url.QueryUnescape(fr.URL); err == nil {
		parts = append(parts, u)
	}
	for k, v := range fr.Headers {
		parts = append(parts, k, v)
	}
	for _, p := range parts {
		if (presented != "" && strings.Contains(p, presented)) || apiKeyPattern.MatchString(p) {
			return true
		}
	}
	return false
}

func (s *Server) validate(fr *FetchRequest, presentedKey string) *idempotency.Response {
	if fr.Method == "" {
		fr.Method = http.MethodGet
	}
	fr.Method = strings.ToUpper(fr.Method)
	if !slices.Contains(allowedMethods, fr.Method) {
		r := errorResponse(http.StatusBadRequest, CodeBadRequest, "method "+fr.Method+" is not allowed", nil)
		return &r
	}
	u, err := s.cfg.Egress.CheckURL(fr.URL)
	if err != nil {
		r := errorResponse(http.StatusBadRequest, CodeURLNotAllowed, err.Error(), nil)
		return &r
	}
	fr.URL = u.String()
	canonical := make(map[string]string, len(fr.Headers))
	for k, v := range fr.Headers {
		ck := http.CanonicalHeaderKey(k)
		if slices.ContainsFunc(forbiddenHeaders, func(f string) bool { return strings.EqualFold(f, ck) }) ||
			strings.HasPrefix(ck, "Spendgate-") {
			r := errorResponse(http.StatusBadRequest, CodeHeaderNotAllowed, "header "+ck+" cannot be set", nil)
			return &r
		}
		canonical[ck] = v
	}
	fr.Headers = canonical
	if containsCredential(fr, presentedKey) {
		r := errorResponse(http.StatusBadRequest, CodeCredentialInRequest,
			"the request contains a gateway API key; it is never sent to a seller", nil)
		return &r
	}
	return nil
}

// hash covers everything that is sent to the seller.
func (fr FetchRequest) hash() [32]byte {
	body, _ := json.Marshal(struct { // map keys marshal sorted
		Headers map[string]string `json:"h"`
		Body    string            `json:"b"`
	}{fr.Headers, fr.Body})
	return idempotency.RequestHash(fr.Method, fr.URL, body)
}

// exchange is one /v1/fetch call that holds the idempotency lock. Every path
// ends in exactly one of: Complete (response stored), Release (no lasting
// effect, or the recorded intent is the recovery point), or a simulated crash.
type exchange struct {
	s     *Server
	ctx   context.Context
	agent agents.Agent
	req   FetchRequest
	lock  *idempotency.Lock
}

func (x *exchange) firstAttempt() idempotency.Response {
	out, err := x.send("")
	if err != nil {
		return x.release(x.upstreamError(err))
	}
	if out.Status != http.StatusPaymentRequired {
		return x.complete(passthrough(out, uuid.Nil))
	}

	return x.payFor(out, uuid.Nil)
}

// payFor handles the seller's 402: it reserves (or asks for approval) and
// pays. resume is the approval_required intent being retried, or uuid.Nil.
func (x *exchange) payFor(out *egress.Response, resume uuid.UUID) idempotency.Response {
	pr, err := parsePaymentRequired(out.Header.Get(HeaderPaymentRequired))
	if err != nil {
		return x.release(errorResponse(http.StatusBadGateway, CodeInvalidPaymentReq,
			"seller answered 402 without a valid x402 v2 PAYMENT-REQUIRED header: "+err.Error(), nil))
	}
	choices, rejected := x.s.cfg.Policy.Acceptable(pr.Accepts)
	if len(choices) == 0 {
		return x.release(errorResponse(http.StatusForbidden, CodePaymentRefused,
			"no payment requirement is acceptable", map[string]any{"rejected": rejected}))
	}
	if !x.s.cfg.Signer.Has(x.agent.Wallet) {
		x.s.cfg.Log.Error("no signing key for agent wallet", "agent", x.agent.ID, "wallet", x.agent.Wallet)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "no signing key for the agent wallet", nil))
	}

	u, _ := x.s.cfg.Egress.CheckURL(x.req.URL) // validated before
	var res payments.Reservation
	ctx, span := telemetry.Start(x.ctx, "gateway.reserve", attribute.Bool("spendgate.resume", resume != uuid.Nil))
	// A deadlock victim is run again (store.InTxRetry); SetIntent records
	// the intent on the lock in memory, so each attempt starts from the
	// lock as it was.
	lockIntent := x.lock.IntentID
	err = store.InTxRetry(ctx, x.s.cfg.DB, func(tx pgx.Tx) error {
		x.lock.IntentID = lockIntent
		var err error
		res, err = payments.Reserve(ctx, tx, payments.ReserveRequest{
			AgentID:     x.agent.ID,
			Wallet:      x.agent.Wallet,
			URL:         u,
			Choices:     choices,
			Resource:    pr.Resource,
			Extensions:  pr.Extensions,
			Now:         x.s.cfg.Now(),
			MandateTTL:  x.s.cfg.MandateTTL,
			Resume:      resume,
			Method:      x.req.Method,
			RequestHash: x.req.hash(),
			Body:        x.req.Body,
		})
		if err != nil {
			return err
		}
		if res.Intent.ID != x.lock.IntentID {
			return x.lock.SetIntent(ctx, tx, res.Intent.ID)
		}
		return nil
	})
	var denied *payments.DeniedError
	if errors.As(err, &denied) {
		span.SetAttributes(attribute.String("spendgate.denied", string(denied.Reason)))
		span.End() // a decision, not a failure: the span status stays unset
	} else {
		span.SetAttributes(attribute.String("spendgate.intent_id", res.Intent.ID.String()),
			attribute.String("spendgate.outcome", string(res.Outcome)))
		telemetry.End(span, err)
	}
	switch {
	case denied != nil:
		// Nothing was written; the key is released so the agent may retry
		// once the budget or the policy allows it.
		telemetry.PolicyDenials.WithLabelValues(string(denied.Reason)).Inc()
		x.s.cfg.Log.Info("payment denied by policy", "agent", x.agent.ID, "reason", denied.Reason)
		return x.release(errorResponse(http.StatusForbidden, CodePolicyDenied, denied.Detail,
			map[string]any{"reason": denied.Reason}))
	case errors.Is(err, ledger.ErrInsufficientFunds):
		return x.release(errorResponse(http.StatusForbidden, CodeInsufficientFunds,
			"the wallet's available balance does not cover the payment", nil))
	case errors.Is(err, idempotency.ErrLockLost):
		return errorResponse(http.StatusConflict, CodeInProgress, "the Idempotency-Key was taken over by a retry", nil)
	case err != nil:
		x.s.cfg.Log.Error("reserve", "agent", x.agent.ID, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", nil))
	}

	switch res.Outcome {
	case payments.OutcomeApprovalRequired:
		x.s.cfg.Log.Info("payment needs approval", "agent", x.agent.ID, "intent", res.Intent.ID,
			"mandate", res.Mandate.ID, "amount", res.Intent.Amount)
		// Not stored: the retry with the same key re-checks the mandate.
		return x.release(approvalRequired(res))
	case payments.OutcomeMandateRejected:
		return x.complete(mandateRejected(*res.Mandate))
	case payments.OutcomeMandateExpired:
		return x.complete(mandateExpired(*res.Mandate))
	}
	intentID := res.Intent.ID
	x.s.cfg.Log.Info("payment reserved", "agent", x.agent.ID, "intent", intentID, "policy_version", res.PolicyVersion,
		"amount", res.Choice.Amount, "network", res.Choice.Requirement.Network, "pay_to", res.Choice.PayTo)
	if h := x.s.cfg.TestHooks.AfterReserve; h != nil {
		if err := h(x.ctx, intentID); err != nil {
			return crashed(err)
		}
	}
	if res.Channel != nil {
		return x.payBatch(res.Intent, *res.Channel)
	}
	return x.pay(intentID)
}

// resume continues the intent recorded by an earlier holder of the key.
func (x *exchange) resume() idempotency.Response {
	id := x.lock.IntentID
	in, err := intents.Get(x.ctx, x.s.cfg.DB, id)
	if err != nil {
		x.s.cfg.Log.Error("resume", "intent", id, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", nil))
	}
	switch in.State {
	case intents.StateApprovalRequired:
		return x.resumeApproval(id)
	case intents.StateFailed, intents.StateExpired:
		if m, err := mandates.ForIntent(x.ctx, x.s.cfg.DB, id); err == nil {
			switch m.Status {
			case mandates.StatusRejected:
				return x.complete(mandateRejected(m))
			case mandates.StatusExpired:
				return x.complete(mandateExpired(m))
			}
		}
		return x.complete(resolved(in))
	case intents.StateAuthorized, intents.StateSubmitted:
	default:
		return x.complete(resolved(in))
	}
	if in.Scheme == channels.SchemeBatch {
		return x.resumeBatch(in)
	}
	auth, err := intents.GetAuthorization(x.ctx, x.s.cfg.DB, id)
	if err != nil {
		x.s.cfg.Log.Error("resume", "intent", id, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", nil))
	}
	// I4: a retry after the window never gets a new nonce.
	if x.s.cfg.Now().Add(signer.MinRemaining).Unix() >= auth.ValidBefore {
		if auth.Signature != nil {
			// The signed authorization may have reached the seller and may
			// still settle, or have settled, until a finalized block passes
			// validBefore; the finality poller decides (I6). Nothing is
			// stored: a retry after that gets the final state.
			return x.release(pending(in, auth.ValidBefore))
		}
		// Never signed, and the signer refuses an expired window: it cannot
		// execute. The recovery job voids the hold.
		return x.complete(expired(id, auth.ValidBefore))
	}
	x.s.cfg.Log.Info("resuming intent", "agent", x.agent.ID, "intent", id, "state", in.State)
	return x.pay(id)
}

// resumeApproval retries a payment that waited for a mandate: the seller's
// current requirements are fetched and normalized again, and Reserve uses the
// mandate only if they still hash to what was approved.
func (x *exchange) resumeApproval(id uuid.UUID) idempotency.Response {
	out, err := x.send("")
	if err != nil {
		return x.release(x.upstreamError(err))
	}
	if out.Status != http.StatusPaymentRequired {
		// The seller no longer asks for payment: nothing to approve. The
		// waiting intent expires with its mandate.
		return x.complete(passthrough(out, uuid.Nil))
	}
	x.s.cfg.Log.Info("retrying payment that needed approval", "agent", x.agent.ID, "intent", id)
	return x.payFor(out, id)
}

// pay signs (or re-reads the signature of) the intent, sends the paid request
// and records the outcome.
func (x *exchange) pay(intentID uuid.UUID) idempotency.Response {
	signed, err := x.s.cfg.Signer.SignIntent(x.ctx, intentID)
	switch {
	case errors.Is(err, signer.ErrExpired):
		return x.complete(expired(intentID, 0))
	case errors.Is(err, signer.ErrNotSignable):
		in, gerr := intents.Get(x.ctx, x.s.cfg.DB, intentID)
		if gerr == nil {
			return x.complete(resolved(in))
		}
		fallthrough
	case err != nil:
		x.s.cfg.Log.Error("sign intent", "intent", intentID, "err", err)
		// The intent stays the key's recovery point: a retry resumes it.
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "signing failed", intentHeader(intentID)))
	}
	if h := x.s.cfg.TestHooks.AfterSign; h != nil {
		if err := h(x.ctx, intentID); err != nil {
			return crashed(err)
		}
	}

	header, err := x.paymentHeader(signed)
	if err != nil {
		x.s.cfg.Log.Error("build payment", "intent", intentID, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(intentID)))
	}
	out, sendErr := x.send(header)
	if h := x.s.cfg.TestHooks.AfterSend; h != nil {
		if err := h(x.ctx, intentID); err != nil {
			return crashed(err)
		}
	}

	// Recorded even when the send failed: the signed payment may have reached
	// the seller. The poller resolves submitted intents either way.
	var resp idempotency.Response
	if sendErr != nil {
		resp = x.upstreamError(sendErr)
		resp = errorResponse(resp.Status, CodePaymentNotDelivered,
			"the signed payment may not have reached the seller; retry with the same Idempotency-Key to resend it",
			map[string]any{"cause": errorCode(resp), "intent_id": intentID.String()})
	} else {
		resp = passthrough(out, intentID)
		// The seller's PAYMENT-RESPONSE is a claim, not evidence: it is logged,
		// never stored as the intent's tx_hash (that is for the indexer, I4).
		if h, ok := settledTxHash(out.Header.Get(HeaderPaymentResponse)); ok {
			x.s.cfg.Log.Info("seller reports settlement", "intent", intentID, "seller_reported_tx", h)
		}
	}
	ctx, span := telemetry.Start(x.ctx, "gateway.record_submission", attribute.String("spendgate.intent_id", intentID.String()))
	err = store.InTx(ctx, x.s.cfg.DB, func(tx pgx.Tx) error {
		err := intents.Transition(ctx, tx, intentID, intents.StateAuthorized, intents.StateSubmitted)
		var conflict *intents.StateConflictError
		if errors.As(err, &conflict) { // a resumed intent is already submitted, or the poller resolved it
			err = nil
		}
		if err != nil {
			return err
		}
		if sendErr != nil {
			return x.lock.Release(ctx, tx) // the retry resends the same payment
		}
		return x.lock.Complete(ctx, tx, resp)
	})
	telemetry.End(span, err)
	countPayment("exact", sendErr)
	if err != nil {
		x.s.cfg.Log.Error("record submission", "intent", intentID, "err", err)
		// Lock left as is: it goes stale and the retry resumes this intent.
		return errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(intentID))
	}
	x.s.cfg.Log.Info("payment submitted", "agent", x.agent.ID, "intent", intentID, "seller_status", resp.Status)
	return resp
}

// countPayment counts a signed payment that was sent (or attempted).
func countPayment(scheme string, sendErr error) {
	result := "submitted"
	if sendErr != nil {
		result = "not_delivered"
	}
	telemetry.Payments.WithLabelValues(scheme, result).Inc()
}

// paymentHeader encodes the x402 v2 PaymentPayload: the authorization and
// signature built from the database, and the requirement as accepted.
func (x *exchange) paymentHeader(signed signer.Signed) (string, error) {
	acc, err := payments.LoadAccepted(x.ctx, x.s.cfg.DB, signed.Intent.ID)
	if err != nil {
		return "", err
	}
	if err := matchesIntent(acc.Requirement, signed); err != nil {
		return "", err
	}
	payload := types.PaymentPayload{
		X402Version: 2,
		Payload:     signed.Payload.ToMap(),
		Accepted:    acc.Requirement,
		Resource:    acc.Resource,
		Extensions:  acc.Extensions,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// matchesIntent: the echoed requirement and the signed authorization must
// describe the payment the intent records (I10).
func matchesIntent(acc types.PaymentRequirements, signed signer.Signed) error {
	in, a := signed.Intent, signed.Payload.Authorization
	switch {
	case acc.Scheme != in.Scheme || acc.Network != in.Network:
		return fmt.Errorf("%w: scheme/network", signer.ErrMismatch)
	case !common.IsHexAddress(acc.Asset) || common.HexToAddress(acc.Asset) != in.Asset:
		return fmt.Errorf("%w: asset", signer.ErrMismatch)
	case !common.IsHexAddress(acc.PayTo) || common.HexToAddress(acc.PayTo) != in.PayTo ||
		common.HexToAddress(a.To) != in.PayTo:
		return fmt.Errorf("%w: payee", signer.ErrMismatch)
	case acc.Amount != in.Amount.String() || a.Value != in.Amount.String():
		return fmt.Errorf("%w: amount", signer.ErrMismatch)
	}
	return nil
}

// send performs the agent's request, with PAYMENT-SIGNATURE if given.
func (x *exchange) send(paymentSignature string) (out *egress.Response, err error) {
	ctx, span := telemetry.Start(x.ctx, "gateway.send", attribute.Bool("spendgate.paid", paymentSignature != ""))
	defer func() {
		if out != nil {
			span.SetAttributes(attribute.Int("http.response.status_code", out.Status))
		}
		telemetry.End(span, err)
	}()
	req, err := x.s.cfg.Egress.NewRequest(ctx, x.req.Method, x.req.URL, []byte(x.req.Body))
	if err != nil {
		return nil, err
	}
	for k, v := range x.req.Headers {
		req.Header.Set(k, v)
	}
	if paymentSignature != "" {
		req.Header.Set(HeaderPaymentSignature, paymentSignature)
	}
	return x.s.cfg.Egress.Do(req)
}

// upstreamError maps an outbound failure to a fixed message per code. The
// details (resolved addresses, DNS and TLS errors, refused vs timed out)
// would let an agent map the internal network, so they are only logged.
func (x *exchange) upstreamError(err error) idempotency.Response {
	x.s.cfg.Log.Warn("outbound request failed", "agent", x.agent.ID, "err", err)
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(err, egress.ErrAddressBlocked):
		return errorResponse(http.StatusForbidden, CodeEgressBlocked, "the destination is not allowed", nil)
	case errors.Is(err, egress.ErrURLNotAllowed):
		return errorResponse(http.StatusBadRequest, CodeURLNotAllowed, "the URL is not allowed", nil)
	case errors.Is(err, egress.ErrResponseTooLarge):
		return errorResponse(http.StatusBadGateway, CodeResponseTooLarge, "the seller's response exceeds the size limit", nil)
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()):
		return errorResponse(http.StatusGatewayTimeout, CodeUpstreamTimeout, "the seller did not answer in time", nil)
	default:
		return errorResponse(http.StatusBadGateway, CodeUpstreamError, "the seller could not be reached", nil)
	}
}

func (x *exchange) complete(resp idempotency.Response) idempotency.Response {
	if err := x.lock.Complete(x.ctx, x.s.cfg.DB, resp); err != nil {
		x.s.cfg.Log.Error("idempotency complete", "agent", x.agent.ID, "err", err)
	}
	return resp
}

func (x *exchange) release(resp idempotency.Response) idempotency.Response {
	if err := x.lock.Release(x.ctx, x.s.cfg.DB); err != nil {
		x.s.cfg.Log.Error("idempotency release", "agent", x.agent.ID, "err", err)
	}
	return resp
}

func crashed(err error) idempotency.Response {
	return errorResponse(http.StatusInternalServerError, CodeInternal, "injected fault: "+err.Error(), nil)
}

func expired(intentID uuid.UUID, validBefore int64) idempotency.Response {
	extra := intentHeader(intentID)
	if validBefore > 0 {
		extra["valid_before"] = validBefore
	}
	return errorResponse(http.StatusGone, CodeAuthorizationExpired,
		"the payment authorization for this Idempotency-Key expired; use a new key to pay again", extra)
}

func pending(in intents.Intent, validBefore int64) idempotency.Response {
	extra := intentHeader(in.ID)
	extra["state"] = in.State
	extra["valid_before"] = validBefore
	return errorResponse(http.StatusConflict, CodePaymentPending,
		"the signed payment for this Idempotency-Key may still settle; retry later with the same key for the final state",
		extra)
}

func resolved(in intents.Intent) idempotency.Response {
	extra := intentHeader(in.ID)
	extra["state"] = in.State
	return errorResponse(http.StatusConflict, CodeIntentResolved,
		"the payment for this Idempotency-Key is already "+string(in.State), extra)
}

func approvalRequired(res payments.Reservation) idempotency.Response {
	m := res.Mandate
	extra := intentHeader(res.Intent.ID)
	extra["mandate_id"] = m.ID.String()
	extra["mandate_status"] = m.Status
	extra["expires_at"] = m.ExpiresAt.UTC().Format(time.RFC3339)
	extra["amount"] = res.Intent.Amount.String()
	extra["origin"] = m.Origin
	extra["pay_to"] = strings.ToLower(m.PayTo.Hex())
	msg := "the payment is above the mandate threshold; an operator must approve mandate " + m.ID.String() +
		", then retry with the same Idempotency-Key"
	if res.Superseded != nil {
		extra["superseded_mandate_id"] = res.Superseded.ID.String()
		msg = "the seller's requirements changed since mandate " + res.Superseded.ID.String() +
			" was requested; a new mandate " + m.ID.String() + " must be approved, then retry with the same Idempotency-Key"
	}
	r := errorResponse(http.StatusConflict, CodeApprovalRequired, msg, extra)
	r.Header.Set(HeaderMandateID, m.ID.String())
	return r
}

func mandateRejected(m mandates.Mandate) idempotency.Response {
	extra := intentHeader(m.IntentID)
	extra["mandate_id"] = m.ID.String()
	if m.DecisionNote != "" {
		extra["note"] = m.DecisionNote
	}
	return errorResponse(http.StatusForbidden, CodeMandateRejected, "an operator rejected the mandate for this payment", extra)
}

func mandateExpired(m mandates.Mandate) idempotency.Response {
	extra := intentHeader(m.IntentID)
	extra["mandate_id"] = m.ID.String()
	extra["expires_at"] = m.ExpiresAt.UTC().Format(time.RFC3339)
	return errorResponse(http.StatusGone, CodeMandateExpired,
		"the mandate for this payment expired; use a new Idempotency-Key to request a new approval", extra)
}

func intentHeader(id uuid.UUID) map[string]any {
	return map[string]any{"intent_id": id.String()}
}

// parsePaymentRequired decodes an x402 v2 PAYMENT-REQUIRED header.
func parsePaymentRequired(header string) (types.PaymentRequired, error) {
	if header == "" {
		return types.PaymentRequired{}, errors.New("missing header")
	}
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		return types.PaymentRequired{}, fmt.Errorf("not base64: %w", err)
	}
	var pr types.PaymentRequired
	if err := json.Unmarshal(raw, &pr); err != nil {
		return types.PaymentRequired{}, err
	}
	if pr.X402Version != 2 {
		return types.PaymentRequired{}, fmt.Errorf("x402Version %d is not supported", pr.X402Version)
	}
	return pr, nil
}

// settledTxHash extracts a successful settlement's transaction hash from a
// PAYMENT-RESPONSE header.
func settledTxHash(header string) (common.Hash, bool) {
	raw, err := base64.StdEncoding.DecodeString(header)
	if header == "" || err != nil {
		return common.Hash{}, false
	}
	var sr struct {
		Success     bool   `json:"success"`
		Transaction string `json:"transaction"`
	}
	if json.Unmarshal(raw, &sr) != nil || !sr.Success {
		return common.Hash{}, false
	}
	b := common.FromHex(sr.Transaction)
	if len(b) != common.HashLength {
		return common.Hash{}, false
	}
	return common.BytesToHash(b), true
}

// passthrough converts the seller's response for the agent.
func passthrough(out *egress.Response, intentID uuid.UUID) idempotency.Response {
	h := out.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	for _, k := range hopByHop {
		h.Del(k)
	}
	for k := range h {
		if strings.HasPrefix(k, "Spendgate-") || k == HeaderReplayed {
			h.Del(k)
		}
	}
	if intentID != uuid.Nil {
		h.Set(HeaderIntentID, intentID.String())
	}
	return idempotency.Response{Status: out.Status, Header: h, Body: out.Body}
}

func errorResponse(status int, code, message string, extra map[string]any) idempotency.Response {
	body := map[string]any{"error": code, "message": message}
	for k, v := range extra {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set(HeaderError, code)
	if id, ok := extra["intent_id"].(string); ok {
		h.Set(HeaderIntentID, id)
	}
	return idempotency.Response{Status: status, Header: h, Body: raw}
}

func errorCode(r idempotency.Response) string { return r.Header.Get(HeaderError) }

func writeResponse(w http.ResponseWriter, r idempotency.Response, replayed bool) {
	for k, vs := range r.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if replayed {
		w.Header().Set(HeaderReplayed, "true")
	}
	w.WriteHeader(r.Status)
	_, _ = w.Write(r.Body)
}
