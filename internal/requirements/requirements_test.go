package requirements

import (
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
)

const payTo = "0x00000000000000000000000000000000000000aa"

func amoy(t *testing.T) config.Asset {
	t.Helper()
	a, ok := config.LookupAsset(config.PolygonAmoy, "")
	if !ok {
		t.Fatal("no amoy asset")
	}
	return a
}

func valid(t *testing.T) types.PaymentRequirements {
	a := amoy(t)
	return types.PaymentRequirements{
		Scheme: "exact", Network: string(a.Network), Asset: a.Address, Amount: "10000", PayTo: payTo,
		MaxTimeoutSeconds: 120, Extra: map[string]any{"name": "USDC", "version": "2"},
	}
}

func TestCheck(t *testing.T) {
	p := Policy{Allowlist: config.DefaultAssets}
	mainnet, _ := config.LookupAsset(config.PolygonMainnet, "")
	tests := []struct {
		name   string
		mutate func(r *types.PaymentRequirements)
		reason string // substring of the refusal; "" = accepted
	}{
		{"valid", func(*types.PaymentRequirements) {}, ""},
		{"asset in upper case", func(r *types.PaymentRequirements) {
			r.Asset = strings.ToUpper(r.Asset[:2]) + strings.ToUpper(r.Asset[2:])
		}, ""},
		{"explicit eip3009 and authorization flow", func(r *types.PaymentRequirements) {
			r.Extra["assetTransferMethod"] = "eip3009"
			r.Extra["paymentFlow"] = "authorization"
		}, ""},
		{"scheme upto", func(r *types.PaymentRequirements) { r.Scheme = "upto" }, "scheme"},
		{"scheme batch-settlement", func(r *types.PaymentRequirements) { r.Scheme = "batch-settlement" }, "scheme"},
		{"foreign asset", func(r *types.PaymentRequirements) { r.Asset = "0x0000000000000000000000000000000000000001" }, "not allowlisted"},
		{"empty asset is not a wildcard", func(r *types.PaymentRequirements) { r.Asset = "" }, "not an address"},
		{"foreign network", func(r *types.PaymentRequirements) { r.Network = "eip155:1" }, "not allowlisted"},
		{"mainnet asset on amoy", func(r *types.PaymentRequirements) { r.Asset = mainnet.Address }, "not allowlisted"},
		{"foreign domain name", func(r *types.PaymentRequirements) { r.Extra["name"] = "USD Coin" }, "EIP-712 domain"},
		{"foreign domain version", func(r *types.PaymentRequirements) { r.Extra["version"] = "1" }, "EIP-712 domain"},
		{"missing domain", func(r *types.PaymentRequirements) { r.Extra = nil }, "EIP-712 domain"},
		{"permit2", func(r *types.PaymentRequirements) { r.Extra["assetTransferMethod"] = "permit2" }, "assetTransferMethod"},
		{"non-string transfer method", func(r *types.PaymentRequirements) { r.Extra["assetTransferMethod"] = 1 }, "assetTransferMethod"},
		{"upfront flow", func(r *types.PaymentRequirements) { r.Extra["paymentFlow"] = "upfront" }, "paymentFlow"},
		{"zero amount", func(r *types.PaymentRequirements) { r.Amount = "0" }, "amount"},
		{"negative amount", func(r *types.PaymentRequirements) { r.Amount = "-1" }, "amount"},
		{"fractional amount", func(r *types.PaymentRequirements) { r.Amount = "1.5" }, "amount"},
		{"hex amount", func(r *types.PaymentRequirements) { r.Amount = "0x10" }, "amount"},
		{"leading zero amount", func(r *types.PaymentRequirements) { r.Amount = "010" }, "amount"},
		{"amount above uint256", func(r *types.PaymentRequirements) { r.Amount = "1" + strings.Repeat("0", 80) }, "amount"},
		{"payTo not an address", func(r *types.PaymentRequirements) { r.PayTo = "seller" }, "payTo"},
		{"payTo zero", func(r *types.PaymentRequirements) { r.PayTo = "0x0000000000000000000000000000000000000000" }, "zero address"},
		{"maxTimeoutSeconds above cap", func(r *types.PaymentRequirements) { r.MaxTimeoutSeconds = 301 }, "above the cap"},
		{"maxTimeoutSeconds huge", func(r *types.PaymentRequirements) { r.MaxTimeoutSeconds = 1 << 40 }, "above the cap"},
		{"maxTimeoutSeconds zero", func(r *types.PaymentRequirements) { r.MaxTimeoutSeconds = 0 }, "above the cap"},
		{"maxTimeoutSeconds below facilitator minimum", func(r *types.PaymentRequirements) { r.MaxTimeoutSeconds = 5 }, "below the minimum"},
		{"maxTimeoutSeconds at cap", func(r *types.PaymentRequirements) { r.MaxTimeoutSeconds = 300 }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := valid(t)
			tt.mutate(&r)
			c, err := p.Check(r)
			if tt.reason == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				if c.Amount.String() != r.Amount || c.Window != time.Duration(r.MaxTimeoutSeconds)*time.Second {
					t.Fatalf("choice = %+v", c)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("err = %v, want it to mention %q", err, tt.reason)
			}
		})
	}
}

func TestMaxTimeoutConfigurable(t *testing.T) {
	r := valid(t) // maxTimeoutSeconds 120
	if _, err := (Policy{Allowlist: config.DefaultAssets, MaxTimeout: 60 * time.Second}).Check(r); err == nil ||
		!strings.Contains(err.Error(), "above the cap of 60") {
		t.Fatalf("err = %v, want refusal above a 60 s cap", err)
	}
	c, err := (Policy{Allowlist: config.DefaultAssets, MaxTimeout: 120 * time.Second}).Check(r)
	if err != nil || c.Window != 120*time.Second {
		t.Fatalf("choice = %+v, %v", c, err)
	}
}

// Acceptable keeps every acceptable requirement in the seller's order (the
// spend policy picks among them) and explains each refusal by its index.
func TestAcceptable(t *testing.T) {
	p := Policy{Allowlist: config.DefaultAssets}
	bad := valid(t)
	bad.Extra = map[string]any{"name": "USD Coin", "version": "2"}
	permit2 := valid(t)
	permit2.Extra = map[string]any{"name": "USDC", "version": "2", "assetTransferMethod": "permit2"}
	good := valid(t)
	good.Amount = "20000"
	other := valid(t)
	other.PayTo = "0x00000000000000000000000000000000000000b2"

	choices, rejected := p.Acceptable([]types.PaymentRequirements{bad, good, permit2, other})
	if len(choices) != 2 || choices[0].Amount.String() != "20000" ||
		choices[1].PayTo != common.HexToAddress(other.PayTo) || choices[1].Requirement.PayTo != other.PayTo {
		t.Fatalf("choices = %+v", choices)
	}
	if len(rejected) != 2 || rejected[0].Index != 0 || rejected[1].Index != 2 ||
		rejected[0].Reason == "" || rejected[1].Reason == "" {
		t.Fatalf("rejected = %+v", rejected)
	}

	choices, rejected = p.Acceptable([]types.PaymentRequirements{bad, permit2})
	if len(choices) != 0 || len(rejected) != 2 {
		t.Fatalf("none acceptable: choices %+v, rejected %+v", choices, rejected)
	}
	if choices, rejected := p.Acceptable(nil); len(choices) != 0 || len(rejected) != 0 {
		t.Fatalf("empty accepts: %+v %+v", choices, rejected)
	}
}
