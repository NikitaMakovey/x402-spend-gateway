package e2e

import (
	"encoding/json"
	"math/big"
	"net/http"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	bsserver "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/server"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recon"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

// batchRules: the seller's origin pinned to chain.Seller, channels enabled
// with a fixed deposit and an escrow cap.
func batchRules(daily, deposit, escrowMax int64) func(e *gwEnv) policy.Rules {
	return func(e *gwEnv) policy.Rules {
		raw, err := json.Marshal(map[string]any{
			"per_payment_max": "1000000", "daily_max": big.NewInt(daily).String(),
			"origins": []map[string]any{{"origin": e.origin, "pay_to": []string{e.chain.Seller.Address.Hex()}}},
			"batch_settlement": map[string]any{
				"enabled": true, "deposit_amount": big.NewInt(deposit).String(), "escrow_max": big.NewInt(escrowMax).String(),
			},
		})
		if err != nil {
			panic(err)
		}
		r, err := policy.Parse(raw)
		if err != nil {
			panic(err)
		}
		return r
	}
}

func (e *gwEnv) onlyChannel(t *testing.T) channels.Channel {
	t.Helper()
	list, err := channels.List(t.Context(), e.pool, e.agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("channels = %d, want 1", len(list))
	}
	return list[0]
}

func (e *gwEnv) requireEscrow(t *testing.T, ch channels.Channel, escrow, held int64) {
	t.Helper()
	for _, c := range []struct {
		code string
		want int64
	}{{ledger.EscrowAccount(ch.ID), escrow}, {ledger.EscrowHeldAccount(ch.ID), held}} {
		got, err := ledger.Balance(t.Context(), e.pool, c.code, e.asset)
		if err != nil {
			t.Fatal(err)
		}
		// Asset accounts carry debit balances.
		if got.Cmp(big.NewInt(c.want)) != 0 {
			t.Fatalf("%s = %s, want %d", c.code, got, c.want)
		}
	}
	if tb, err := ledger.TrialBalance(t.Context(), e.pool, e.asset); err != nil || tb.Sign() != 0 {
		t.Fatalf("trial balance = %s, %v", tb, err)
	}
	if d, err := budgets.Reconcile(t.Context(), e.pool, e.agent.ID); err != nil || len(d) != 0 {
		t.Fatalf("budget drift: %+v, %v", d, err)
	}
}

// A channel end to end through the gateway, on the official contract: the
// first request deposits and signs a voucher, the next ones sign vouchers
// only; the seller claims and settles through the SDK manager; the indexer
// books the deposit and the claim, budgets follow the ceiling increments,
// and recon stays clean. A voucher signed outside the gateway (the agent
// key used elsewhere) and claimed onchain is a channel_overclaim.
func TestBatchSettlementChannelThroughGateway(t *testing.T) {
	const deposit, price = 50_000, 10_000
	r := newReconEnv(t, gwOptions{
		batch: &testchain.BatchSellerOptions{Price: "10000"},
		rules: batchRules(1_000_000, deposit, 200_000),
	})
	before := balance(t, r.chain, r.chain.Agent.Address)

	for i, key := range []string{"bs-1", "bs-2", "bs-3"} {
		res := r.fetch(t, key, r.paidRequest())
		if res.Status != http.StatusOK {
			t.Fatalf("%s: status %d (%s), body %s", key, res.Status, res.errorCode(), res.Body)
		}
		// Same key: the stored response, no new voucher.
		if again := r.fetch(t, key, r.paidRequest()); again.Status != http.StatusOK {
			t.Fatalf("%s replay: %d", key, again.Status)
		}
		ch := r.onlyChannel(t)
		if ch.SignedCeiling.Int64() != int64(price*(i+1)) || ch.DepositReserved.Int64() != deposit {
			t.Fatalf("after %s: ceiling %s, reserved %s", key, ch.SignedCeiling, ch.DepositReserved)
		}
	}
	ch := r.onlyChannel(t)
	// The deposit left the wallet in the ledger; 30000 is held against the
	// vouchers, 20000 is escrow.
	r.requireEscrow(t, ch, deposit-3*price, 3*price)
	b, err := budgets.Get(t.Context(), r.pool, r.agent.ID, budgets.Period(r.gwClock.Now()))
	if err != nil || b.Held.Int64() != 3*price || b.Spent.Sign() != 0 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
	wantDelta(t, "agent", before, balance(t, r.chain, r.chain.Agent.Address), -deposit)

	// Finalized: the indexer matches the deposit; recon is clean (wallet,
	// deposit authorization, channel state).
	r.finalizeAndIndex(t)
	if ch = r.onlyChannel(t); ch.DepositFinal.Int64() != deposit {
		t.Fatalf("deposit_final = %s", ch.DepositFinal)
	}
	requireKinds(t, r.reconcile(t, recon.Window{}))

	// The seller claims and settles; the claim is booked escrow -> expense.
	if _, err := r.batchSeller.Manager.Claim(t.Context(), &bsserver.ClaimOptions{}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := r.batchSeller.Manager.Settle(t.Context()); err != nil {
		t.Fatalf("settle: %v", err)
	}
	r.finalizeAndIndex(t)
	if ch = r.onlyChannel(t); ch.Claimed.Int64() != 3*price {
		t.Fatalf("claimed = %s", ch.Claimed)
	}
	r.requireEscrow(t, ch, deposit-3*price, 0)
	if b, err = budgets.Get(t.Context(), r.pool, r.agent.ID, budgets.Period(r.gwClock.Now())); err != nil ||
		b.Spent.Int64() != 3*price || b.Held.Sign() != 0 {
		t.Fatalf("budget after claim = %+v, %v", b, err)
	}
	var settled int
	if err := r.pool.QueryRow(t.Context(), `SELECT count(*) FROM payment_intents WHERE agent_id = $1 AND state = 'settled'`,
		r.agent.ID).Scan(&settled); err != nil || settled != 3 {
		t.Fatalf("settled intents = %d, %v", settled, err)
	}
	requireKinds(t, r.reconcile(t, recon.Window{}))

	// Overclaim: a voucher for 40000 signed with the agent key outside the
	// gateway, claimed by the receiver.
	bs, err := bscontract.NewBatchSettlement(channels.ContractAddress, r.chain.Client)
	if err != nil {
		t.Fatal(err)
	}
	sig := r.chain.SignVoucher(t, r.chain.Agent, ch.ID, big.NewInt(4*price))
	r.chain.ClaimDirect(t, bs, contractConfig(ch), big.NewInt(4*price), big.NewInt(4*price), sig)
	st, err := bs.Channels(&bind.CallOpts{}, ch.ID)
	if err != nil || st.TotalClaimed.Int64() != 4*price {
		t.Fatalf("onchain after the direct claim: %+v, %v", st, err)
	}
	r.finalizeAndIndex(t)
	// The ledger never books more than the gateway signed.
	if ch = r.onlyChannel(t); ch.Claimed.Int64() != 3*price {
		t.Fatalf("claimed after overclaim = %s", ch.Claimed)
	}
	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep, recon.KindChannelOverclaim)
	if got := rep.Discrepancies[0].Details["overclaim"]; got != big.NewInt(price).String() {
		t.Fatalf("overclaim = %v", got)
	}

	// The operator's view.
	list, err := r.admin.Channels(t.Context(), r.agent.ID)
	if err != nil || len(list.Channels) != 1 {
		t.Fatalf("admin channels: %+v, %v", list, err)
	}
	if v := list.Channels[0]; v.Claimed != "30000" || v.Escrow != "20000" || v.Held != "0" || v.OnchainTotalClaimed != "40000" {
		t.Fatalf("admin channel view: %+v", v)
	}
}

func contractConfig(ch channels.Channel) bscontract.X402BatchSettlementChannelConfig {
	return bscontract.X402BatchSettlementChannelConfig{
		Payer: ch.Payer, PayerAuthorizer: ch.PayerAuthorizer, Receiver: ch.Receiver,
		ReceiverAuthorizer: ch.ReceiverAuthorizer, Token: ch.Token, WithdrawDelay: big.NewInt(int64(ch.WithdrawDelay)),
		Salt: ch.Salt,
	}
}

// A seller offering `exact` first and batch-settlement second: with
// batch_settlement enabled (prefer defaults to true) the gateway opens a
// channel; without it the exact path is used, unchanged.
func TestBatchSettlementChoiceFollowsPolicy(t *testing.T) {
	opts := &testchain.BatchSellerOptions{Price: "10000", ExactFirst: true}
	t.Run("enabled", func(t *testing.T) {
		e := newGateway(t, gwOptions{batch: opts, rules: batchRules(1_000_000, 50_000, 200_000)})
		if res := e.fetch(t, "k", e.paidRequest()); res.Status != http.StatusOK {
			t.Fatalf("status %d (%s) %s", res.Status, res.errorCode(), res.Body)
		}
		if ch := e.onlyChannel(t); ch.SignedCeiling.Int64() != 10_000 {
			t.Fatalf("ceiling %s", ch.SignedCeiling)
		}
	})
	t.Run("not enabled", func(t *testing.T) {
		e := newGateway(t, gwOptions{batch: opts, rules: func(e *gwEnv) policy.Rules {
			raw, _ := json.Marshal(map[string]any{
				"per_payment_max": "1000000", "daily_max": "1000000",
				"origins": []map[string]any{{"origin": e.origin, "pay_to": []string{e.chain.Seller.Address.Hex()}}},
			})
			r, err := policy.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}})
		if res := e.fetch(t, "k", e.paidRequest()); res.Status != http.StatusOK {
			t.Fatalf("status %d (%s) %s", res.Status, res.errorCode(), res.Body)
		}
		if list, err := channels.List(t.Context(), e.pool, e.agent.ID); err != nil || len(list) != 0 {
			t.Fatalf("channels %d, %v", len(list), err)
		}
		if in, auth := e.onlyIntent(t); in.Scheme != "exact" || auth.Signature == nil {
			t.Fatalf("intent %s, signed %v", in.Scheme, auth.Signature != nil)
		}
	})
}
