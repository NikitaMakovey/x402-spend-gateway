package gateway

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	bsclient "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/client"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

// depositStrategy, the hook the SDK client calls, never sizes the deposit
// from the seller's extra.minDeposit (the SDK passes it in DepositAmount):
// a seller asking for a huge minDeposit gets 5 × the request amount, or the
// policy's deposit_amount (threat model: inflated minDeposit).
func TestDepositStrategyIgnoresSellerMinDeposit(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	huge := "1" + strings.Repeat("0", 30) // what the seller's minDeposit would make the deposit
	batch := func(fields map[string]any) policy.Rules {
		raw, err := json.Marshal(map[string]any{
			"per_payment_max": pgtest.Unlimited, "daily_max": pgtest.Unlimited,
			"origins":          []map[string]any{{"origin": "https://seller.example", "pay_to": []string{pgtest.RandomAddress().Hex()}}},
			"batch_settlement": fields,
		})
		if err != nil {
			t.Fatal(err)
		}
		r, err := policy.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, c := range []struct {
		name  string
		rules policy.Rules
		want  string
	}{
		{"no batch rules: 5 × amount", pgtest.OpenRules("https://seller.example", pgtest.RandomAddress()), "50000"},
		{"batch rules without deposit_amount: 5 × amount", batch(map[string]any{"enabled": true, "escrow_max": "1000000"}), "50000"},
		{"policy deposit_amount", batch(map[string]any{"enabled": true, "escrow_max": "1000000", "deposit_amount": "200000"}), "200000"},
		{"trimmed to escrow_max", batch(map[string]any{"enabled": true, "escrow_max": "30000"}), "30000"},
	} {
		t.Run(c.name, func(t *testing.T) {
			agent := pgtest.NewAgent(t, pool)
			pgtest.PutPolicy(t, pool, agent.ID, c.rules)
			x := &exchange{s: &Server{cfg: Config{DB: pool}}, ctx: ctx, agent: agent}
			ch := channels.Channel{AgentID: agent.ID, Network: "eip155:84532", Token: pgtest.RandomAddress()}
			res, err := x.depositStrategy(ch)(ctx, bsclient.DepositStrategyContext{
				RequestAmount: "10000", MinimumDepositAmount: "10000", DepositAmount: huge, MaxDeposit: huge,
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Skip || res.Amount != c.want {
				t.Fatalf("deposit %+v, want %s (never the seller's minDeposit %s)", res, c.want, huge)
			}
		})
	}
}
