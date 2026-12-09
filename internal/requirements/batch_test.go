package requirements

import (
	"strings"
	"testing"

	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
)

const authorizer = "0x00000000000000000000000000000000000000bb"

func validBatch(t *testing.T) types.PaymentRequirements {
	r := valid(t)
	r.Scheme = SchemeBatch
	r.Extra = map[string]any{"name": "USDC", "version": "2", "receiverAuthorizer": authorizer, "withdrawDelay": float64(900)}
	return r
}

func TestCheckBatch(t *testing.T) {
	p := Policy{Allowlist: config.DefaultAssets, BatchSettlement: true}
	tests := []struct {
		name   string
		mutate func(r *types.PaymentRequirements)
		reason string // substring of the refusal; "" = accepted
	}{
		{"valid", func(*types.PaymentRequirements) {}, ""},
		{"int withdrawDelay", func(r *types.PaymentRequirements) { r.Extra["withdrawDelay"] = 86400 }, ""},
		{"voucherManager server", func(r *types.PaymentRequirements) { r.Extra["voucherManager"] = "server" }, ""},
		{"minDeposit", func(r *types.PaymentRequirements) { r.Extra["minDeposit"] = "50000" }, ""},
		{"amount above uint128", func(r *types.PaymentRequirements) {
			r.Amount = "340282366920938463463374607431768211456"
		}, "uint128"},
		{"amount not canonical", func(r *types.PaymentRequirements) { r.Amount = "010000" }, "uint128"},
		{"no receiverAuthorizer", func(r *types.PaymentRequirements) { delete(r.Extra, "receiverAuthorizer") }, "receiverAuthorizer"},
		{"zero receiverAuthorizer", func(r *types.PaymentRequirements) {
			r.Extra["receiverAuthorizer"] = "0x0000000000000000000000000000000000000000"
		}, "receiverAuthorizer"},
		{"withdrawDelay too short", func(r *types.PaymentRequirements) { r.Extra["withdrawDelay"] = 899 }, "withdrawDelay"},
		{"withdrawDelay too long", func(r *types.PaymentRequirements) { r.Extra["withdrawDelay"] = 2592001 }, "withdrawDelay"},
		{"withdrawDelay fractional", func(r *types.PaymentRequirements) { r.Extra["withdrawDelay"] = 900.5 }, "withdrawDelay"},
		{"withdrawDelay string", func(r *types.PaymentRequirements) { r.Extra["withdrawDelay"] = "900" }, "withdrawDelay"},
		{"client voucher manager", func(r *types.PaymentRequirements) { r.Extra["voucherManager"] = "client" }, "voucherManager"},
		{"refundAuthorizer", func(r *types.PaymentRequirements) { r.Extra["refundAuthorizer"] = authorizer }, "refundAuthorizer"},
		{"minDeposit below amount", func(r *types.PaymentRequirements) { r.Extra["minDeposit"] = "9999" }, "minDeposit"},
		{"minDeposit number", func(r *types.PaymentRequirements) { r.Extra["minDeposit"] = 50000 }, "minDeposit"},
		{"unknown asset", func(r *types.PaymentRequirements) { r.Asset = "0x00000000000000000000000000000000000000cc" }, "allowlist"},
		{"zero payTo", func(r *types.PaymentRequirements) { r.PayTo = "0x0000000000000000000000000000000000000000" }, "payTo"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := validBatch(t)
			tc.mutate(&r)
			c, err := p.Check(r)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				if !c.IsBatch() || !strings.EqualFold(c.Batch.ReceiverAuthorizer.Hex(), authorizer) {
					t.Fatalf("choice %+v", c.Batch)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("err = %v, want %q", err, tc.reason)
			}
		})
	}
}

// Without the gateway flag a batch-settlement requirement is refused like
// any unknown scheme: the exact path is unchanged.
func TestCheckBatchDisabled(t *testing.T) {
	_, err := Policy{Allowlist: config.DefaultAssets}.Check(validBatch(t))
	if err == nil || !strings.Contains(err.Error(), "scheme") {
		t.Fatalf("err = %v", err)
	}
}
