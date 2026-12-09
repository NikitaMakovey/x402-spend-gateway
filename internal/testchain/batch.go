package testchain

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	"github.com/x402-foundation/x402/go/v2/http/nethttp"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"
	bsfacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/facilitator"
	bsserver "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/server"
	exactfacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/facilitator"
	exactserver "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/server"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	bsartifacts "github.com/NikitaMakovey/x402-spend-gateway/test/contracts/batch-settlement"
)

// Canonical batch-settlement addresses (the x402 Go SDK hardcodes them).
var (
	BatchSettlementAddress  = common.HexToAddress(batchsettlement.BatchSettlementAddress)
	ERC3009CollectorAddress = common.HexToAddress(batchsettlement.ERC3009DepositCollectorAddress)
)

// DeployBatchSettlement deploys the official x402BatchSettlement and
// ERC3009DepositCollector at their canonical CREATE2 addresses, through the
// deterministic deployer that New puts in genesis, and returns a binding of
// the settlement contract. It is idempotent.
func (c *Chain) DeployBatchSettlement(tb testing.TB) *bscontract.BatchSettlement {
	tb.Helper()
	for _, step := range []struct {
		addr common.Address
		data []byte
	}{
		{BatchSettlementAddress, bsartifacts.BatchSettlementCreate2Data()},
		{ERC3009CollectorAddress, bsartifacts.ERC3009CollectorCreate2Data(BatchSettlementAddress)},
	} {
		code, err := c.Client.CodeAt(context.Background(), step.addr, nil)
		if err != nil {
			tb.Fatalf("testchain: code at %s: %v", step.addr, err)
		}
		if len(code) > 0 {
			continue
		}
		c.sendRaw(tb, c.Deployer, bsartifacts.Deployer, step.data, 8_000_000)
		if code, _ = c.Client.CodeAt(context.Background(), step.addr, nil); len(code) == 0 {
			tb.Fatalf("testchain: CREATE2 did not deploy %s", step.addr)
		}
	}
	bs, err := bscontract.NewBatchSettlement(BatchSettlementAddress, c.Client)
	if err != nil {
		tb.Fatalf("testchain: bind batch settlement: %v", err)
	}
	return bs
}

// sendRaw sends a plain transaction and requires it to succeed.
func (c *Chain) sendRaw(tb testing.TB, from Account, to common.Address, data []byte, gas uint64) *types.Receipt {
	tb.Helper()
	ctx := context.Background()
	nonce, err := c.Client.PendingNonceAt(ctx, from.Address)
	if err != nil {
		tb.Fatalf("testchain: nonce: %v", err)
	}
	price, err := c.Client.SuggestGasPrice(ctx)
	if err != nil {
		tb.Fatalf("testchain: gas price: %v", err)
	}
	tx, err := types.SignNewTx(from.Key, types.LatestSignerForChainID(c.ChainID), &types.LegacyTx{
		Nonce: nonce, To: &to, Gas: gas, GasPrice: price, Data: data,
	})
	if err != nil {
		tb.Fatalf("testchain: sign: %v", err)
	}
	if err := c.Client.SendTransaction(ctx, tx); err != nil {
		tb.Fatalf("testchain: send: %v", err)
	}
	return c.receipt(tb, tx)
}

// Authorizer is an EOA that signs as a channel's receiverAuthorizer: claim
// batches and refunds (batchsettlement.AuthorizerSigner, for the
// facilitator) and arbitrary typed data (the server scheme's
// AuthorizerSigner).
type Authorizer struct {
	Key  *ecdsa.PrivateKey
	Addr common.Address
}

// NewAuthorizer wraps an account.
func NewAuthorizer(a Account) *Authorizer { return &Authorizer{Key: a.Key, Addr: a.Address} }

// Address implements both signer interfaces.
func (s *Authorizer) Address() string { return s.Addr.Hex() }

// SignTypedData implements bsserver.AuthorizerSigner.
func (s *Authorizer) SignTypedData(_ context.Context, domain evm.TypedDataDomain, types map[string][]evm.TypedDataField,
	primaryType string, message map[string]any,
) ([]byte, error) {
	digest, err := evm.HashTypedData(domain, types, primaryType, message)
	if err != nil {
		return nil, err
	}
	return s.sign(digest)
}

