package gateway

import (
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
)

func b64(v any) string {
	raw, _ := json.Marshal(v)
	return base64.StdEncoding.EncodeToString(raw)
}

func TestParsePaymentRequired(t *testing.T) {
	valid := types.PaymentRequired{X402Version: 2, Accepts: []types.PaymentRequirements{{
		Scheme: "exact", Network: "eip155:80002", Asset: "0x1", Amount: "1", PayTo: "0x2", MaxTimeoutSeconds: 60,
	}}}
	if pr, err := parsePaymentRequired(b64(valid)); err != nil || len(pr.Accepts) != 1 {
		t.Fatalf("valid: %+v, %v", pr, err)
	}
	v1 := valid
	v1.X402Version = 1
	badNetwork := valid
	badNetwork.Accepts = []types.PaymentRequirements{{Scheme: "exact", Network: "polygon-amoy"}}
	for name, h := range map[string]string{
		"missing":     "",
		"not base64":  "%%%",
		"not json":    base64.StdEncoding.EncodeToString([]byte("nope")),
		"v1":          b64(v1),
		"bad network": b64(badNetwork),
	} {
		if _, err := parsePaymentRequired(h); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSettledTxHash(t *testing.T) {
	hash := "0x" + strings.Repeat("ab", 32)
	if h, ok := settledTxHash(b64(map[string]any{"success": true, "transaction": hash})); !ok || h != common.HexToHash(hash) {
		t.Fatalf("success: %s %v", h, ok)
	}
	for _, h := range []string{
		"", "%%%",
		b64(map[string]any{"success": false, "transaction": hash}),
		b64(map[string]any{"success": true, "transaction": "0x1234"}),
	} {
		if _, ok := settledTxHash(h); ok {
			t.Errorf("%q accepted", h)
		}
	}
}

func TestPassthroughStripsHeaders(t *testing.T) {
	h := http.Header{}
	for _, k := range []string{"Connection", "Transfer-Encoding", "Content-Length", "Spendgate-Intent-Id", "Spendgate-Error", "Idempotent-Replayed"} {
		h.Set(k, "seller")
	}
	h.Set("Content-Type", "application/json")
	h.Set(HeaderPaymentResponse, "abc")
	id := uuid.New()
	r := passthrough(&egress.Response{Status: 200, Header: h, Body: []byte("x")}, id)
	for _, k := range []string{"Connection", "Transfer-Encoding", "Content-Length", "Spendgate-Error", "Idempotent-Replayed"} {
		if r.Header.Get(k) != "" {
			t.Errorf("%s forwarded", k)
		}
	}
	if r.Header.Get(HeaderIntentID) != id.String() || r.Header.Get("Content-Type") != "application/json" ||
		r.Header.Get(HeaderPaymentResponse) != "abc" {
		t.Fatalf("headers = %v", r.Header)
	}
}

func TestRequestHash(t *testing.T) {
	base := FetchRequest{Method: "GET", URL: "https://s.example/x", Headers: map[string]string{"A": "1"}}
	same := FetchRequest{Method: "GET", URL: "https://s.example/x", Headers: map[string]string{"A": "1"}}
	if base.hash() != same.hash() {
		t.Fatal("equal requests hash differently")
	}
	for _, other := range []FetchRequest{
		{Method: "POST", URL: base.URL, Headers: base.Headers},
		{Method: "GET", URL: base.URL + "y", Headers: base.Headers},
		{Method: "GET", URL: base.URL, Headers: map[string]string{"A": "2"}},
		{Method: "GET", URL: base.URL, Headers: base.Headers, Body: "b"},
	} {
		if other.hash() == base.hash() {
			t.Errorf("%+v hashes like the base request", other)
		}
	}
}

func TestMatchesIntent(t *testing.T) {
	payTo := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	token := common.HexToAddress("0x00000000000000000000000000000000000000bb")
	in := intents.Intent{Scheme: "exact", Network: "eip155:1", Asset: token, PayTo: payTo, Amount: big.NewInt(10)}
	signed := signer.Signed{Intent: in, Payload: evm.ExactEIP3009Payload{Authorization: evm.ExactEIP3009Authorization{
		To: payTo.Hex(), Value: "10",
	}}}
	acc := types.PaymentRequirements{Scheme: "exact", Network: "eip155:1", Asset: token.Hex(), Amount: "10", PayTo: payTo.Hex()}
	if err := matchesIntent(acc, signed); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*types.PaymentRequirements, *signer.Signed){
		"network": func(a *types.PaymentRequirements, _ *signer.Signed) { a.Network = "eip155:2" },
		"asset":   func(a *types.PaymentRequirements, _ *signer.Signed) { a.Asset = payTo.Hex() },
		"payTo":   func(a *types.PaymentRequirements, _ *signer.Signed) { a.PayTo = token.Hex() },
		"amount":  func(a *types.PaymentRequirements, _ *signer.Signed) { a.Amount = "11" },
		"auth to": func(_ *types.PaymentRequirements, s *signer.Signed) { s.Payload.Authorization.To = token.Hex() },
		"value":   func(_ *types.PaymentRequirements, s *signer.Signed) { s.Payload.Authorization.Value = "11" },
	} {
		a, s := acc, signed
		mutate(&a, &s)
		if err := matchesIntent(a, s); err == nil {
			t.Errorf("%s mismatch accepted", name)
		}
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
}

func TestDepositSize(t *testing.T) {
	n := func(v int64) *big.Int { return big.NewInt(v) }
	for _, c := range []struct {
		name                         string
		minimum, request, want, room *big.Int
		out                          int64
	}{
		// The seller's extra.minDeposit is not an input: a seller asking for a
		// huge minDeposit gets 5 × amount (or the policy's deposit_amount).
		{"default 5x amount", n(10_000), n(10_000), nil, nil, 50_000},
		{"minimum above 5x", n(80_000), n(10_000), nil, nil, 80_000},
		{"policy deposit_amount", n(10_000), n(10_000), n(1_000_000), nil, 1_000_000},
		{"policy below minimum", n(30_000), n(10_000), n(20_000), nil, 30_000},
		{"trimmed to escrow room", n(10_000), n(10_000), n(1_000_000), n(400_000), 400_000},
		{"room below minimum: untouched, the reservation refuses", n(10_000), n(10_000), nil, n(5_000), 50_000},
		{"unparsable request amount", n(10_000), nil, nil, nil, 10_000},
	} {
		if got := depositSize(c.minimum, c.request, c.want, c.room); got.Cmp(n(c.out)) != 0 {
			t.Errorf("%s: %s, want %d", c.name, got, c.out)
		}
	}
}
