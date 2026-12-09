// Package testchain boots an in-process EVM chain for tests: the go-ethereum
// simulated backend with funded accounts, Multicall3 at its canonical address
// and a deployed EIP-3009 test token (MockUSDC3009). See ADR-0003.
package testchain

import (
	"context"
	"crypto/ecdsa"
	_ "embed"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/node"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain/mockusdc"
	bsartifacts "github.com/NikitaMakovey/x402-spend-gateway/test/contracts/batch-settlement"
)

// Multicall3 runtime bytecode, fetched once with eth_getCode from Polygon Amoy.
// keccak256 = 0xd5c15df687b16f2ff992fc8d767b4216323184a2bbc6ee2f9c398c318e770891.
//
//go:embed testdata/multicall3.runtime.hex
var multicall3Hex string

// Defaults for New.
const (
	DefaultChainID    = 1337
	DefaultAgentFunds = 1_000_000 // 1 USDC in 6-decimal units
)

// Account is a funded externally owned account.
type Account struct {
	Key     *ecdsa.PrivateKey
	Address common.Address
}

// KeyHex returns the 0x-prefixed private key.
func (a Account) KeyHex() string { return hexutil.Encode(crypto.FromECDSA(a.Key)) }

// Chain is a running simulated chain with the test token deployed.
type Chain struct {
	Backend *simulated.Backend
	// Client mines a block after every accepted transaction.
	Client  simulated.Client
	ChainID *big.Int
	Network x402.Network

	Deployer, Agent, Seller, Facilitator Account

	Token  common.Address
	USDC   *mockusdc.MockUSDC3009
	Domain config.EIP712Domain

	miner *autoMiner
}

type options struct {
	chainID    int64
	agentFunds *big.Int
	domain     config.EIP712Domain
}

// Option configures New.
type Option func(*options)

// WithChainID sets the chain id (default DefaultChainID).
func WithChainID(id int64) Option { return func(o *options) { o.chainID = id } }

// WithAgentFunds sets the token units minted to the agent (default DefaultAgentFunds).
func WithAgentFunds(units int64) Option {
	return func(o *options) { o.agentFunds = big.NewInt(units) }
}

// WithTokenDomain sets the token's EIP-712 name and version (default "USDC"/"2", as Amoy USDC).
func WithTokenDomain(name, version string) Option {
	return func(o *options) { o.domain = config.EIP712Domain{Name: name, Version: version} }
}

// New starts a chain, deploys the token and mints to the agent. It is closed
// via tb.Cleanup.
func New(tb testing.TB, opts ...Option) *Chain {
	tb.Helper()
	o := options{
		chainID:    DefaultChainID,
		agentFunds: big.NewInt(DefaultAgentFunds),
		domain:     config.EIP712Domain{Name: "USDC", Version: "2"},
	}
	for _, opt := range opts {
		opt(&o)
	}

	c := &Chain{
		ChainID:     big.NewInt(o.chainID),
		Network:     x402.Network(fmt.Sprintf("eip155:%d", o.chainID)),
		Deployer:    newAccount(tb),
		Agent:       newAccount(tb),
		Seller:      newAccount(tb),
		Facilitator: newAccount(tb),
		Domain:      o.domain,
	}

	eth := new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil) // 100 ETH
	alloc := types.GenesisAlloc{
		common.HexToAddress(evm.MULTICALL3Address): {Code: common.FromHex(strings.TrimSpace(multicall3Hex))},
		// The deterministic CREATE2 deployer, for DeployBatchSettlement.
		bsartifacts.Deployer: {Code: bsartifacts.DeployerRuntime()},
	}
	for _, a := range []Account{c.Deployer, c.Agent, c.Seller, c.Facilitator} {
		alloc[a.Address] = types.Account{Balance: eth}
	}

	c.Backend = simulated.NewBackend(alloc, withChainID(c.ChainID))
	tb.Cleanup(func() { _ = c.Backend.Close() })
	c.miner = &autoMiner{Client: c.Backend.Client(), backend: c.Backend}
	c.Client = c.miner

	auth, err := bind.NewKeyedTransactorWithChainID(c.Deployer.Key, c.ChainID)
	if err != nil {
		tb.Fatalf("testchain: transactor: %v", err)
	}
	addr, tx, usdc, err := mockusdc.DeployMockUSDC3009(auth, c.Client, o.domain.Name, o.domain.Version)
	if err != nil {
		tb.Fatalf("testchain: deploy token: %v", err)
	}
	c.requireSuccess(tb, tx)
	c.Token, c.USDC = addr, usdc

	tx, err = usdc.Mint(auth, c.Agent.Address, o.agentFunds)
	if err != nil {
		tb.Fatalf("testchain: mint: %v", err)
	}
	c.requireSuccess(tb, tx)
	return c
}

