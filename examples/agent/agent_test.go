package agent

import (
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
)

func TestPinnedDomainPolicy(t *testing.T) {
	amoy, _ := config.LookupAsset(config.PolygonAmoy, "")
	req := func(network, asset, name, version string, extra ...any) x402.PaymentRequirementsView {
		e := map[string]any{"name": name, "version": version}
		for i := 0; i+1 < len(extra); i += 2 {
			e[extra[i].(string)] = extra[i+1]
		}
		return types.PaymentRequirements{
			Scheme: "exact", Network: network, Asset: asset, Amount: "1", PayTo: "0x1",
			MaxTimeoutSeconds: 60, Extra: e,
		}
	}
	n, addr := string(amoy.Network), amoy.Address
	tests := []struct {
		name string
		req  x402.PaymentRequirementsView
		keep bool
	}{
		{"pinned domain", req(n, addr, "USDC", "2"), true},
		{"explicit eip3009", req(n, addr, "USDC", "2", "assetTransferMethod", "eip3009"), true},
		{"explicit authorization flow", req(n, addr, "USDC", "2", "paymentFlow", "authorization"), true},
		{"mainnet name on amoy", req(n, addr, "USD Coin", "2"), false},
		{"wrong version", req(n, addr, "USDC", "1"), false},
		{"unknown asset", req(n, "0x0000000000000000000000000000000000000001", "USDC", "2"), false},
		{"empty asset is not a wildcard", req(n, "", "USDC", "2"), false},
		{"unknown network", req("eip155:1", addr, "USDC", "2"), false},
		// Permit2 makes the SDK sign Permit2 typed data (and maybe EIP-2612 or
		// an ERC-20 approve), not an EIP-3009 authorization under the pin.
		{"permit2 with pinned name/version", req(n, addr, "USDC", "2", "assetTransferMethod", "permit2"), false},
		{"unknown transfer method", req(n, addr, "USDC", "2", "assetTransferMethod", "eip2612"), false},
		{"non-string transfer method", req(n, addr, "USDC", "2", "assetTransferMethod", 1), false},
		{"upfront flow", req(n, addr, "USDC", "2", "paymentFlow", "upfront"), false},
		{"escrow flow", req(n, addr, "USDC", "2", "paymentFlow", "escrow"), false},
	}
	policy := PinnedDomainPolicy(config.DefaultAssets)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := policy([]x402.PaymentRequirementsView{tt.req})
			if (len(got) == 1) != tt.keep {
				t.Fatalf("kept = %v, want %v", len(got) == 1, tt.keep)
			}
		})
	}
}

func TestMaxTimeoutPolicy(t *testing.T) {
	policy := MaxTimeoutPolicy(DefaultMaxTimeoutSeconds)
	for _, tt := range []struct {
		timeout int
		keep    bool
	}{
		{120, true},
		{DefaultMaxTimeoutSeconds, true},
		{DefaultMaxTimeoutSeconds + 1, false},
		{1 << 40, false},
		{0, false},
		{-1, false},
	} {
		r := types.PaymentRequirements{Scheme: "exact", MaxTimeoutSeconds: tt.timeout}
		if got := policy([]x402.PaymentRequirementsView{r}); (len(got) == 1) != tt.keep {
			t.Errorf("maxTimeoutSeconds=%d: kept = %v, want %v", tt.timeout, len(got) == 1, tt.keep)
		}
	}
}

func TestNew(t *testing.T) {
	if _, err := New(agentConfig(t, "")); err == nil {
		t.Fatal("expected error without MaxAmountPerPayment")
	}
	cfg := agentConfig(t, "10000")
	cfg.MaxTimeoutSeconds = -1
	if _, err := New(cfg); err == nil {
		t.Fatal("expected error with negative MaxTimeoutSeconds")
	}
	cfg.Allowlist = nil
	cfg.MaxTimeoutSeconds = 0
	if _, err := New(cfg); err == nil {
		t.Fatal("expected error with empty allowlist")
	}
	if _, err := New(agentConfig(t, "10000")); err != nil {
		t.Fatal(err)
	}
}

func agentConfig(t *testing.T, maxAmount string) Config {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		PrivateKey:          hexutil.Encode(crypto.FromECDSA(key)),
		Allowlist:           config.DefaultAssets,
		MaxAmountPerPayment: maxAmount,
	}
}
