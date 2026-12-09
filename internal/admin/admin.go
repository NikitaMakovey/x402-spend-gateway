// Package admin is the operator API of the spend gateway, served on its own
// listener (ADMIN_ADDR, loopback by default), never on the agent's.
//
// Every request needs an admin key (Authorization: Bearer sga_..., stored as
// a SHA-256 hash in admin_keys). An agent API key, in Authorization or in
// X-Agent-Key, is refused with 403 (I9): agents cannot create agents, change
// any policy (their own included), approve their own mandates or read other
// agents' budgets. The agent listener has none of these routes. Admin keys
// are created, listed and revoked with `spendgate admin-key-create`,
// `admin-key-list` and `admin-key-revoke` (database access, not this API).
//
//	POST /admin/v1/agents                      create an agent, returns its API key once
//	POST /admin/v1/agents/{id}/rotate-key      new API key, the old one stops working
//	GET  /admin/v1/agents/{id}/policy          active policy version
//	PUT  /admin/v1/agents/{id}/policy          store rules as a new version
//	GET  /admin/v1/agents/{id}/policies        every policy version, newest first
//	GET  /admin/v1/agents/{id}/budget[?date=]  limits and usage for a UTC day
//	GET  /admin/v1/mandates[?status=&agent_id=&limit=]
//	GET  /admin/v1/mandates/{id}
//	POST /admin/v1/mandates/{id}/approve       {"note": "..."}
//	POST /admin/v1/mandates/{id}/reject        {"note": "..."}
//
// A mandate shows what the paid request does (method, request hash, the
// start of the body) next to what it costs. The note of a rejection is
// returned to the agent that retries the payment: it should explain the
// decision, and it must not contain anything the agent (or a seller it
// talks to) should not see.
//
// cmd/spendctl is a CLI for it (Client).
package admin

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Error codes.
const (
	CodeUnauthorized      = "unauthorized"
	CodeForbidden         = "forbidden"
	CodeBadRequest        = "bad_request"
	CodeNotFound          = "not_found"
	CodeConflict          = "conflict"
	CodeInvalidPolicy     = "invalid_policy"
	CodeNoPolicy          = "no_policy"
	CodeMandateNotPending = "mandate_not_pending"
	CodeMandateExpired    = "mandate_expired"
	CodeInternal          = "internal_error"
)

// MaxBodyBytes bounds request bodies (policies are small).
const MaxBodyBytes = 64 << 10

// Config configures a Server.
type Config struct {
	DB finality.DB
	// Now is the clock for decisions and budget days; nil means time.Now.
	Now func() time.Time
	Log *slog.Logger
	// DefaultWallet is the wallet of a new agent when the request names
	// none (the gateway's signing key).
	DefaultWallet common.Address
	// CanSign, if set, refuses agents whose wallet the gateway cannot sign
	// for.
	CanSign func(common.Address) bool
}

// Server serves the admin API.
type Server struct{ cfg Config }

// New builds a Server.
func New(cfg Config) (*Server, error) {
	if cfg.DB == nil {
		return nil, errors.New("admin: DB is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Server{cfg: cfg}, nil
}

// Handler returns the admin API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	route := func(pattern string, h func(http.ResponseWriter, *http.Request, Key)) {
		mux.Handle(pattern, s.authenticate(h))
	}
	route("POST /admin/v1/agents", s.createAgent)
	route("POST /admin/v1/agents/{id}/rotate-key", s.rotateKey)
	route("GET /admin/v1/agents/{id}/policy", s.getPolicy)
	route("PUT /admin/v1/agents/{id}/policy", s.putPolicy)
	route("GET /admin/v1/agents/{id}/policies", s.policyHistory)
	route("GET /admin/v1/agents/{id}/budget", s.getBudget)
	route("GET /admin/v1/agents/{id}/channels", s.listChannels)
	route("GET /admin/v1/mandates", s.listMandates)
	route("GET /admin/v1/mandates/{id}", s.getMandate)
	route("POST /admin/v1/mandates/{id}/approve", s.decide(mandates.StatusApproved))
	route("POST /admin/v1/mandates/{id}/reject", s.decide(mandates.StatusRejected))
	return mux
}

