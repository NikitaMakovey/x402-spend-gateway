package testchain

import (
	"context"
	"encoding/hex"
	"io"
	"math/big"
	"net/http"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/crypto"
	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	bsclient "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/client"
	bsserver "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/server"
	evmsigners "github.com/x402-foundation/x402/go/v2/signers/evm"
)

// TestBatchSettlementSDKRoundTrip pays a batch-settlement seller with the
// SDK client (deposit, then vouchers), claims and settles through the SDK
// channel manager, and checks the contract state.
func TestBatchSettlementSDKRoundTrip(t *testing.T) {
	c := New(t)
	bs := c.DeployBatchSettlement(t)
	c.DeployBatchSettlement(t) // idempotent
	seller := c.StartBatchSeller(t, BatchSellerOptions{Price: "10000"})

	signer, err := evmsigners.NewClientSignerFromPrivateKey(hex.EncodeToString(crypto.FromECDSA(c.Agent.Key)))
	if err != nil {
		t.Fatal(err)
	}
	scheme := bsclient.NewBatchSettlementEvmScheme(signer, &bsclient.BatchSettlementEvmSchemeOptions{
		DepositStrategy: func(context.Context, bsclient.DepositStrategyContext) (bsclient.DepositStrategyResult, error) {
			return bsclient.DepositStrategyResult{Amount: "50000"}, nil
		},
	})
	client := x402.Newx402Client(x402.WithSpendControlsDisabled()).Register(c.Network, scheme)
	hc := x402http.WrapHTTPClientWithPayment(&http.Client{}, x402http.Newx402HTTPClient(client))
	for i := range 3 {
		resp, err := hc.Get(seller.URL + "/paid/x")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, body)
		}
	}
	res, err := seller.Manager.Claim(t.Context(), &bsserver.ClaimOptions{})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("claim: nothing claimed")
	}
	if _, err := seller.Manager.Settle(t.Context()); err != nil {
		t.Fatalf("settle: %v", err)
	}
	ids := c.ChannelIDs(t, bs)
	if len(ids) != 1 {
		t.Fatalf("channels: %d", len(ids))
	}
	st, err := bs.Channels(&bind.CallOpts{}, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if st.Balance.Cmp(big.NewInt(50000)) != 0 || st.TotalClaimed.Cmp(big.NewInt(30000)) != 0 {
		t.Fatalf("channel: balance %s claimed %s", st.Balance, st.TotalClaimed)
	}
	got, err := c.USDC.BalanceOf(&bind.CallOpts{}, c.Seller.Address)
	if err != nil {
		t.Fatal(err)
	}
	if got.Cmp(big.NewInt(30000)) != 0 {
		t.Fatalf("seller balance %s", got)
	}
}
