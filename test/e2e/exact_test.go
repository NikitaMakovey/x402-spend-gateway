// Package e2e runs the x402 `exact` flow in-process: simulated chain with an
// EIP-3009 token, SDK facilitator over HTTP, SDK seller middleware and the
// SDK client. No network access is needed.
package e2e

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	x402types "github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/examples/agent"
	"github.com/NikitaMakovey/x402-spend-gateway/examples/seller"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

const price = 10_000 // 0.01 USDC

func TestExactPaymentSettlesOnchain(t *testing.T) {
	chain, url := setup(t, chainDomain)
	rec := &signatureRecorder{base: http.DefaultTransport}
	a := newAgent(t, chain, rec, price)

	agentBefore, sellerBefore := balance(t, chain, chain.Agent.Address), balance(t, chain, chain.Seller.Address)

	res, err := a.Get(t.Context(), url)
	if err != nil {
		t.Fatalf("agent get: %v", err)
	}
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Status, res.Body)
	}
	if !strings.Contains(string(res.Body), "paid content") {
		t.Fatalf("body = %s", res.Body)
	}
	s := res.Settlement
	if s == nil || !s.Success || s.Transaction == "" {
		t.Fatalf("settlement = %+v", s)
	}
	if s.Network != chain.Network || !strings.EqualFold(s.Payer, chain.Agent.Address.Hex()) {
		t.Fatalf("settlement network/payer = %s/%s", s.Network, s.Payer)
	}

	wantDelta(t, "agent", agentBefore, balance(t, chain, chain.Agent.Address), -price)
	wantDelta(t, "seller", sellerBefore, balance(t, chain, chain.Seller.Address), +price)

	nonce := authorizationNonce(t, rec.last())
	used, err := chain.USDC.AuthorizationState(nil, chain.Agent.Address, nonce)
	if err != nil || !used {
		t.Fatalf("authorizationState(agent, nonce) = %v, %v; want true", used, err)
	}

	r, err := chain.Client.TransactionReceipt(t.Context(), common.HexToHash(s.Transaction))
	if err != nil || r.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("settle tx receipt = %+v, %v", r, err)
	}
	requireSettlementLogs(t, chain, r, nonce)

	// Replay: the same PAYMENT-SIGNATURE must not buy the resource twice, and
	// nothing may reach the chain.
	t.Run("replay rejected", func(t *testing.T) {
		head := blockNumber(t, chain)
		status, hdr := sendPayment(t, url, rec.last())
		if status != http.StatusPaymentRequired {
			t.Fatalf("replay status = %d, want 402", status)
		}
		if reason := paymentRequiredError(t, hdr); reason != "invalid_exact_evm_nonce_already_used" {
			t.Fatalf("replay error = %q, want invalid_exact_evm_nonce_already_used", reason)
		}
		wantDelta(t, "agent after replay", agentBefore, balance(t, chain, chain.Agent.Address), -price)
		wantDelta(t, "seller after replay", sellerBefore, balance(t, chain, chain.Seller.Address), +price)
		if got := blockNumber(t, chain); got != head {
			t.Fatalf("block number %d -> %d: replay reached the chain", head, got)
		}
	})
}