// SignClaimBatch implements batchsettlement.AuthorizerSigner.
func (s *Authorizer) SignClaimBatch(_ context.Context, claims []batchsettlement.BatchSettlementVoucherClaim, network string) ([]byte, error) {
	chainID, err := evm.GetEvmChainId(network)
	if err != nil {
		return nil, err
	}
	entries := make([]any, len(claims))
	for i, cl := range claims {
		id, err := batchsettlement.ComputeChannelId(cl.Voucher.Channel, network)
		if err != nil {
			return nil, err
		}
		idBytes, err := evm.HexToBytes(id)
		if err != nil {
			return nil, err
		}
		maxClaimable, ok1 := new(big.Int).SetString(cl.Voucher.MaxClaimableAmount, 10)
		total, ok2 := new(big.Int).SetString(cl.TotalClaimed, 10)
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("testchain: bad claim amounts %q/%q", cl.Voucher.MaxClaimableAmount, cl.TotalClaimed)
		}
		entries[i] = map[string]any{"channelId": idBytes, "maxClaimableAmount": maxClaimable, "totalClaimed": total}
	}
	digest, err := evm.HashTypedData(batchsettlement.GetBatchSettlementEip712Domain(chainID), map[string][]evm.TypedDataField{
		"ClaimBatch": batchsettlement.ClaimBatchTypes["ClaimBatch"],
		"ClaimEntry": batchsettlement.ClaimBatchTypes["ClaimEntry"],
	}, "ClaimBatch", map[string]any{"claims": entries})
	if err != nil {
		return nil, err
	}
	return s.sign(digest)
}

// SignRefund implements batchsettlement.AuthorizerSigner.
func (s *Authorizer) SignRefund(_ context.Context, channelID, amount, nonce, network string) ([]byte, error) {
	chainID, err := evm.GetEvmChainId(network)
	if err != nil {
		return nil, err
	}
	idBytes, err := evm.HexToBytes(channelID)
	if err != nil {
		return nil, err
	}
	amt, ok1 := new(big.Int).SetString(amount, 10)
	n, ok2 := new(big.Int).SetString(nonce, 10)
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("testchain: bad refund amounts %q/%q", amount, nonce)
	}
	digest, err := evm.HashTypedData(batchsettlement.GetBatchSettlementEip712Domain(chainID),
		map[string][]evm.TypedDataField{"Refund": batchsettlement.RefundTypes["Refund"]},
		"Refund", map[string]any{"channelId": idBytes, "nonce": n, "amount": amt})
	if err != nil {
		return nil, err
	}
	return s.sign(digest)
}

func (s *Authorizer) sign(digest []byte) ([]byte, error) {
	sig, err := crypto.Sign(digest, s.Key)
	if err != nil {
		return nil, err
	}
	sig[64] += 27
	return sig, nil
}

// NewBatchFacilitator returns an SDK facilitator with the `exact` and the
// `batch-settlement` schemes for the chain's network, sending transactions
// from the Facilitator account. authorizer signs claim batches the
// facilitator is asked to relay without a claimAuthorizerSignature.
func (c *Chain) NewBatchFacilitator(authorizer *Authorizer) *x402.X402Facilitator {
	signer := NewFacilitatorSigner(c.Client, c.Facilitator.Key, c.ChainID)
	return x402.Newx402Facilitator().
		Register([]x402.Network{c.Network}, exactfacilitator.NewExactEvmScheme(signer, nil)).
		Register([]x402.Network{c.Network}, bsfacilitator.NewBatchSettlementEvmScheme(signer, authorizer))
}

// BatchSeller is an in-process x402 seller (SDK resource server) that
// offers batch-settlement, optionally `exact` too, at GET /paid/*.
type BatchSeller struct {
	URL        string
	Receiver   common.Address
	Authorizer *Authorizer
	Scheme     *bsserver.BatchSettlementEvmScheme
	// Manager claims the vouchers the seller holds through the facilitator.
	Manager *bsserver.BatchSettlementChannelManager
	// Facilitator is the in-process facilitator the seller verifies and
	// settles with.
	Facilitator *x402.X402Facilitator
}

// BatchSellerOptions configures StartBatchSeller.
type BatchSellerOptions struct {
	Price string // atomic units; default "10000"
	// WithdrawDelay is extra.withdrawDelay; default 900.
	WithdrawDelay int
	// MinDeposit is extra.minDeposit; empty lets the SDK choose.
	MinDeposit string
	// AlsoExact lists `exact` after batch-settlement in accepts[].
	AlsoExact bool
	// ExactFirst lists `exact` first.
	ExactFirst bool
}

