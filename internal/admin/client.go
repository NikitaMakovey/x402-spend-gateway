package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
)

// Client calls the admin API (cmd/spendctl, tests).
type Client struct {
	// BaseURL is the admin listener, e.g. http://127.0.0.1:8081.
	BaseURL string
	// Key is the admin key (sga_...).
	Key  string
	HTTP *http.Client
}

// APIError is a non-2xx answer.
type APIError struct {
	Status  int
	Code    string
	Message string
	Body    []byte
}

func (e *APIError) Error() string {
	return fmt.Sprintf("admin API: %d %s: %s", e.Status, e.Code, e.Message)
}

// CreateAgent registers an agent (wallet "" = the gateway's default wallet).
func (c *Client) CreateAgent(ctx context.Context, name, wallet string) (AgentKey, error) {
	var out AgentKey
	err := c.do(ctx, http.MethodPost, "/admin/v1/agents", CreateAgentRequest{Name: name, Wallet: wallet}, &out)
	return out, err
}

// RotateKey issues a new API key for the agent.
func (c *Client) RotateKey(ctx context.Context, agentID uuid.UUID) (AgentKey, error) {
	var out AgentKey
	err := c.do(ctx, http.MethodPost, "/admin/v1/agents/"+agentID.String()+"/rotate-key", nil, &out)
	return out, err
}

// PutPolicy stores raw JSON rules as the agent's new policy version.
func (c *Client) PutPolicy(ctx context.Context, agentID uuid.UUID, rules json.RawMessage) (policy.Version, error) {
	var out policy.Version
	err := c.do(ctx, http.MethodPut, "/admin/v1/agents/"+agentID.String()+"/policy", rules, &out)
	return out, err
}

// Policy returns the agent's active policy.
func (c *Client) Policy(ctx context.Context, agentID uuid.UUID) (policy.Version, error) {
	var out policy.Version
	err := c.do(ctx, http.MethodGet, "/admin/v1/agents/"+agentID.String()+"/policy", nil, &out)
	return out, err
}

// PolicyHistory returns every version of the agent's policy, newest first.
func (c *Client) PolicyHistory(ctx context.Context, agentID uuid.UUID) ([]policy.Version, error) {
	var out PolicyHistory
	err := c.do(ctx, http.MethodGet, "/admin/v1/agents/"+agentID.String()+"/policies", nil, &out)
	return out.Versions, err
}

// Budget returns the agent's budget for a UTC day (zero time: today).
func (c *Client) Budget(ctx context.Context, agentID uuid.UUID, day time.Time) (budgets.Summary, error) {
	path := "/admin/v1/agents/" + agentID.String() + "/budget"
	if !day.IsZero() {
		path += "?date=" + day.Format(time.DateOnly)
	}
	var out budgets.Summary
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// Channels lists the agent's batch-settlement channels.
func (c *Client) Channels(ctx context.Context, agentID uuid.UUID) (ChannelList, error) {
	var out ChannelList
	err := c.do(ctx, http.MethodGet, "/admin/v1/agents/"+agentID.String()+"/channels", nil, &out)
	return out, err
}

// Mandates lists mandates ("" status or uuid.Nil agent: all).
func (c *Client) Mandates(ctx context.Context, status string, agentID uuid.UUID) ([]MandateView, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if agentID != uuid.Nil {
		q.Set("agent_id", agentID.String())
	}
	path := "/admin/v1/mandates"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out MandateList
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out.Mandates, err
}

// Mandate returns one mandate.
func (c *Client) Mandate(ctx context.Context, id uuid.UUID) (MandateView, error) {
	var out MandateView
	err := c.do(ctx, http.MethodGet, "/admin/v1/mandates/"+id.String(), nil, &out)
	return out, err
}

// Approve approves a pending mandate.
func (c *Client) Approve(ctx context.Context, id uuid.UUID, note string) (MandateView, error) {
	var out MandateView
	err := c.do(ctx, http.MethodPost, "/admin/v1/mandates/"+id.String()+"/approve", DecisionRequest{Note: note}, &out)
	return out, err
}

// Reject rejects a pending mandate.
func (c *Client) Reject(ctx context.Context, id uuid.UUID, note string) (MandateView, error) {
	var out MandateView
	err := c.do(ctx, http.MethodPost, "/admin/v1/mandates/"+id.String()+"/reject", DecisionRequest{Note: note}, &out)
	return out, err
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case json.RawMessage:
		rd = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		return &APIError{Status: resp.StatusCode, Code: e.Error, Message: e.Message, Body: raw}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("admin API: decode %s %s: %w", method, path, err)
	}
	return nil
}