// A signed payment altered in flight is rejected by verification, moves no
// funds and sends no transaction; the untouched original still settles.
func TestTamperedPaymentRejected(t *testing.T) {
	chain, url := setup(t, chainDomain)
	capture := &captureTransport{}
	a := newAgent(t, chain, capture, price)
	if _, err := a.Get(t.Context(), url); err != nil {
		t.Fatalf("agent get: %v", err)
	}
	original := capture.sig
	if original == "" {
		t.Fatal("agent did not sign")
	}
	agentBefore, sellerBefore := balance(t, chain, chain.Agent.Address), balance(t, chain, chain.Seller.Address)
	head := blockNumber(t, chain)

	for _, tt := range []struct {
		name   string
		mutate func(auth map[string]any, payload map[string]any)
		want   string
	}{
		{"validBefore", func(auth, _ map[string]any) {
			auth["validBefore"] = addOne(t, auth["validBefore"])
		}, "invalid_exact_evm_signature"},
		{"from", func(auth, _ map[string]any) {
			auth["from"] = chain.Seller.Address.Hex()
		}, "invalid_exact_evm_signature"},
		{"signature s byte", func(_, payload map[string]any) {
			// Flip a low bit of s: r stays a valid point, so recovery yields
			// some other address. (Flipping r may make recovery itself fail.)
			sig := common.FromHex(payload["signature"].(string))
			sig[60] ^= 0x01
			payload["signature"] = hexutil.Encode(sig)
		}, "invalid_exact_evm_signature"},
		{"value", func(auth, _ map[string]any) {
			auth["value"] = addOne(t, auth["value"])
		}, "invalid_exact_evm_payload_authorization_value_mismatch"},
		{"to", func(auth, _ map[string]any) {
			auth["to"] = chain.Facilitator.Address.Hex()
		}, "invalid_exact_evm_payload_recipient_mismatch"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status, hdr := sendPayment(t, url, tamper(t, original, tt.mutate))
			if status != http.StatusPaymentRequired {
				t.Fatalf("status = %d, want 402", status)
			}
			if reason := paymentRequiredError(t, hdr); reason != tt.want {
				t.Fatalf("error = %q, want %q", reason, tt.want)
			}
			wantDelta(t, "agent", agentBefore, balance(t, chain, chain.Agent.Address), 0)
			wantDelta(t, "seller", sellerBefore, balance(t, chain, chain.Seller.Address), 0)
			if got := blockNumber(t, chain); got != head {
				t.Fatalf("block number %d -> %d: tampered payment reached the chain", head, got)
			}
		})
	}

	// Control: the unmodified payment is still valid.
	if status, _ := sendPayment(t, url, original); status != http.StatusOK {
		t.Fatalf("original payment status = %d, want 200", status)
	}
	wantDelta(t, "seller after original", sellerBefore, balance(t, chain, chain.Seller.Address), +price)
}

// A price above the agent's per-payment cap must not get a signature.
func TestAgentRefusesPriceAboveCap(t *testing.T) {
	chain, url := setup(t, chainDomain)
	rec := &signatureRecorder{base: http.DefaultTransport}
	a := newAgent(t, chain, rec, price-1)
	before := balance(t, chain, chain.Agent.Address)

	if _, err := a.Get(t.Context(), url); err == nil {
		t.Fatal("agent paid above its cap")
	}
	if rec.last() != "" {
		t.Fatal("agent sent a PAYMENT-SIGNATURE")
	}
	wantDelta(t, "agent", before, balance(t, chain, chain.Agent.Address), 0)
}

// A seller advertising a different EIP-712 domain than the pinned one must
// not get a signature at all.
func TestAgentRefusesUnpinnedDomain(t *testing.T) {
	chain, url := setup(t, config.EIP712Domain{Name: "USD Coin", Version: "2"})
	rec := &signatureRecorder{base: http.DefaultTransport}
	a := newAgent(t, chain, rec, price)
	before := balance(t, chain, chain.Agent.Address)

	_, err := a.Get(t.Context(), url)
	var perr *x402.PaymentError
	if !errors.As(err, &perr) || perr.Code != x402.ErrCodeUnsupportedScheme {
		t.Fatalf("err = %v, want *x402.PaymentError with code %s (no acceptable requirement)", err, x402.ErrCodeUnsupportedScheme)
	}
	if rec.last() != "" {
		t.Fatal("agent sent a PAYMENT-SIGNATURE")
	}
	wantDelta(t, "agent", before, balance(t, chain, chain.Agent.Address), 0)
}

var chainDomain = config.EIP712Domain{Name: "USDC", Version: "2"}

