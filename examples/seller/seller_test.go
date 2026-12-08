package seller

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	x402http "github.com/x402-foundation/x402/go/v2/http"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

func TestConfigValidate(t *testing.T) {
	amoy, _ := config.LookupAsset(config.PolygonAmoy, "")
	valid := Config{
		Asset:       amoy,
		PayTo:       "0x209693Bc6afc0C5328bA36FaF03C514EF312287C",
		Amount:      "10000",
		Facilitator: x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: "http://127.0.0.1:1"}),
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	for _, tt := range []struct {
		name   string
		mutate func(*Config)
	}{
		{"no network", func(c *Config) { c.Asset.Network = "" }},
		{"no asset", func(c *Config) { c.Asset.Address = "" }},
		{"no domain name", func(c *Config) { c.Asset.Domain.Name = "" }},
		{"no domain version", func(c *Config) { c.Asset.Domain.Version = "" }},
		{"no payTo", func(c *Config) { c.PayTo = "" }},
		{"payTo not hex", func(c *Config) { c.PayTo = "0xSellerAddress" }},
		{"payTo too short", func(c *Config) { c.PayTo = "0x209693Bc6afc0C5328bA36FaF03C514EF31228" }},
		{"payTo zero address", func(c *Config) { c.PayTo = "0x0000000000000000000000000000000000000000" }},
		{"no amount", func(c *Config) { c.Amount = "" }},
		{"no facilitator", func(c *Config) { c.Facilitator = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := valid
			tt.mutate(&c)
			if err := c.validate(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

// An unpaid request gets 402 with one `exact` requirement carrying the
// configured asset, price, payTo and EIP-712 domain in extra.
func TestUnpaidRequestGets402(t *testing.T) {
	chain := testchain.New(t)
	asset := chain.Asset()
	h, err := NewHandler(t.Context(), Config{
		Asset:       asset,
		PayTo:       chain.Seller.Address.Hex(),
		Amount:      "10000",
		Facilitator: x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: chain.StartFacilitator(t)}),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + PaidPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", resp.StatusCode)
	}
	raw, err := base64.StdEncoding.DecodeString(resp.Header.Get("PAYMENT-REQUIRED"))
	if err != nil {
		t.Fatal(err)
	}
	var pr types.PaymentRequired
	if err := json.Unmarshal(raw, &pr); err != nil {
		t.Fatal(err)
	}
	if pr.X402Version != 2 || len(pr.Accepts) != 1 {
		t.Fatalf("payment required = %+v", pr)
	}
	a := pr.Accepts[0]
	if a.Scheme != "exact" || a.Network != string(asset.Network) || !strings.EqualFold(a.Asset, asset.Address) ||
		a.Amount != "10000" || a.PayTo != chain.Seller.Address.Hex() || a.MaxTimeoutSeconds != 120 {
		t.Fatalf("accepts[0] = %+v", a)
	}
	if a.Extra["name"] != asset.Domain.Name || a.Extra["version"] != asset.Domain.Version {
		t.Fatalf("extra = %v", a.Extra)
	}
	if _, ok := a.Extra["assetTransferMethod"]; ok {
		t.Fatalf("extra.assetTransferMethod = %v, want absent (EIP-3009)", a.Extra["assetTransferMethod"])
	}

	free, err := http.Get(srv.URL + "/other")
	if err != nil {
		t.Fatal(err)
	}
	_ = free.Body.Close()
	if free.StatusCode != http.StatusNotFound {
		t.Fatalf("unprotected path status = %d, want 404", free.StatusCode)
	}
}