// StartBatchSeller serves a batch-settlement seller until the test ends.
// The Seller account is the receiver (payTo); a fresh key is the receiver
// authorizer.
func (c *Chain) StartBatchSeller(tb testing.TB, o BatchSellerOptions) *BatchSeller {
	tb.Helper()
	if o.Price == "" {
		o.Price = "10000"
	}
	if o.WithdrawDelay == 0 {
		o.WithdrawDelay = 900
	}
	auth := NewAuthorizer(newAccount(tb))
	fac := c.NewBatchFacilitator(auth)
	facClient := &localFacilitator{f: fac}
	scheme := bsserver.NewBatchSettlementEvmScheme(c.Seller.Address.Hex(), &bsserver.BatchSettlementEvmSchemeServerConfig{
		ReceiverAuthorizerSigner: auth,
		WithdrawDelay:            o.WithdrawDelay,
	})
	batchExtra := map[string]any{
		"name": c.Domain.Name, "version": c.Domain.Version,
	}
	if o.MinDeposit != "" {
		batchExtra["minDeposit"] = o.MinDeposit
	}
	batch := x402http.PaymentOption{
		Scheme: batchsettlement.SchemeBatched, Network: c.Network, PayTo: c.Seller.Address.Hex(),
		Price:             map[string]any{"amount": o.Price, "asset": strings.ToLower(c.Token.Hex()), "extra": batchExtra},
		MaxTimeoutSeconds: 120,
	}
	exact := x402http.PaymentOption{
		Scheme: "exact", Network: c.Network, PayTo: c.Seller.Address.Hex(),
		Price: map[string]any{"amount": o.Price, "asset": strings.ToLower(c.Token.Hex()),
			"extra": map[string]any{"name": c.Domain.Name, "version": c.Domain.Version}},
		MaxTimeoutSeconds: 120,
	}
	accepts := x402http.PaymentOptions{batch}
	switch {
	case o.ExactFirst:
		accepts = x402http.PaymentOptions{exact, batch}
	case o.AlsoExact:
		accepts = append(accepts, exact)
	}
	routes := x402http.RoutesConfig{
		"GET /paid/*": {Accepts: accepts, Description: "batch-settlement test resource", MimeType: "application/json"},
	}
	resource := x402.Newx402ResourceServer(x402.WithFacilitatorClient(facClient)).
		Register(c.Network, scheme).
		Register(c.Network, exactserver.NewExactEvmScheme())
	server := x402http.Wrappedx402HTTPResourceServer(routes, resource)
	if err := server.Initialize(context.Background()); err != nil {
		tb.Fatalf("testchain: batch seller: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /paid/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"data": "paid content", "path": r.URL.Path})
	})
	srv := httptest.NewServer(nethttp.PaymentMiddlewareFromHTTPServer(server, nethttp.WithSyncFacilitatorOnStart(false))(mux))
	tb.Cleanup(srv.Close)
	return &BatchSeller{
		URL: srv.URL, Receiver: c.Seller.Address, Authorizer: auth, Scheme: scheme, Facilitator: fac,
		Manager: bsserver.NewBatchSettlementChannelManager(bsserver.ChannelManagerConfig{
			Scheme: scheme, Facilitator: facClient, Receiver: c.Seller.Address.Hex(),
			Token: c.Token.Hex(), Network: c.Network,
		}),
	}
}

// localFacilitator is an x402.FacilitatorClient over an in-process
// facilitator.
type localFacilitator struct{ f *x402.X402Facilitator }

func (l *localFacilitator) Verify(ctx context.Context, payload, req []byte) (*x402.VerifyResponse, error) {
	return l.f.Verify(ctx, payload, req)
}

func (l *localFacilitator) Settle(ctx context.Context, payload, req []byte) (*x402.SettleResponse, error) {
	return l.f.Settle(ctx, payload, req)
}

func (l *localFacilitator) GetSupported(context.Context) (x402.SupportedResponse, error) {
	return l.f.GetSupported(), nil
}