// setup boots chain + facilitator + seller; the seller advertises sellerDomain.
func setup(t *testing.T, sellerDomain config.EIP712Domain) (*testchain.Chain, string) {
	t.Helper()
	chain := testchain.New(t)
	facilitator := x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: chain.StartFacilitator(t)})

	asset := chain.Asset()
	asset.Domain = sellerDomain
	h, err := seller.NewHandler(t.Context(), seller.Config{
		Asset:       asset,
		PayTo:       chain.Seller.Address.Hex(),
		Amount:      big.NewInt(price).String(),
		Facilitator: facilitator,
	})
	if err != nil {
		t.Fatalf("seller: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return chain, srv.URL + seller.PaidPath
}

func newAgent(t *testing.T, chain *testchain.Chain, transport http.RoundTripper, maxAmount int64) *agent.Agent {
	t.Helper()
	a, err := agent.New(agent.Config{
		PrivateKey:          chain.Agent.KeyHex(),
		Allowlist:           config.Allowlist{chain.Asset()},
		MaxAmountPerPayment: big.NewInt(maxAmount).String(),
		Transport:           transport,
	})
	if err != nil {
		t.Fatalf("agent: %v", err)
	}
	return a
}

func balance(t *testing.T, chain *testchain.Chain, addr common.Address) *big.Int {
	t.Helper()
	b, err := chain.USDC.BalanceOf(nil, addr)
	if err != nil {
		t.Fatalf("balanceOf: %v", err)
	}
	return b
}

func wantDelta(t *testing.T, who string, before, after *big.Int, want int64) {
	t.Helper()
	if got := new(big.Int).Sub(after, before); got.Cmp(big.NewInt(want)) != 0 {
		t.Fatalf("%s balance delta = %s, want %d", who, got, want)
	}
}

func authorizationNonce(t *testing.T, header string) [32]byte {
	t.Helper()
	var p x402types.PaymentPayload
	decodeHeader(t, header, &p)
	auth, _ := p.Payload["authorization"].(map[string]any)
	nonceHex, _ := auth["nonce"].(string)
	b := common.FromHex(nonceHex)
	if len(b) != 32 {
		t.Fatalf("nonce %q is not 32 bytes", nonceHex)
	}
	return [32]byte(b)
}

func blockNumber(t *testing.T, chain *testchain.Chain) uint64 {
	t.Helper()
	n, err := chain.Client.BlockNumber(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// requireSettlementLogs checks the settle receipt for the EIP-3009 events:
// AuthorizationUsed(agent, nonce) and Transfer(agent, seller, price).
func requireSettlementLogs(t *testing.T, chain *testchain.Chain, r *types.Receipt, nonce [32]byte) {
	t.Helper()
	var used, transfer int
	for _, l := range r.Logs {
		if ev, err := chain.USDC.ParseAuthorizationUsed(*l); err == nil {
			if ev.Authorizer != chain.Agent.Address || ev.Nonce != nonce {
				t.Fatalf("AuthorizationUsed(%s, %x), want (%s, %x)", ev.Authorizer, ev.Nonce, chain.Agent.Address, nonce)
			}
			used++
		}
		if ev, err := chain.USDC.ParseTransfer(*l); err == nil {
			if ev.From != chain.Agent.Address || ev.To != chain.Seller.Address || ev.Value.Cmp(big.NewInt(price)) != 0 {
				t.Fatalf("Transfer(%s, %s, %s), want (%s, %s, %d)", ev.From, ev.To, ev.Value, chain.Agent.Address, chain.Seller.Address, price)
			}
			transfer++
		}
	}
	if used != 1 || transfer != 1 {
		t.Fatalf("settle logs: %d AuthorizationUsed, %d Transfer; want 1 each", used, transfer)
	}
}

// sendPayment requests url with the given PAYMENT-SIGNATURE header and
// returns the status and response headers.
func sendPayment(t *testing.T, url, paymentSignature string) (int, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("PAYMENT-SIGNATURE", paymentSignature)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header
}

// tamper decodes a PAYMENT-SIGNATURE header, lets mutate edit the EVM payload
// and its authorization in place, and re-encodes it.
func tamper(t *testing.T, header string, mutate func(auth, payload map[string]any)) string {
	t.Helper()
	var p map[string]any
	decodeHeader(t, header, &p)
	payload, _ := p["payload"].(map[string]any)
	auth, _ := payload["authorization"].(map[string]any)
	if auth == nil {
		t.Fatalf("no payload.authorization in %v", p)
	}
	mutate(auth, payload)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func addOne(t *testing.T, v any) string {
	t.Helper()
	s, _ := v.(string)
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		t.Fatalf("not a decimal string: %v", v)
	}
	return n.Add(n, big.NewInt(1)).String()
}

func paymentRequiredError(t *testing.T, h http.Header) string {
	t.Helper()
	var pr x402types.PaymentRequired
	decodeHeader(t, h.Get("PAYMENT-REQUIRED"), &pr)
	return pr.Error
}

func decodeHeader(t *testing.T, header string, v any) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
}

// signatureRecorder remembers the last PAYMENT-SIGNATURE the agent sent.
type signatureRecorder struct {
	base http.RoundTripper
	mu   sync.Mutex
	sig  string
}

func (r *signatureRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if v := req.Header.Get("PAYMENT-SIGNATURE"); v != "" {
		r.mu.Lock()
		r.sig = v
		r.mu.Unlock()
	}
	return r.base.RoundTrip(req)
}

// captureTransport records the PAYMENT-SIGNATURE and does not forward the
// paid request, so the signed payment is never settled.
type captureTransport struct {
	sig string
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if v := req.Header.Get("PAYMENT-SIGNATURE"); v != "" {
		c.sig = v
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (r *signatureRecorder) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sig
}