// authenticate resolves an admin key (Authorization: Bearer only). An agent
// key gets 403 (I9), in Authorization or in the agent API's X-Agent-Key;
// anything else 401.
func (s *Server) authenticate(h func(http.ResponseWriter, *http.Request, Key)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret := bearer(r)
		if secret == "" {
			if agentKey := strings.TrimSpace(r.Header.Get(HeaderAgentKey)); agentKey != "" {
				s.refuseAgentKey(w, r, agentKey)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="spendgate-admin"`)
			writeError(w, http.StatusUnauthorized, CodeUnauthorized, "missing admin key")
			return
		}
		hash := HashKey(secret)
		k, err := KeyByHash(r.Context(), s.cfg.DB, hash)
		switch {
		case err == nil:
			h(w, r, k)
			return
		case !errors.Is(err, ErrKeyNotFound):
			s.cfg.Log.Error("admin authenticate", "err", err)
			writeError(w, http.StatusInternalServerError, CodeInternal, "internal error")
			return
		}
		s.refuseAgentKey(w, r, secret)
	})
}

// HeaderAgentKey is the agent API's key header (gateway.HeaderAgentKey). It
// never authenticates an operator.
const HeaderAgentKey = "X-Agent-Key"

// refuseAgentKey answers a request whose key is not an admin key: 403 for an
// agent's key (the caller is authenticated, just not allowed here, I9), 401
// otherwise.
func (s *Server) refuseAgentKey(w http.ResponseWriter, r *http.Request, secret string) {
	a, err := agents.ByAPIKeyHash(r.Context(), s.cfg.DB, agents.HashAPIKey(secret))
	switch {
	case err == nil:
		s.cfg.Log.Warn("agent key used on the admin API", "agent", a.ID, "path", r.URL.Path)
		writeError(w, http.StatusForbidden, CodeForbidden, "agent keys cannot use the admin API")
	case !errors.Is(err, agents.ErrNotFound):
		s.cfg.Log.Error("admin authenticate", "err", err)
		writeError(w, http.StatusInternalServerError, CodeInternal, "internal error")
	default:
		w.Header().Set("WWW-Authenticate", `Bearer realm="spendgate-admin", error="invalid_token"`)
		writeError(w, http.StatusUnauthorized, CodeUnauthorized, "invalid admin key")
	}
}

func bearer(r *http.Request) string {
	v := r.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(v, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// AgentView is an agent as the admin API shows it.
type AgentView struct {
	ID        uuid.UUID     `json:"id"`
	Name      string        `json:"name"`
	Wallet    string        `json:"wallet"`
	Status    agents.Status `json:"status"`
	CreatedAt time.Time     `json:"created_at"`
}

func agentView(a agents.Agent) AgentView {
	return AgentView{ID: a.ID, Name: a.Name, Wallet: a.Wallet.Hex(), Status: a.Status, CreatedAt: a.CreatedAt}
}

// CreateAgentRequest is the body of POST /admin/v1/agents.
type CreateAgentRequest struct {
	Name   string `json:"name"`
	Wallet string `json:"wallet,omitempty"`
}

// AgentKey is an agent with its API key, shown once.
type AgentKey struct {
	Agent  AgentView `json:"agent"`
	APIKey string    `json:"api_key"`
}

func (s *Server) createAgent(w http.ResponseWriter, r *http.Request, k Key) {
	var req CreateAgentRequest
	if !decode(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "name is required")
		return
	}
	wallet := s.cfg.DefaultWallet
	if req.Wallet != "" {
		if !common.IsHexAddress(req.Wallet) {
			writeError(w, http.StatusBadRequest, CodeBadRequest, "wallet is not an address")
			return
		}
		wallet = common.HexToAddress(req.Wallet)
	}
	if wallet == (common.Address{}) {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "wallet is required")
		return
	}
	if s.cfg.CanSign != nil && !s.cfg.CanSign(wallet) {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "the gateway has no signing key for this wallet")
		return
	}
	key, hash, err := agents.NewAPIKey()
	if err != nil {
		s.internal(w, "create agent", err)
		return
	}
	a, err := agents.Create(r.Context(), s.cfg.DB, req.Name, hash, wallet)
	if errors.Is(err, agents.ErrDuplicate) {
		writeError(w, http.StatusConflict, CodeConflict, "the wallet already belongs to an agent")
		return
	}
	if err != nil {
		s.internal(w, "create agent", err)
		return
	}
	s.cfg.Log.Info("agent created", "agent", a.ID, "wallet", a.Wallet, "by", k.Name)
	writeJSON(w, http.StatusCreated, AgentKey{Agent: agentView(a), APIKey: key})
}

func (s *Server) rotateKey(w http.ResponseWriter, r *http.Request, k Key) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	key, hash, err := agents.NewAPIKey()
	if err != nil {
		s.internal(w, "rotate key", err)
		return
	}
	if err := agents.RotateKey(r.Context(), s.cfg.DB, a.ID, hash); err != nil {
		s.internal(w, "rotate key", err)
		return
	}
	s.cfg.Log.Info("agent key rotated", "agent", a.ID, "by", k.Name)
	writeJSON(w, http.StatusOK, AgentKey{Agent: agentView(a), APIKey: key})
}

func (s *Server) getPolicy(w http.ResponseWriter, r *http.Request, _ Key) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	v, err := policy.Active(r.Context(), s.cfg.DB, a.ID)
	if errors.Is(err, policy.ErrNoPolicy) {
		writeError(w, http.StatusNotFound, CodeNoPolicy, "the agent has no active policy")
		return
	}
	if err != nil {
		s.internal(w, "get policy", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) putPolicy(w http.ResponseWriter, r *http.Request, k Key) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "body too large or unreadable")
		return
	}
	rules, err := policy.Parse(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidPolicy, err.Error())
		return
	}
	var v policy.Version
	err = store.InTx(r.Context(), s.cfg.DB, func(tx pgx.Tx) error {
		var err error
		v, err = policy.Put(r.Context(), tx, a.ID, rules, k.Name)
		return err
	})
	if err != nil {
		s.internal(w, "put policy", err)
		return
	}
	s.cfg.Log.Info("policy stored", "agent", a.ID, "version", v.Version, "by", k.Name)
	writeJSON(w, http.StatusCreated, v)
}

// PolicyHistory is the body of GET /admin/v1/agents/{id}/policies.
type PolicyHistory struct {
	Versions []policy.Version `json:"versions"`
}

func (s *Server) policyHistory(w http.ResponseWriter, r *http.Request, _ Key) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	vs, err := policy.History(r.Context(), s.cfg.DB, a.ID)
	if err != nil {
		s.internal(w, "policy history", err)
		return
	}
	if vs == nil {
		vs = []policy.Version{}
	}
	writeJSON(w, http.StatusOK, PolicyHistory{Versions: vs})
}

func (s *Server) getBudget(w http.ResponseWriter, r *http.Request, _ Key) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	at := s.cfg.Now()
	if d := r.URL.Query().Get("date"); d != "" {
		t, err := time.Parse(time.DateOnly, d)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, "date must be YYYY-MM-DD")
			return
		}
		at = t
	}
	sum, err := budgets.Summarize(r.Context(), s.cfg.DB, a.ID, at)
	if err != nil {
		s.internal(w, "budget", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// ChannelList is the body of GET /admin/v1/agents/{id}/channels.
type ChannelList struct {
	Channels []channels.View `json:"channels"`
}

// listChannels lists the agent's batch-settlement channels (ADR-0007).
func (s *Server) listChannels(w http.ResponseWriter, r *http.Request, _ Key) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	list, err := channels.List(r.Context(), s.cfg.DB, a.ID)
	if err != nil {
		s.internal(w, "channels", err)
		return
	}
	out := ChannelList{Channels: make([]channels.View, 0, len(list))}
	for _, c := range list {
		out.Channels = append(out.Channels, channels.ViewOf(c))
	}
	writeJSON(w, http.StatusOK, out)
}

// MandateView is a mandate as the admin API shows it.
type MandateView struct {
	ID               uuid.UUID       `json:"id"`
	AgentID          uuid.UUID       `json:"agent_id"`
	IntentID         uuid.UUID       `json:"intent_id"`
	RequirementsHash string          `json:"requirements_hash"`
	MaxAmount        string          `json:"max_amount"`
	Origin           string          `json:"origin"`
	PayTo            string          `json:"pay_to"`
	Network          string          `json:"network"`
	Asset            string          `json:"asset"`
	ResourceURL      string          `json:"resource_url"`
	Method           string          `json:"method"`
	RequestHash      string          `json:"request_hash"`
	BodyPreview      string          `json:"body_preview,omitempty"`
	PolicyVersion    int             `json:"policy_version"`
	Status           mandates.Status `json:"status"`
	DecidedBy        string          `json:"decided_by,omitempty"`
	DecidedAt        *time.Time      `json:"decided_at,omitempty"`
	Note             string          `json:"note,omitempty"`
	ConsumedAt       *time.Time      `json:"consumed_at,omitempty"`
	ExpiresAt        time.Time       `json:"expires_at"`
	CreatedAt        time.Time       `json:"created_at"`
}

// MandateList is the body of GET /admin/v1/mandates.
type MandateList struct {
	Mandates []MandateView `json:"mandates"`
}

func mandateView(m mandates.Mandate) MandateView {
	return MandateView{
		ID: m.ID, AgentID: m.AgentID, IntentID: m.IntentID,
		RequirementsHash: "0x" + hex.EncodeToString(m.RequirementsHash[:]),
		MaxAmount:        m.MaxAmount.String(), Origin: m.Origin, PayTo: m.PayTo.Hex(), Network: m.Network,
		Asset: m.Asset.Hex(), ResourceURL: m.ResourceURL, Method: m.Method,
		RequestHash: "0x" + hex.EncodeToString(m.RequestHash[:]), BodyPreview: m.BodyPreview,
		PolicyVersion: m.PolicyVersion, Status: m.Status,
		DecidedBy: m.DecidedBy, DecidedAt: m.DecidedAt, Note: m.DecisionNote, ConsumedAt: m.ConsumedAt,
		ExpiresAt: m.ExpiresAt, CreatedAt: m.CreatedAt,
	}
}

func (s *Server) listMandates(w http.ResponseWriter, r *http.Request, _ Key) {
	q := r.URL.Query()
	f := mandates.Filter{Status: mandates.Status(q.Get("status"))}
	switch f.Status {
	case "", mandates.StatusPending, mandates.StatusApproved, mandates.StatusRejected, mandates.StatusExpired, mandates.StatusSuperseded:
	default:
		writeError(w, http.StatusBadRequest, CodeBadRequest, "unknown status")
		return
	}
	if v := q.Get("agent_id"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, "agent_id is not a UUID")
			return
		}
		f.AgentID = id
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 1000 {
			writeError(w, http.StatusBadRequest, CodeBadRequest, "limit must be 1-1000")
			return
		}
		f.Limit = n
	}
	list, err := mandates.List(r.Context(), s.cfg.DB, f)
	if err != nil {
		s.internal(w, "list mandates", err)
		return
	}
	out := MandateList{Mandates: make([]MandateView, 0, len(list))}
	for _, m := range list {
		out.Mandates = append(out.Mandates, mandateView(m))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getMandate(w http.ResponseWriter, r *http.Request, _ Key) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	m, err := mandates.Get(r.Context(), s.cfg.DB, id)
	if errors.Is(err, mandates.ErrNotFound) {
		writeError(w, http.StatusNotFound, CodeNotFound, "mandate not found")
		return
	}
	if err != nil {
		s.internal(w, "get mandate", err)
		return
	}
	writeJSON(w, http.StatusOK, mandateView(m))
}

// DecisionRequest is the body of approve and reject (optional).
type DecisionRequest struct {
	Note string `json:"note,omitempty"`
}

func (s *Server) decide(to mandates.Status) func(http.ResponseWriter, *http.Request, Key) {
	return func(w http.ResponseWriter, r *http.Request, k Key) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var req DecisionRequest
		if r.ContentLength != 0 && !decode(w, r, &req) {
			return
		}
		decide := mandates.Approve
		if to == mandates.StatusRejected {
			decide = mandates.Reject
		}
		m, err := decide(r.Context(), s.cfg.DB, id, k.Name, req.Note, s.cfg.Now())
		switch {
		case errors.Is(err, mandates.ErrNotFound):
			writeError(w, http.StatusNotFound, CodeNotFound, "mandate not found")
		case errors.Is(err, mandates.ErrExpired):
			writeErrorBody(w, http.StatusConflict, CodeMandateExpired, "the mandate expired before the decision",
				map[string]any{"mandate": mandateView(m)})
		case errors.Is(err, mandates.ErrNotPending):
			writeErrorBody(w, http.StatusConflict, CodeMandateNotPending, "the mandate is "+string(m.Status),
				map[string]any{"mandate": mandateView(m)})
		case err != nil:
			s.internal(w, "decide mandate", err)
		default:
			s.cfg.Log.Info("mandate decided", "mandate", m.ID, "status", m.Status, "by", k.Name)
			writeJSON(w, http.StatusOK, mandateView(m))
		}
	}
}

func (s *Server) agent(w http.ResponseWriter, r *http.Request) (agents.Agent, bool) {
	id, ok := pathID(w, r)
	if !ok {
		return agents.Agent{}, false
	}
	a, err := agents.Get(r.Context(), s.cfg.DB, id)
	if errors.Is(err, agents.ErrNotFound) {
		writeError(w, http.StatusNotFound, CodeNotFound, "agent not found")
		return agents.Agent{}, false
	}
	if err != nil {
		s.internal(w, "get agent", err)
		return agents.Agent{}, false
	}
	return a, true
}

func pathID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "id is not a UUID")
		return uuid.Nil, false
	}
	return id, true
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) internal(w http.ResponseWriter, what string, err error) {
	s.cfg.Log.Error("admin: "+what, "err", err)
	writeError(w, http.StatusInternalServerError, CodeInternal, "internal error")
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeErrorBody(w, status, code, msg, nil)
}

func writeErrorBody(w http.ResponseWriter, status int, code, msg string, extra map[string]any) {
	body := map[string]any{"error": code, "message": msg}
	for k, v := range extra {
		body[k] = v
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
