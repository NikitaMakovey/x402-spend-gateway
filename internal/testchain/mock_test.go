package testchain

import (
	"crypto/ecdsa"
	"crypto/rand"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
)

// These tests call MockUSDC3009 directly, bypassing the SDK's off-chain
// checks, so every onchain rejection path is exercised by the contract itself.

const (
	reasonExpired     = "FiatTokenV2: authorization is expired"
	reasonNotYetValid = "FiatTokenV2: authorization is not yet valid"
	reasonUsed        = "FiatTokenV2: authorization is used or canceled"
	reasonInvalidSig  = "FiatTokenV2: invalid signature"
	reasonNotPayee    = "FiatTokenV2: caller must be the payee"
	txGasLimit        = 300_000
)

// authz is an EIP-3009 authorization: what is signed, or what is submitted.
type authz struct {
	primaryType string // TransferWithAuthorization or ReceiveWithAuthorization
	domain      evm.TypedDataDomain
	from, to    common.Address
	value       *big.Int
	validAfter  *big.Int
	validBefore *big.Int
	nonce       [32]byte
}

// validAuthz returns a valid agent->seller authorization with a random nonce.
func (c *Chain) validAuthz(t *testing.T) authz {
	t.Helper()
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	head, err := c.Client.HeaderByNumber(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return authz{
		primaryType: "TransferWithAuthorization",
		domain:      evm.TypedDataDomain{Name: c.Domain.Name, Version: c.Domain.Version, ChainID: c.ChainID, VerifyingContract: c.Token.Hex()},
		from:        c.Agent.Address,
		to:          c.Seller.Address,
		value:       big.NewInt(1_000),
		validAfter:  big.NewInt(0),
		validBefore: new(big.Int).SetUint64(head.Time + 3600),
		nonce:       nonce,
	}
}

// sign returns a 65-byte r||s||v signature with v in {27, 28}.
func (a authz) sign(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	hash, err := evm.HashTypedData(a.domain,
		map[string][]evm.TypedDataField{a.primaryType: {
			{Name: "from", Type: "address"},
			{Name: "to", Type: "address"},
			{Name: "value", Type: "uint256"},
			{Name: "validAfter", Type: "uint256"},
			{Name: "validBefore", Type: "uint256"},
			{Name: "nonce", Type: "bytes32"},
		}},
		a.primaryType,
		map[string]any{
			"from": a.from.Hex(), "to": a.to.Hex(), "value": a.value,
			"validAfter": a.validAfter, "validBefore": a.validBefore, "nonce": a.nonce[:],
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := crypto.Sign(hash, key)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	return sig
}

type method int

const (
	transferVRS method = iota
	transferBytes
	receiveVRS
	receiveBytes
)

// submit builds the call, reads its revert reason with eth_call (empty when
// it succeeds), then mines it and returns the receipt.
func (c *Chain) submit(t *testing.T, sender Account, m method, a authz, sig []byte) (string, *types.Receipt) {
	t.Helper()
	opts, err := bind.NewKeyedTransactorWithChainID(sender.Key, c.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	opts.NoSend, opts.GasLimit = true, txGasLimit // no gas estimation: we want the revert onchain

	var tx *types.Transaction
	vrs := func() (uint8, [32]byte, [32]byte) {
		if len(sig) != 65 {
			t.Fatalf("v,r,s call needs a 65-byte signature, got %d", len(sig))
		}
		return sig[64], [32]byte(sig[:32]), [32]byte(sig[32:64])
	}
	switch m {
	case transferVRS:
		v, r, s := vrs()
		tx, err = c.USDC.TransferWithAuthorization0(opts, a.from, a.to, a.value, a.validAfter, a.validBefore, a.nonce, v, r, s)
	case transferBytes:
		tx, err = c.USDC.TransferWithAuthorization(opts, a.from, a.to, a.value, a.validAfter, a.validBefore, a.nonce, sig)
	case receiveVRS:
		v, r, s := vrs()
		tx, err = c.USDC.ReceiveWithAuthorization0(opts, a.from, a.to, a.value, a.validAfter, a.validBefore, a.nonce, v, r, s)
	case receiveBytes:
		tx, err = c.USDC.ReceiveWithAuthorization(opts, a.from, a.to, a.value, a.validAfter, a.validBefore, a.nonce, sig)
	}
	if err != nil {
		t.Fatalf("build tx: %v", err)
	}

	reason := ""
	if _, err := c.Client.CallContract(t.Context(), ethereum.CallMsg{From: sender.Address, To: &c.Token, Data: tx.Data()}, nil); err != nil {
		reason = err.Error()
	}
	if err := c.Client.SendTransaction(t.Context(), tx); err != nil {
		t.Fatalf("send tx: %v", err)
	}
	r, err := c.Client.TransactionReceipt(t.Context(), tx.Hash())
	if err != nil {
		t.Fatalf("receipt: %v", err)
	}
	return reason, r
}

func TestTransferWithAuthorizationRejections(t *testing.T) {
	c := New(t)
	n := new(big.Int).Set(crypto.S256().Params().N)

	tests := []struct {
		name   string
		method method
		signed func(*authz)                   // changes what is signed
		sent   func(*authz)                   // changes what is submitted
		sig    func([]byte) []byte            // changes the signature bytes
		key    func(*Chain) *ecdsa.PrivateKey // signing key (default: agent)
		want   string
	}{
		{name: "expired", want: reasonExpired, signed: func(a *authz) {
			head, _ := c.Client.HeaderByNumber(t.Context(), nil)
			a.validBefore = new(big.Int).SetUint64(head.Time) // block.timestamp >= validBefore
		}},
		{name: "not yet valid", want: reasonNotYetValid, signed: func(a *authz) {
			a.validAfter = new(big.Int).Add(a.validBefore, big.NewInt(-60))
		}},
		{name: "wrong domain name", want: reasonInvalidSig, signed: func(a *authz) { a.domain.Name = "USD Coin" }},
		{name: "wrong domain version", want: reasonInvalidSig, signed: func(a *authz) { a.domain.Version = "1" }},
		{name: "wrong chain id", want: reasonInvalidSig, signed: func(a *authz) { a.domain.ChainID = big.NewInt(137) }},
		{name: "wrong verifying contract", want: reasonInvalidSig, signed: func(a *authz) {
			a.domain.VerifyingContract = "0x41E94Eb019C0762f9Bfcf9Fb1E58725BfB0e7582"
		}},
		{name: "wrong signer", want: reasonInvalidSig, key: func(c *Chain) *ecdsa.PrivateKey { return c.Seller.Key }},
		{name: "tampered value", want: reasonInvalidSig, sent: func(a *authz) { a.value = big.NewInt(2_000) }},
		{name: "tampered payee", want: reasonInvalidSig, sent: func(a *authz) { a.to = c.Facilitator.Address }},
		{name: "high-s signature", want: reasonInvalidSig, sig: func(sig []byte) []byte {
			// (r, n-s, v^1) recovers the same signer but is non-canonical.
			s := new(big.Int).Sub(n, new(big.Int).SetBytes(sig[32:64]))
			out := append([]byte(nil), sig...)
			s.FillBytes(out[32:64])
			out[64] = 55 - sig[64]
			return out
		}},
		{name: "v not 27 or 28", want: reasonInvalidSig, sig: func(sig []byte) []byte {
			out := append([]byte(nil), sig...)
			out[64] -= 27
			return out
		}},
		{name: "bytes overload, 64-byte signature", method: transferBytes, want: reasonInvalidSig, sig: func(sig []byte) []byte {
			return sig[:64]
		}},
		{name: "bytes overload, wrong signer", method: transferBytes, want: reasonInvalidSig, key: func(c *Chain) *ecdsa.PrivateKey { return c.Seller.Key }},
		{name: "receive called by non-payee", method: receiveVRS, want: reasonNotPayee, signed: func(a *authz) {
			a.primaryType = "ReceiveWithAuthorization"
		}},
		{name: "receive with transfer typehash", method: receiveVRS, want: reasonInvalidSig, signed: func(a *authz) {
			a.to = c.Facilitator.Address // payee == sender, but signed as TransferWithAuthorization
		}},
		// The bytes overload (called by the batch-settlement deposit collector).
		{name: "receive bytes called by non-payee", method: receiveBytes, want: reasonNotPayee, signed: func(a *authz) {
			a.primaryType = "ReceiveWithAuthorization"
		}},
		{name: "receive bytes with transfer typehash", method: receiveBytes, want: reasonInvalidSig, signed: func(a *authz) {
			a.to = c.Facilitator.Address
		}},
		{name: "receive bytes, 64-byte signature", method: receiveBytes, want: reasonInvalidSig, signed: func(a *authz) {
			a.to, a.primaryType = c.Facilitator.Address, "ReceiveWithAuthorization"
		}, sig: func(sig []byte) []byte { return sig[:64] }},
		{name: "receive bytes, expired", method: receiveBytes, want: reasonExpired, signed: func(a *authz) {
			head, _ := c.Client.HeaderByNumber(t.Context(), nil)
			a.to, a.primaryType = c.Facilitator.Address, "ReceiveWithAuthorization"
			a.validBefore = new(big.Int).SetUint64(head.Time)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			signed := c.validAuthz(t)
			if tt.signed != nil {
				tt.signed(&signed)
			}
			sent := signed
			if tt.sent != nil {
				tt.sent(&sent)
			}
			key := c.Agent.Key
			if tt.key != nil {
				key = tt.key(c)
			}
			sig := signed.sign(t, key)
			if tt.sig != nil {
				sig = tt.sig(sig)
			}

			agentBefore := c.balance(t, c.Agent.Address)
			reason, r := c.submit(t, c.Facilitator, tt.method, sent, sig)
			if !strings.Contains(reason, tt.want) {
				t.Fatalf("eth_call revert = %q, want %q", reason, tt.want)
			}
			if r.Status != types.ReceiptStatusFailed {
				t.Fatalf("receipt status = %d, want reverted", r.Status)
			}
			if used, _ := c.USDC.AuthorizationState(nil, sent.from, sent.nonce); used {
				t.Fatal("nonce marked used by a reverted call")
			}
			if after := c.balance(t, c.Agent.Address); after.Cmp(agentBefore) != 0 {
				t.Fatalf("agent balance changed: %s -> %s", agentBefore, after)
			}
		})
	}
}

func TestTransferWithAuthorizationSucceedsOnce(t *testing.T) {
	for _, tt := range []struct {
		name   string
		method method
		sender func(*Chain) Account
		prep   func(*Chain, *authz)
	}{
		{name: "v,r,s", method: transferVRS, sender: func(c *Chain) Account { return c.Facilitator }},
		{name: "bytes signature", method: transferBytes, sender: func(c *Chain) Account { return c.Facilitator }},
		{name: "receive by payee", method: receiveVRS, sender: func(c *Chain) Account { return c.Seller },
			prep: func(_ *Chain, a *authz) { a.primaryType = "ReceiveWithAuthorization" }},
		{name: "receive bytes by payee", method: receiveBytes, sender: func(c *Chain) Account { return c.Seller },
			prep: func(_ *Chain, a *authz) { a.primaryType = "ReceiveWithAuthorization" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := New(t)
			a := c.validAuthz(t)
			if tt.prep != nil {
				tt.prep(c, &a)
			}
			sig := a.sign(t, c.Agent.Key)
			sender := tt.sender(c)
			agentBefore, sellerBefore := c.balance(t, c.Agent.Address), c.balance(t, c.Seller.Address)

			reason, r := c.submit(t, sender, tt.method, a, sig)
			if reason != "" || r.Status != types.ReceiptStatusSuccessful {
				t.Fatalf("first call: reason=%q status=%d", reason, r.Status)
			}
			c.requireAuthorizationLogs(t, r, a)
			wantBalance(t, c, c.Agent.Address, new(big.Int).Sub(agentBefore, a.value))
			wantBalance(t, c, c.Seller.Address, new(big.Int).Add(sellerBefore, a.value))

			// Replaying the identical, already mined call must revert onchain.
			reason, r = c.submit(t, sender, tt.method, a, sig)
			if !strings.Contains(reason, reasonUsed) || r.Status != types.ReceiptStatusFailed {
				t.Fatalf("replay: reason=%q status=%d, want %q and reverted", reason, r.Status, reasonUsed)
			}
			wantBalance(t, c, c.Agent.Address, new(big.Int).Sub(agentBefore, a.value))
		})
	}
}

// EIP-1271: when `from` has code, the token asks it to validate the digest and
// accepts only the exact left-aligned magic word, as FiatToken v2.2 does.
func TestTransferWithAuthorizationEIP1271(t *testing.T) {
	const (
		// PUSH4 0x1626ba7e PUSH1 0xe0 SHL [extra] PUSH1 0 MSTORE PUSH1 0x20 PUSH1 0 RETURN
		magicHead = "631626ba7e60e01b"
		ret32     = "60005260206000f3"
	)
	for _, tt := range []struct {
		name    string
		runtime string
		want    string // "" = success
	}{
		{"magic value", magicHead + ret32, ""},
		{"magic with dirty low bytes", magicHead + "600117" + ret32, reasonInvalidSig}, // OR 1
		{"zero word", "60206000f3", reasonInvalidSig},
		{"reverts", "60006000fd", reasonInvalidSig},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := New(t)
			wallet := c.deployRuntime(t, common.FromHex(tt.runtime))
			c.mint(t, wallet, 5_000)

			a := c.validAuthz(t)
			a.from = wallet
			sig := a.sign(t, c.Agent.Key) // ignored by the stub wallet
			reason, r := c.submit(t, c.Facilitator, transferBytes, a, sig)
			if tt.want == "" {
				if reason != "" || r.Status != types.ReceiptStatusSuccessful {
					t.Fatalf("reason=%q status=%d, want success", reason, r.Status)
				}
				wantBalance(t, c, wallet, big.NewInt(4_000))
				return
			}
			if !strings.Contains(reason, tt.want) || r.Status != types.ReceiptStatusFailed {
				t.Fatalf("reason=%q status=%d, want %q and reverted", reason, r.Status, tt.want)
			}
			wantBalance(t, c, wallet, big.NewInt(5_000))
		})
	}
}

func (c *Chain) requireAuthorizationLogs(t *testing.T, r *types.Receipt, a authz) {
	t.Helper()
	var used, transfer bool
	for _, l := range r.Logs {
		if ev, err := c.USDC.ParseAuthorizationUsed(*l); err == nil {
			used = ev.Authorizer == a.from && ev.Nonce == a.nonce
		}
		if ev, err := c.USDC.ParseTransfer(*l); err == nil {
			transfer = ev.From == a.from && ev.To == a.to && ev.Value.Cmp(a.value) == 0
		}
	}
	if !used || !transfer {
		t.Fatalf("logs: AuthorizationUsed=%v Transfer=%v, want both", used, transfer)
	}
}

func (c *Chain) balance(t *testing.T, addr common.Address) *big.Int {
	t.Helper()
	b, err := c.USDC.BalanceOf(nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func wantBalance(t *testing.T, c *Chain, addr common.Address, want *big.Int) {
	t.Helper()
	if got := c.balance(t, addr); got.Cmp(want) != 0 {
		t.Fatalf("balance(%s) = %s, want %s", addr, got, want)
	}
}

func (c *Chain) mint(t *testing.T, to common.Address, units int64) {
	t.Helper()
	auth, err := bind.NewKeyedTransactorWithChainID(c.Deployer.Key, c.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := c.USDC.Mint(auth, to, big.NewInt(units))
	if err != nil {
		t.Fatal(err)
	}
	c.requireSuccess(t, tx)
}

// deployRuntime deploys a contract whose runtime code is exactly runtime.
func (c *Chain) deployRuntime(t *testing.T, runtime []byte) common.Address {
	t.Helper()
	if len(runtime) > 0xff {
		t.Fatalf("runtime too long for PUSH1: %d bytes", len(runtime))
	}
	// PUSH1 len DUP1 PUSH1 0x0b PUSH1 0 CODECOPY PUSH1 0 RETURN, then runtime.
	initCode := append([]byte{0x60, byte(len(runtime)), 0x80, 0x60, 0x0b, 0x60, 0x00, 0x39, 0x60, 0x00, 0xf3}, runtime...) //nolint:gosec // len checked above
	nonce, err := c.Client.PendingNonceAt(t.Context(), c.Deployer.Address)
	if err != nil {
		t.Fatal(err)
	}
	gasPrice, err := c.Client.SuggestGasPrice(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := types.SignNewTx(c.Deployer.Key, types.LatestSignerForChainID(c.ChainID),
		&types.LegacyTx{Nonce: nonce, Gas: 200_000, GasPrice: gasPrice, Data: initCode})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Client.SendTransaction(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
	c.requireSuccess(t, tx)
	addr := crypto.CreateAddress(c.Deployer.Address, nonce)
	if code, err := c.Client.CodeAt(t.Context(), addr, nil); err != nil || string(code) != string(runtime) {
		t.Fatalf("deployed code = %x, %v; want %x", code, err, runtime)
	}
	return addr
}
