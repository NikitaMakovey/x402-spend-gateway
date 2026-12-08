package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// APIKey is the agent's gateway API key. It formats, logs and marshals as
// "[redacted]" so that it cannot end up in a log line or a tool result by
// accident; the gateway client is the only reader of the value.
type APIKey string

func (APIKey) String() string                 { return redacted }
func (k APIKey) GoString() string             { return k.String() }
func (k APIKey) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, k.String()) }
func (k APIKey) LogValue() slog.Value         { return slog.StringValue(k.String()) }
func (k APIKey) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

const redacted = "[redacted]"

// agentKeyPattern is the shape of an agent key (agents.NewAPIKey: sgk_ and
// base64url). LoadAPIKey and New refuse anything else, e.g. the wrong file.
var agentKeyPattern = regexp.MustCompile(`^sgk_[A-Za-z0-9_-]{16,}$`)

// credentialPattern matches anything shaped like a gateway API key: an agent
// key (sgk_) or an admin key (sga_) followed by 16 or more base64url
// characters. It is the gateway's own pattern (internal/gateway).
var credentialPattern = regexp.MustCompile(`sg[ka]_[A-Za-z0-9_-]{16,}`)

// Paths of the agent API this server calls. There is no admin path: the MCP
// server holds an agent key only, and the agent API has no route that
// approves or rejects a mandate.
const (
	pathFetch    = "/v1/fetch"
	pathBudget   = "/v1/budget"
	pathIntents  = "/v1/intents/"
	pathMandates = "/v1/mandates/"
)

// Gateway response headers.
const (
	headerError       = "Spendgate-Error"
	headerIntentID    = "Spendgate-Intent-Id"
	headerMandateID   = "Spendgate-Mandate-Id"
	headerReplayed    = "Idempotent-Replayed"
	headerIdempotency = "Idempotency-Key"
)

// maxGatewayResponse bounds what is read from the gateway (the gateway bounds
// the seller's response itself; this is a backstop).
const maxGatewayResponse = 16 << 20

// gatewayClient calls the gateway's agent API.
type gatewayClient struct {
	base string // scheme://host[:port][/prefix], no trailing slash
	key  APIKey
	http *http.Client
	log  *slog.Logger
}

type gatewayResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

// errUnreachable: the request may or may not have reached the gateway.
var errUnreachable = errors.New("the gateway could not be reached")

func (c *gatewayClient) do(ctx context.Context, method, path, idempotencyKey string, body any) (gatewayResponse, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return gatewayResponse{}, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return gatewayResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+string(c.key))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set(headerIdempotency, idempotencyKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// *url.Error names the gateway URL, never a header; it is logged to
		// stderr only, and the tool result says errUnreachable.
		c.log.Warn("gateway request failed", "method", method, "path", path, "err", err)
		return gatewayResponse{}, errUnreachable
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGatewayResponse))
	if err != nil {
		c.log.Warn("gateway response read failed", "method", method, "path", path, "err", err)
		return gatewayResponse{}, errUnreachable
	}
	return gatewayResponse{Status: resp.StatusCode, Header: resp.Header, Body: raw}, nil
}

// scrub removes the agent key, and anything shaped like a gateway key, from s.
func (c *gatewayClient) scrub(s string) string {
	if k := string(c.key); k != "" {
		s = strings.ReplaceAll(s, k, redacted)
	}
	return credentialPattern.ReplaceAllString(s, redacted)
}

// clean removes invisible and control characters (cleanText), then
// credentials, from s: the order that joins a key split by zero-width
// characters before it is matched. A cut must come after it.
func (c *gatewayClient) clean(s string) string {
	s, _ = cleanText(s)
	return c.scrub(s)
}

// containsCredential reports whether s carries the agent key or anything
// shaped like a gateway key.
func (c *gatewayClient) containsCredential(s string) bool {
	k := string(c.key)
	return (k != "" && strings.Contains(s, k)) || credentialPattern.MatchString(s)
}

// redactValue returns v with invisible and control characters removed from
// every string (cleanValue) and every occurrence of a credential removed from
// its JSON form. It is the last step before a value becomes a tool result:
// whatever field a string ended up in, the key does not leave the process.
// Cleaning comes first, so that a key split by zero-width characters is
// joined before it is matched. Key characters ([A-Za-z0-9_-], enforced when
// the key is loaded) are never escaped by encoding/json, so the replacement
// works on the encoded text and cannot break it. Any failure is an error: a
// zero value would read as an empty but successful result.
func redactValue[T any](c *gatewayClient, v T) (T, error) {
	var zero T
	raw, err := json.Marshal(v)
	if err != nil {
		return zero, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return zero, err
	}
	if raw, err = json.Marshal(cleanValue(generic)); err != nil {
		return zero, err
	}
	var out T
	if err := json.Unmarshal([]byte(c.scrub(string(raw))), &out); err != nil {
		return zero, err
	}
	return out, nil
}

// parseGatewayURL validates the gateway base URL. Plain http is accepted for
// loopback hosts only, unless allowInsecure: the API key travels in a header.
func parseGatewayURL(raw string, allowInsecure bool) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", errors.New("mcpserver: invalid gateway URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", errors.New("mcpserver: the gateway URL must be http or https")
	case u.Host == "":
		return "", errors.New("mcpserver: the gateway URL has no host")
	case u.User != nil:
		return "", errors.New("mcpserver: the gateway URL must not carry credentials")
	case u.RawQuery != "" || u.Fragment != "":
		return "", errors.New("mcpserver: the gateway URL must not have a query or fragment")
	case u.Scheme == "http" && !allowInsecure && !isLoopback(u.Hostname()):
		return "", errors.New("mcpserver: plain http is allowed for a loopback gateway only (the API key would travel in clear text); use https")
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/"), nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
