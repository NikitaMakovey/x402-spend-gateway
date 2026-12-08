package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
)

// CodeNotFound: the intent or mandate does not exist or belongs to another
// agent (the two are not told apart).
const CodeNotFound = "not_found"

// IntentView is GET /v1/intents/{id}: one of the calling agent's payments.
// Amounts are decimal strings in the asset's atomic units.
type IntentView struct {
	ID          uuid.UUID     `json:"id"`
	State       intents.State `json:"state"`
	Amount      string        `json:"amount"`
	Network     string        `json:"network"`
	Asset       string        `json:"asset"`
	Origin      string        `json:"origin"`
	PayTo       string        `json:"pay_to"`
	ResourceURL string        `json:"resource_url"`
	PeriodStart string        `json:"period_start,omitempty"`
	CreatedAt   time.Time     `json:"created_at"`
	UpdatedAt   time.Time     `json:"updated_at"`
}

// AgentMandateView is GET /v1/mandates/{id}: a mandate as its own agent sees
// it. It leaves out the operator's identity and the policy version. The
// status of a pending mandate past its expiry is reported as expired (the
// recovery job records that later).
type AgentMandateView struct {
	ID          uuid.UUID       `json:"id"`
	Status      mandates.Status `json:"status"`
	IntentID    uuid.UUID       `json:"intent_id"`
	IntentState intents.State   `json:"intent_state,omitempty"`
	MaxAmount   string          `json:"max_amount"`
	Network     string          `json:"network"`
	Asset       string          `json:"asset"`
	Origin      string          `json:"origin"`
	PayTo       string          `json:"pay_to"`
	ResourceURL string          `json:"resource_url"`
	Method      string          `json:"method"`
	Note        string          `json:"note,omitempty"`
	DecidedAt   *time.Time      `json:"decided_at,omitempty"`
	ConsumedAt  *time.Time      `json:"consumed_at,omitempty"`
	ExpiresAt   time.Time       `json:"expires_at"`
	CreatedAt   time.Time       `json:"created_at"`
}

// getIntent answers one of the calling agent's intents. Read-only.
func (s *Server) getIntent(w http.ResponseWriter, r *http.Request) {
	agent, _ := r.Context().Value(agentKey{}).(agents.Agent)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeResponse(w, errorResponse(http.StatusNotFound, CodeNotFound, "intent not found", nil), false)
		return
	}
	in, err := intents.Get(r.Context(), s.cfg.DB, id)
	switch {
	case errors.Is(err, intents.ErrNotFound) || (err == nil && in.AgentID != agent.ID):
		writeResponse(w, errorResponse(http.StatusNotFound, CodeNotFound, "intent not found", nil), false)
		return
	case err != nil:
		s.cfg.Log.Error("get intent", "agent", agent.ID, "err", err)
		writeResponse(w, errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", nil), false)
		return
	}
	v := IntentView{
		ID: in.ID, State: in.State, Amount: in.Amount.String(), Network: in.Network,
		Asset: strings.ToLower(in.Asset.Hex()), Origin: in.Origin, PayTo: strings.ToLower(in.PayTo.Hex()),
		ResourceURL: in.ResourceURL, CreatedAt: in.CreatedAt, UpdatedAt: in.UpdatedAt,
	}
	if in.PeriodStart != nil {
		v.PeriodStart = in.PeriodStart.Format(time.DateOnly)
	}
	writeJSONView(w, v)
}

// getMandate answers one of the calling agent's mandates. Read-only: an
// agent can see whether a human decided, never decide itself (approve and
// reject exist only on the admin listener).
func (s *Server) getMandate(w http.ResponseWriter, r *http.Request) {
	agent, _ := r.Context().Value(agentKey{}).(agents.Agent)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeResponse(w, errorResponse(http.StatusNotFound, CodeNotFound, "mandate not found", nil), false)
		return
	}
	m, err := mandates.Get(r.Context(), s.cfg.DB, id)
	switch {
	case errors.Is(err, mandates.ErrNotFound) || (err == nil && m.AgentID != agent.ID):
		writeResponse(w, errorResponse(http.StatusNotFound, CodeNotFound, "mandate not found", nil), false)
		return
	case err != nil:
		s.cfg.Log.Error("get mandate", "agent", agent.ID, "err", err)
		writeResponse(w, errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", nil), false)
		return
	}
	v := AgentMandateView{
		ID: m.ID, Status: m.Status, IntentID: m.IntentID, MaxAmount: m.MaxAmount.String(), Network: m.Network,
		Asset: strings.ToLower(m.Asset.Hex()), Origin: m.Origin, PayTo: strings.ToLower(m.PayTo.Hex()),
		ResourceURL: m.ResourceURL, Method: m.Method, DecidedAt: m.DecidedAt, ConsumedAt: m.ConsumedAt,
		ExpiresAt: m.ExpiresAt, CreatedAt: m.CreatedAt,
	}
	if m.Status == mandates.StatusRejected {
		v.Note = m.DecisionNote // the rejection note is the agent's (README)
	}
	if m.Status == mandates.StatusPending && !s.cfg.Now().Before(m.ExpiresAt) {
		v.Status = mandates.StatusExpired
	}
	if in, err := intents.Get(r.Context(), s.cfg.DB, m.IntentID); err == nil {
		v.IntentState = in.State
	}
	writeJSONView(w, v)
}

func writeJSONView(w http.ResponseWriter, v any) {
	raw, _ := json.Marshal(v)
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	writeResponse(w, idempotency.Response{Status: http.StatusOK, Header: h, Body: raw}, false)
}
