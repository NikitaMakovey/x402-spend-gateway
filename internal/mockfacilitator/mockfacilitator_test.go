package mockfacilitator_test

import (
	"bytes"
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	x402http "github.com/x402-foundation/x402/go/v2/http"

	"github.com/NikitaMakovey/x402-spend-gateway/examples/agent"
	"github.com/NikitaMakovey/x402-spend-gateway/examples/seller"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mockfacilitator"
)

// sigRecorder keeps the last PAYMENT-SIGNATURE the agent sent.
type sigRecorder struct {
	mu   sync.Mutex
	last string
}

func (r *sigRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if v := req.Header.Get("PAYMENT-SIGNATURE"); v != "" {
		r.mu.Lock()
		r.last = v
		r.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(req)
}

// The SDK agent pays the SDK seller through the mock facilitator, and the
// same signed payment cannot be used twice.
func TestPaysOnceWithoutAChain(t *testing.T) {
	asset := config.Asset{Network: "eip155:31337", Address: "0x00000000000000000000000000000000000a55e7",
		Domain: config.EIP712Domain{Name: "USD Coin", Version: "2"}}
	f, signer, err := mockfacilitator.New(asset.Network, common.HexToAddress(asset.Address))
	if err != nil {
		t.Fatal(err)
	}
	fac := httptest.NewServer(mockfacilitator.Handler(f))
	defer fac.Close()
	h, err := seller.NewHandler(t.Context(), seller.Config{Asset: asset, PayTo: "0x000000000000000000000000000000000000beef",
		Amount: "1000", Facilitator: x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: fac.URL})})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	key, _ := crypto.GenerateKey()
	rec := &sigRecorder{}
	a, err := agent.New(agent.Config{PrivateKey: common.Bytes2Hex(crypto.FromECDSA(key)), Allowlist: config.Allowlist{asset},
		MaxAmountPerPayment: "1000", Transport: rec})
	if err != nil {
		t.Fatal(err)
	}
	res, err := a.Get(t.Context(), srv.URL+seller.PaidPath)
	if err != nil || res.Status != http.StatusOK || !strings.Contains(string(res.Body), "paid content") {
		t.Fatalf("paid get = %+v, %v", res, err)
	}
	if res.Settlement == nil || !res.Settlement.Success || signer.Settled.Load() != 1 {
		t.Fatalf("settlement = %+v, settled %d", res.Settlement, signer.Settled.Load())
	}

	// Replay of the same PAYMENT-SIGNATURE: 402, nothing settled.
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+seller.PaidPath, nil)
	req.Header.Set("PAYMENT-SIGNATURE", rec.last)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired || signer.Settled.Load() != 1 {
		t.Fatalf("replay = %d, settled %d", resp.StatusCode, signer.Settled.Load())
	}

	// Nothing else is emulated: unknown reads fail loudly.
	if _, err := signer.ReadContract(t.Context(), asset.Address, nil, "permit"); err == nil {
		t.Fatal("unsupported read succeeded")
	}
	if bal, _ := signer.GetBalance(t.Context(), "", ""); bal.Cmp(big.NewInt(0)) <= 0 {
		t.Fatal("balance not unlimited")
	}
	if code, _ := signer.GetCode(t.Context(), common.BytesToAddress(bytes.Repeat([]byte{1}, 20)).Hex()); len(code) != 0 {
		t.Fatal("a payer has code")
	}
}
