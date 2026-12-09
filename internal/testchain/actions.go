package testchain

import (
	"context"
	"crypto/rand"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
)

// Mint mints units of the token to addr (from the deployer) and returns the
// receipt.
func (c *Chain) Mint(tb testing.TB, to common.Address, units int64) *types.Receipt {
	tb.Helper()
	tx, err := c.USDC.Mint(c.transactor(tb, c.Deployer), to, big.NewInt(units))
	if err != nil {
		tb.Fatalf("testchain: mint: %v", err)
	}
	return c.receipt(tb, tx)
}

// Transfer sends units of the token from one account to addr with a plain
// ERC-20 transfer (no authorization) and returns the receipt.
func (c *Chain) Transfer(tb testing.TB, from Account, to common.Address, units int64) *types.Receipt {
	tb.Helper()
	tx, err := c.USDC.Transfer(c.transactor(tb, from), to, big.NewInt(units))
	if err != nil {
		tb.Fatalf("testchain: transfer: %v", err)
	}
	return c.receipt(tb, tx)
}

// Authorization is an EIP-3009 TransferWithAuthorization message.
type Authorization struct {
	From, To    common.Address
	Value       *big.Int
	ValidAfter  int64
	ValidBefore int64
	Nonce       [32]byte
}

// RandomNonce returns a random EIP-3009 nonce.
func RandomNonce(tb testing.TB) [32]byte {
	tb.Helper()
	var n [32]byte
	if _, err := rand.Read(n[:]); err != nil {
		tb.Fatal(err)
	}
	return n
}

// SignAuthorization signs a under the token's EIP-712 domain with signer's
// key, outside the gateway (what a stolen or misused agent key can do).
func (c *Chain) SignAuthorization(tb testing.TB, signer Account, a Authorization) []byte {
	tb.Helper()
	digest, err := evm.HashEIP3009Authorization(evm.ExactEIP3009Authorization{
		From:        a.From.Hex(),
		To:          a.To.Hex(),
		Value:       a.Value.String(),
		ValidAfter:  big.NewInt(a.ValidAfter).String(),
		ValidBefore: big.NewInt(a.ValidBefore).String(),
		Nonce:       evm.BytesToHex(a.Nonce[:]),
	}, c.ChainID, c.Token.Hex(), c.Domain.Name, c.Domain.Version)
	if err != nil {
		tb.Fatalf("testchain: hash authorization: %v", err)
	}
	sig, err := crypto.Sign(digest, signer.Key)
	if err != nil {
		tb.Fatalf("testchain: sign authorization: %v", err)
	}
	sig[64] += 27
	return sig
}

// ExecuteAuthorization submits transferWithAuthorization from the
// facilitator account and returns the successful receipt.
func (c *Chain) ExecuteAuthorization(tb testing.TB, a Authorization, sig []byte) *types.Receipt {
	tb.Helper()
	opts := c.transactor(tb, c.Facilitator)
	opts.GasLimit = 300_000
	tx, err := c.USDC.TransferWithAuthorization(opts, a.From, a.To, a.Value,
		big.NewInt(a.ValidAfter), big.NewInt(a.ValidBefore), a.Nonce, sig)
	if err != nil {
		tb.Fatalf("testchain: transferWithAuthorization: %v", err)
	}
	return c.receipt(tb, tx)
}

// Head returns the latest header.
func (c *Chain) Head(tb testing.TB) *types.Header {
	tb.Helper()
	h, err := c.Backend.Client().HeaderByNumber(context.Background(), nil)
	if err != nil {
		tb.Fatalf("testchain: head: %v", err)
	}
	return h
}

// HeaderAt returns the canonical header at number n.
func (c *Chain) HeaderAt(tb testing.TB, n uint64) *types.Header {
	tb.Helper()
	h, err := c.Backend.Client().HeaderByNumber(context.Background(), new(big.Int).SetUint64(n))
	if err != nil {
		tb.Fatalf("testchain: header %d: %v", n, err)
	}
	return h
}

// Fork makes the block with hash parent the head, dropping every block above
// it (a reorg once new blocks are mined on top). Transactions of the dropped
// blocks are discarded rather than re-included. The simulated beacon keeps
// finalizing every FinalizedEvery-th block, so fork only above the finalized
// head.
func (c *Chain) Fork(tb testing.TB, parent common.Hash) {
	tb.Helper()
	c.miner.mu.Lock()
	defer c.miner.mu.Unlock()
	if err := c.Backend.Fork(parent); err != nil {
		tb.Fatalf("testchain: fork at %s: %v", parent, err)
	}
	c.Backend.Rollback()
}

func (c *Chain) transactor(tb testing.TB, from Account) *bind.TransactOpts {
	tb.Helper()
	opts, err := bind.NewKeyedTransactorWithChainID(from.Key, c.ChainID)
	if err != nil {
		tb.Fatalf("testchain: transactor: %v", err)
	}
	return opts
}

func (c *Chain) receipt(tb testing.TB, tx *types.Transaction) *types.Receipt {
	tb.Helper()
	r, err := c.Client.TransactionReceipt(context.Background(), tx.Hash())
	if err != nil {
		tb.Fatalf("testchain: receipt %s: %v", tx.Hash(), err)
	}
	if r.Status != types.ReceiptStatusSuccessful {
		tb.Fatalf("testchain: tx %s reverted", tx.Hash())
	}
	return r
}