// SignVoucher signs a batch-settlement voucher with signer's key outside
// the gateway (what a stolen agent key can do).
func (c *Chain) SignVoucher(tb testing.TB, signer Account, channelID [32]byte, maxClaimable *big.Int) []byte {
	tb.Helper()
	digest, err := evm.HashTypedData(batchsettlement.GetBatchSettlementEip712Domain(c.ChainID),
		map[string][]evm.TypedDataField{"Voucher": batchsettlement.VoucherTypes["Voucher"]},
		"Voucher", map[string]any{"channelId": channelID[:], "maxClaimableAmount": maxClaimable})
	if err != nil {
		tb.Fatalf("testchain: voucher digest: %v", err)
	}
	sig, err := crypto.Sign(digest, signer.Key)
	if err != nil {
		tb.Fatal(err)
	}
	sig[64] += 27
	return sig
}

// ClaimDirect claims on the settlement contract as the receiver (Seller
// account), bypassing any seller software.
func (c *Chain) ClaimDirect(tb testing.TB, bs *bscontract.BatchSettlement, cfg bscontract.X402BatchSettlementChannelConfig,
	maxClaimable, total *big.Int, sig []byte,
) *types.Receipt {
	tb.Helper()
	opts, err := bind.NewKeyedTransactorWithChainID(c.Seller.Key, c.ChainID)
	if err != nil {
		tb.Fatal(err)
	}
	opts.GasLimit = 1_000_000
	tx, err := bs.Claim(opts, []bscontract.X402BatchSettlementVoucherClaim{{
		Voucher:      bscontract.X402BatchSettlementVoucher{Channel: cfg, MaxClaimableAmount: maxClaimable},
		Signature:    sig,
		TotalClaimed: total,
	}})
	if err != nil {
		tb.Fatalf("testchain: claim: %v", err)
	}
	return c.receipt(tb, tx)
}

// ChannelIDs lists the ids of every channel created on the contract.
func (c *Chain) ChannelIDs(tb testing.TB, bs *bscontract.BatchSettlement) [][32]byte {
	tb.Helper()
	it, err := bs.FilterChannelCreated(&bind.FilterOpts{Start: 0}, nil)
	if err != nil {
		tb.Fatalf("testchain: channel created logs: %v", err)
	}
	defer func() { _ = it.Close() }()
	var ids [][32]byte
	for it.Next() {
		ids = append(ids, it.Event.ChannelId)
	}
	if err := it.Error(); err != nil {
		tb.Fatal(err)
	}
	return ids
}

// DepositDirect deposits amount into the channel of cfg with an ERC-3009
// ReceiveWithAuthorization signed by signer's key outside the gateway (a
// third party holding the agent key), sent by the Seller account. salt is
// the authorization's salt (its nonce is keccak256(channelId, salt)).
func (c *Chain) DepositDirect(tb testing.TB, bs *bscontract.BatchSettlement, cfg bscontract.X402BatchSettlementChannelConfig,
	channelID [32]byte, signer Account, amount *big.Int, salt int64,
) *types.Receipt {
	tb.Helper()
	saltHex := fmt.Sprintf("0x%x", salt)
	nonce, err := batchsettlement.BuildErc3009DepositNonce(evm.BytesToHex(channelID[:]), saltHex)
	if err != nil {
		tb.Fatal(err)
	}
	validBefore := new(big.Int).SetUint64(c.Head(tb).Time + 3600)
	digest, err := evm.HashTypedData(
		evm.TypedDataDomain{Name: c.Domain.Name, Version: c.Domain.Version, ChainID: c.ChainID, VerifyingContract: c.Token.Hex()},
		batchsettlement.ReceiveAuthorizationTypes, "ReceiveWithAuthorization", map[string]any{
			"from": cfg.Payer.Hex(), "to": ERC3009CollectorAddress.Hex(), "value": amount, "validAfter": big.NewInt(0),
			"validBefore": validBefore, "nonce": common.FromHex(nonce),
		})
	if err != nil {
		tb.Fatalf("testchain: deposit authorization digest: %v", err)
	}
	sig, err := crypto.Sign(digest, signer.Key)
	if err != nil {
		tb.Fatal(err)
	}
	sig[64] += 27
	data, err := batchsettlement.BuildErc3009CollectorData("0", validBefore.String(), saltHex, evm.BytesToHex(sig))
	if err != nil {
		tb.Fatal(err)
	}
	opts, err := bind.NewKeyedTransactorWithChainID(c.Seller.Key, c.ChainID)
	if err != nil {
		tb.Fatal(err)
	}
	opts.GasLimit = 1_000_000
	tx, err := bs.Deposit(opts, cfg, amount, ERC3009CollectorAddress, data)
	if err != nil {
		tb.Fatalf("testchain: deposit: %v", err)
	}
	return c.receipt(tb, tx)
}