// Asset returns the token as an allowlist entry with its EIP-712 domain.
func (c *Chain) Asset() config.Asset {
	return config.Asset{
		Network:  c.Network,
		Address:  strings.ToLower(c.Token.Hex()),
		Decimals: 6,
		Domain:   c.Domain,
	}
}

// FinalizedEvery is how often the simulated beacon finalizes: block n is
// final once the head reaches the next multiple of 32 (the "finalized" tag
// then points at it).
const FinalizedEvery = 32

// Finalize mines empty blocks until the "finalized" tag reaches the current
// head, and returns the finalized block number.
func (c *Chain) Finalize(tb testing.TB) uint64 {
	tb.Helper()
	c.miner.mu.Lock()
	defer c.miner.mu.Unlock()
	head, err := c.Backend.Client().BlockNumber(context.Background())
	if err != nil {
		tb.Fatalf("testchain: block number: %v", err)
	}
	for head%FinalizedEvery != 0 {
		c.Backend.Commit()
		head++
	}
	return head
}

// CallContractAtHash runs eth_call at the block with the given hash
// (EIP-1898), as finality.Poller requires. simulated.Client does not expose
// it, but the ethclient behind it does.
func (c *Chain) CallContractAtHash(ctx context.Context, msg ethereum.CallMsg, blockHash common.Hash) ([]byte, error) {
	caller, ok := c.Backend.Client().(interface {
		CallContractAtHash(context.Context, ethereum.CallMsg, common.Hash) ([]byte, error)
	})
	if !ok {
		return nil, errors.New("testchain: simulated client cannot call at a block hash")
	}
	return caller.CallContractAtHash(ctx, msg, blockHash)
}

// Mine mines n empty blocks.
func (c *Chain) Mine(n int) {
	c.miner.mu.Lock()
	defer c.miner.mu.Unlock()
	for range n {
		c.Backend.Commit()
	}
}

// AdjustTime mines an empty block d later than the head; following blocks
// keep the shifted clock.
func (c *Chain) AdjustTime(tb testing.TB, d time.Duration) {
	tb.Helper()
	c.miner.mu.Lock()
	defer c.miner.mu.Unlock()
	if err := c.Backend.AdjustTime(d); err != nil {
		tb.Fatalf("testchain: adjust time: %v", err)
	}
}

func (c *Chain) requireSuccess(tb testing.TB, tx *types.Transaction) {
	tb.Helper()
	r, err := c.Client.TransactionReceipt(context.Background(), tx.Hash())
	if err != nil {
		tb.Fatalf("testchain: receipt %s: %v", tx.Hash(), err)
	}
	if r.Status != types.ReceiptStatusSuccessful {
		tb.Fatalf("testchain: tx %s reverted", tx.Hash())
	}
}

func newAccount(tb testing.TB) Account {
	tb.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		tb.Fatalf("testchain: generate key: %v", err)
	}
	return Account{Key: key, Address: crypto.PubkeyToAddress(key.PublicKey)}
}

// withChainID overrides the simulated backend's fixed chain id (1337).
func withChainID(id *big.Int) func(*node.Config, *ethconfig.Config) {
	return func(_ *node.Config, ec *ethconfig.Config) {
		cfg := *ec.Genesis.Config
		cfg.ChainID = new(big.Int).Set(id)
		ec.Genesis.Config = &cfg
		ec.NetworkId = id.Uint64()
	}
}

// autoMiner seals a block right after each accepted transaction, so callers
// that wait for receipts (the SDK facilitator, abigen bindings) never stall.
type autoMiner struct {
	simulated.Client
	mu      sync.Mutex
	backend *simulated.Backend
}

func (m *autoMiner) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.Client.SendTransaction(ctx, tx); err != nil {
		return err
	}
	m.backend.Commit()
	return nil
}
