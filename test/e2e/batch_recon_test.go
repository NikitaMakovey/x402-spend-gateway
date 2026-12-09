package e2e

import (
	"context"
	"math/big"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recon"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

// Recon's channel kinds besides channel_overclaim (TestBatchSettlement-
// ChannelThroughGateway): a deposit into an agent channel that the gateway
// did not reserve is channel_unknown_deposit (with onchain_no_intent and
// wallet_balance_drift for the same authorization); an indexed channel mirror that differs
// from channels(id) at the cursor is channel_balance_drift.
func TestBatchReconChannelKinds(t *testing.T) {
	const deposit, price = 50_000, 10_000
	r := newReconEnv(t, gwOptions{
		batch: &testchain.BatchSellerOptions{Price: "10000"},
		rules: batchRules(1_000_000, deposit, 200_000),
	})
	if res := r.fetch(t, "rk-1", r.paidRequest()); res.Status != http.StatusOK {
		t.Fatalf("status %d (%s) %s", res.Status, res.errorCode(), res.Body)
	}
	r.finalizeAndIndex(t)
	requireKinds(t, r.reconcile(t, recon.Window{}))
	ch := r.onlyChannel(t)

	// channel_unknown_deposit: the agent key signs a deposit outside the
	// gateway. The ledger books nothing; recon reports the deposit, its
	// authorization (no intent signed it) and the wallet that paid it.
	bs, err := bscontract.NewBatchSettlement(channels.ContractAddress, r.chain.Client)
	if err != nil {
		t.Fatal(err)
	}
	r.chain.DepositDirect(t, bs, contractConfig(ch), ch.ID, r.chain.Agent, big.NewInt(7_000), 0x5eed)
	r.finalizeAndIndex(t)
	if got := r.onlyChannel(t); got.DepositFinal.Int64() != deposit || got.OnchainBalance.Int64() != deposit+7_000 {
		t.Fatalf("after the unknown deposit: deposit_final %s, onchain_balance %s", got.DepositFinal, got.OnchainBalance)
	}
	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep, recon.KindChannelUnknownDeposit, recon.KindOnchainNoIntent, recon.KindWalletBalanceDrift)
	for _, d := range rep.Discrepancies {
		if d.Kind == recon.KindChannelUnknownDeposit && d.Details["amount"] != "7000" {
			t.Fatalf("unknown deposit details: %+v", d.Details)
		}
	}

	// channel_balance_drift: the indexed mirror no longer matches the
	// contract (an indexer fault, injected past the guards).
	if err := pgx.BeginFunc(context.Background(), r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `UPDATE channels SET onchain_balance = onchain_balance - 1 WHERE id = $1`, ch.ID[:])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rep = r.reconcile(t, recon.Window{})
	var drift int
	for _, d := range rep.Discrepancies {
		if d.Kind == recon.KindChannelBalanceDrift {
			drift++
			if d.Details["onchain_balance"] != "57000" || d.Details["indexed_balance"] != "56999" {
				t.Fatalf("drift details: %+v", d.Details)
			}
		}
	}
	if drift != 1 {
		t.Fatalf("channel_balance_drift reported %d times: %+v", drift, rep.Discrepancies)
	}
}
