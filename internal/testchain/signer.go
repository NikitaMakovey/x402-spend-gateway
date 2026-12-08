package testchain

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
)

// Backend is the subset of an ethclient the facilitator signer needs.
type Backend interface {
	ethereum.ContractCaller
	ethereum.ChainStateReader
	ethereum.TransactionSender
	ethereum.TransactionReader
	ethereum.PendingStateReader
	ethereum.GasPricer
}

const (
	settleGasLimit = 300_000
	receiptTimeout = 2 * time.Minute
)

// FacilitatorSigner implements evm.FacilitatorEvmSigner on top of an
// ethclient-compatible Backend with a single key. The SDK ships no concrete
// facilitator signer, so this adapter is ours.
type FacilitatorSigner struct {
	backend Backend
	key     *ecdsa.PrivateKey
	address common.Address
	chainID *big.Int
	mu      sync.Mutex // serializes nonce allocation
}

var _ evm.FacilitatorEvmSigner = (*FacilitatorSigner)(nil)

// NewFacilitatorSigner returns a signer that sends transactions from key.
func NewFacilitatorSigner(backend Backend, key *ecdsa.PrivateKey, chainID *big.Int) *FacilitatorSigner {
	return &FacilitatorSigner{
		backend: backend,
		key:     key,
		address: crypto.PubkeyToAddress(key.PublicKey),
		chainID: new(big.Int).Set(chainID),
	}
}

// GetAddresses implements evm.FacilitatorEvmSigner.
func (s *FacilitatorSigner) GetAddresses() []string { return []string{s.address.Hex()} }

// GetChainID implements evm.FacilitatorEvmSigner.
func (s *FacilitatorSigner) GetChainID(context.Context) (*big.Int, error) {
	return new(big.Int).Set(s.chainID), nil
}

// GetCode implements evm.FacilitatorEvmSigner.
func (s *FacilitatorSigner) GetCode(ctx context.Context, address string) ([]byte, error) {
	return s.backend.CodeAt(ctx, common.HexToAddress(address), nil)
}

// GetBalance implements evm.FacilitatorEvmSigner (ERC-20 balanceOf).
func (s *FacilitatorSigner) GetBalance(ctx context.Context, address, tokenAddress string) (*big.Int, error) {
	out, err := s.ReadContract(ctx, tokenAddress, evm.ERC20BalanceOfABI, "balanceOf", common.HexToAddress(address))
	if err != nil {
		return nil, err
	}
	bal, ok := out.(*big.Int)
	if !ok {
		return nil, fmt.Errorf("balanceOf returned %T", out)
	}
	return bal, nil
}

// ReadContract implements evm.FacilitatorEvmSigner. The call is made from the
// facilitator address, as viem-based facilitators do.
func (s *FacilitatorSigner) ReadContract(ctx context.Context, address string, abiJSON []byte, method string, args ...any) (any, error) {
	parsed, err := abi.JSON(strings.NewReader(string(abiJSON)))
	if err != nil {
		return nil, fmt.Errorf("parse abi: %w", err)
	}
	data, err := parsed.Pack(method, args...)
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", method, err)
	}
	to := common.HexToAddress(address)
	raw, err := s.backend.CallContract(ctx, ethereum.CallMsg{From: s.address, To: &to, Data: data}, nil)
	if err != nil {
		return nil, fmt.Errorf("eth_call %s: %w", method, err)
	}
	out, err := parsed.Unpack(method, raw)
	if err != nil {
		return nil, fmt.Errorf("unpack %s: %w", method, err)
	}
	switch len(out) {
	case 0:
		return nil, nil
	case 1:
		return out[0], nil
	default:
		return out, nil
	}
}

// VerifyTypedData implements evm.FacilitatorEvmSigner for EOA signatures.
func (s *FacilitatorSigner) VerifyTypedData(
	_ context.Context,
	address string,
	domain evm.TypedDataDomain,
	typesDef map[string][]evm.TypedDataField,
	primaryType string,
	message map[string]any,
	signature []byte,
) (bool, error) {
	hash, err := evm.HashTypedData(domain, typesDef, primaryType, message)
	if err != nil {
		return false, err
	}
	return evm.VerifyEOASignature(hash, signature, common.HexToAddress(address))
}

// WriteContract implements evm.FacilitatorEvmSigner.
func (s *FacilitatorSigner) WriteContract(ctx context.Context, address string, abiJSON []byte, method string, dataSuffix []byte, args ...any) (string, error) {
	parsed, err := abi.JSON(strings.NewReader(string(abiJSON)))
	if err != nil {
		return "", fmt.Errorf("parse abi: %w", err)
	}
	data, err := parsed.Pack(method, args...)
	if err != nil {
		return "", fmt.Errorf("pack %s: %w", method, err)
	}
	return s.send(ctx, common.HexToAddress(address), evm.AppendDataSuffix(data, dataSuffix))
}

// SendTransaction implements evm.FacilitatorEvmSigner.
func (s *FacilitatorSigner) SendTransaction(ctx context.Context, to string, data []byte) (string, error) {
	return s.send(ctx, common.HexToAddress(to), data)
}

func (s *FacilitatorSigner) send(ctx context.Context, to common.Address, data []byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nonce, err := s.backend.PendingNonceAt(ctx, s.address)
	if err != nil {
		return "", fmt.Errorf("nonce: %w", err)
	}
	gasPrice, err := s.backend.SuggestGasPrice(ctx)
	if err != nil {
		return "", fmt.Errorf("gas price: %w", err)
	}
	tx, err := types.SignNewTx(s.key, types.LatestSignerForChainID(s.chainID), &types.LegacyTx{
		Nonce:    nonce,
		To:       &to,
		Gas:      settleGasLimit,
		GasPrice: gasPrice,
		Data:     data,
	})
	if err != nil {
		return "", fmt.Errorf("sign tx: %w", err)
	}
	if err := s.backend.SendTransaction(ctx, tx); err != nil {
		return "", fmt.Errorf("send tx: %w", err)
	}
	return tx.Hash().Hex(), nil
}

// WaitForTransactionReceipt implements evm.FacilitatorEvmSigner, bounded by
// receiptTimeout as the interface contract requires.
func (s *FacilitatorSigner) WaitForTransactionReceipt(ctx context.Context, txHash string) (*evm.TransactionReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, receiptTimeout)
	defer cancel()
	hash := common.HexToHash(txHash)
	for {
		r, err := s.backend.TransactionReceipt(ctx, hash)
		if err == nil {
			status := uint64(evm.TxStatusSuccess)
			if r.Status != types.ReceiptStatusSuccessful {
				status = evm.TxStatusFailed
			}
			return &evm.TransactionReceipt{
				Status:      status,
				BlockNumber: r.BlockNumber.Uint64(),
				TxHash:      r.TxHash.Hex(),
				Logs:        r.Logs,
			}, nil
		}
		if !errors.Is(err, ethereum.NotFound) {
			return nil, fmt.Errorf("receipt %s: %w", txHash, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("receipt %s: %w", txHash, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
