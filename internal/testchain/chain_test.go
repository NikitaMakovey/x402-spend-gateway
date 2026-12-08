package testchain

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
)

func TestNewDeploysToken(t *testing.T) {
	c := New(t, WithChainID(31337), WithAgentFunds(42))

	id, err := c.Client.ChainID(t.Context())
	if err != nil || id.Int64() != 31337 {
		t.Fatalf("chain id = %v, %v", id, err)
	}
	if c.Network != "eip155:31337" {
		t.Fatalf("network = %s", c.Network)
	}
	name, _ := c.USDC.Name(nil)
	version, _ := c.USDC.Version(nil)
	decimals, _ := c.USDC.Decimals(nil)
	if name != "USDC" || version != "2" || decimals != 6 {
		t.Fatalf("token = %q/%q/%d", name, version, decimals)
	}
	if bal, _ := c.USDC.BalanceOf(nil, c.Agent.Address); bal.Int64() != 42 {
		t.Fatalf("agent balance = %v", bal)
	}
	if a := c.Asset(); a.Network != c.Network || a.Address != strings.ToLower(c.Token.Hex()) {
		t.Fatalf("asset = %+v", a)
	}
}

// The SDK diagnoses failed simulations through Multicall3 at its canonical
// address; it must be present in genesis.
func TestMulticall3InGenesis(t *testing.T) {
	c := New(t)
	code, err := c.Client.CodeAt(t.Context(), common.HexToAddress(evm.MULTICALL3Address), nil)
	if err != nil || crypto.Keccak256Hash(code) != common.HexToHash("0xd5c15df687b16f2ff992fc8d767b4216323184a2bbc6ee2f9c398c318e770891") {
		t.Fatalf("multicall3 code hash mismatch (err=%v)", err)
	}

	signer := NewFacilitatorSigner(c.Client, c.Facilitator.Key, c.ChainID)
	token := c.Token.Hex()
	res, err := evm.Multicall(t.Context(), signer, []evm.MulticallCall{
		{Address: token, ABI: evm.ERC20BalanceOfABI, FunctionName: "balanceOf", Args: []any{c.Agent.Address}},
		{Address: token, ABI: evm.ERC20NameABI, FunctionName: "name"},
		{Address: token, ABI: evm.AuthorizationStateABI, FunctionName: evm.FunctionAuthorizationState, Args: []any{c.Agent.Address, [32]byte{1}}},
	})
	if err != nil {
		t.Fatalf("multicall: %v", err)
	}
	if bal, ok := res[0].Result.(*big.Int); !ok || bal.Int64() != DefaultAgentFunds {
		t.Fatalf("balanceOf = %v", res[0].Result)
	}
	if res[1].Result != "USDC" || res[2].Result != false {
		t.Fatalf("name/authorizationState = %v/%v", res[1].Result, res[2].Result)
	}
}

// cancelAuthorization burns a nonce: it emits AuthorizationCanceled, and a
// later transfer or cancel with that nonce reverts onchain.
func TestCancelAuthorization(t *testing.T) {
	c := New(t)
	nonce := [32]byte{7}
	hash, err := evm.HashTypedData(
		evm.TypedDataDomain{Name: "USDC", Version: "2", ChainID: c.ChainID, VerifyingContract: c.Token.Hex()},
		map[string][]evm.TypedDataField{"CancelAuthorization": {
			{Name: "authorizer", Type: "address"},
			{Name: "nonce", Type: "bytes32"},
		}},
		"CancelAuthorization",
		map[string]any{"authorizer": c.Agent.Address.Hex(), "nonce": nonce[:]},
	)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := crypto.Sign(hash, c.Agent.Key)
	if err != nil {
		t.Fatal(err)
	}
	v, r, s := sig[64]+27, [32]byte(sig[:32]), [32]byte(sig[32:64])
	auth, _ := bind.NewKeyedTransactorWithChainID(c.Facilitator.Key, c.ChainID)
	tx, err := c.USDC.CancelAuthorization(auth, c.Agent.Address, nonce, v, r, s)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	c.requireSuccess(t, tx)
	rcpt, err := c.Client.TransactionReceipt(t.Context(), tx.Hash())
	if err != nil {
		t.Fatal(err)
	}
	canceled := false
	for _, l := range rcpt.Logs {
		if ev, err := c.USDC.ParseAuthorizationCanceled(*l); err == nil {
			canceled = ev.Authorizer == c.Agent.Address && ev.Nonce == nonce
		}
	}
	if !canceled {
		t.Fatal("no AuthorizationCanceled(agent, nonce) log")
	}
	if used, _ := c.USDC.AuthorizationState(nil, c.Agent.Address, nonce); !used {
		t.Fatal("nonce not marked used after cancel")
	}

	// A correctly signed transfer with the canceled nonce must revert.
	a := c.validAuthz(t)
	a.nonce = nonce
	agentBefore := c.balance(t, c.Agent.Address)
	reason, receipt := c.submit(t, c.Facilitator, transferVRS, a, a.sign(t, c.Agent.Key))
	if !strings.Contains(reason, reasonUsed) || receipt.Status != types.ReceiptStatusFailed {
		t.Fatalf("transfer after cancel: reason=%q status=%d, want %q and reverted", reason, receipt.Status, reasonUsed)
	}
	wantBalance(t, c, c.Agent.Address, agentBefore)

	// So must a second cancel.
	auth.NoSend = true
	again, err := c.USDC.CancelAuthorization(auth, c.Agent.Address, nonce, v, r, s)
	if err == nil {
		_, err = c.Client.CallContract(t.Context(), ethereum.CallMsg{From: c.Facilitator.Address, To: &c.Token, Data: again.Data()}, nil)
	}
	if err == nil || !strings.Contains(err.Error(), reasonUsed) {
		t.Fatalf("second cancel: %v, want %q", err, reasonUsed)
	}
}

func TestFacilitatorSupported(t *testing.T) {
	c := New(t)
	srv := httptest.NewServer(FacilitatorHandler(c.NewFacilitator()))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/supported")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got x402.SupportedResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Kinds) != 1 || got.Kinds[0].Scheme != "exact" || got.Kinds[0].Network != string(c.Network) {
		t.Fatalf("kinds = %+v", got.Kinds)
	}

	bad, err := http.Post(srv.URL+"/verify", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty verify status = %d", bad.StatusCode)
	}
}
