// Package mockfacilitator is an x402 facilitator for load tests and demos
// that never touches a chain: the official SDK `exact` facilitator
// (verification rules, EIP-712 signature recovery, payload checks) on top of
// a FacilitatorEvmSigner that answers chain reads from memory and "settles"
// by recording the authorization's nonce. A nonce is accepted once, so a
// replayed authorization fails as it would onchain; balances are unlimited
// and nothing is ever transferred.
//
// It is not a security boundary and must never be pointed at by a seller
// that delivers anything of value.
package mockfacilitator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	exactfacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/facilitator"
)

// ErrAuthorizationUsed is returned when a nonce is settled twice.
var ErrAuthorizationUsed = errors.New("mockfacilitator: authorization is used or canceled")

// Signer implements evm.FacilitatorEvmSigner in memory.
type Signer struct {
	chainID *big.Int
	address common.Address
	assets  map[common.Address]bool

	mu   sync.Mutex
	used map[string]bool // from|nonce of settled authorizations

	// Settled counts accepted settlements.
	Settled atomic.Int64
}

var _ evm.FacilitatorEvmSigner = (*Signer)(nil)

// NewSigner returns a signer for chainID whose token contracts are assets.
func NewSigner(chainID *big.Int, assets ...common.Address) *Signer {
	s := &Signer{
		chainID: new(big.Int).Set(chainID),
		address: common.BytesToAddress(crypto.Keccak256([]byte("spendgate mock facilitator"))[12:]),
		assets:  map[common.Address]bool{},
		used:    map[string]bool{},
	}
	for _, a := range assets {
		s.assets[a] = true
	}
	return s
}

// New returns an SDK facilitator for network (eip155:<chain id>) settling
// through a new Signer, with assets as the token contracts.
func New(network x402.Network, assets ...common.Address) (*x402.X402Facilitator, *Signer, error) {
	id, err := evm.GetEvmChainId(string(network))
	if err != nil {
		return nil, nil, err
	}
	s := NewSigner(id, assets...)
	f := x402.Newx402Facilitator().Register([]x402.Network{network}, exactfacilitator.NewExactEvmScheme(s, nil))
	return f, s, nil
}

// GetAddresses implements evm.FacilitatorEvmSigner.
func (s *Signer) GetAddresses() []string { return []string{s.address.Hex()} }

// GetChainID implements evm.FacilitatorEvmSigner.
func (s *Signer) GetChainID(context.Context) (*big.Int, error) {
	return new(big.Int).Set(s.chainID), nil
}

// GetCode implements evm.FacilitatorEvmSigner: the configured assets are
// contracts, every other address is an EOA (so payers verify with plain
// ECDSA signatures only).
func (s *Signer) GetCode(_ context.Context, address string) ([]byte, error) {
	if !common.IsHexAddress(address) {
		return nil, fmt.Errorf("mockfacilitator: %q is not an address", address)
	}
	if s.assets[common.HexToAddress(address)] {
		return []byte{0x60, 0x80}, nil
	}
	return nil, nil
}

// GetBalance implements evm.FacilitatorEvmSigner: unlimited.
func (s *Signer) GetBalance(context.Context, string, string) (*big.Int, error) {
	return new(big.Int).Lsh(big.NewInt(1), 128), nil
}

// ReadContract implements evm.FacilitatorEvmSigner for the calls the exact
// scheme makes: the transferWithAuthorization simulation (fails for a used
// nonce), authorizationState and balanceOf.
func (s *Signer) ReadContract(_ context.Context, _ string, _ []byte, method string, args ...any) (any, error) {
	switch method {
	case evm.FunctionTransferWithAuthorization:
		key, err := nonceKey(args)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.used[key] {
			return nil, ErrAuthorizationUsed
		}
		return nil, nil
	case "authorizationState":
		if len(args) != 2 {
			return nil, fmt.Errorf("mockfacilitator: authorizationState takes 2 arguments, got %d", len(args))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.used[fmt.Sprint(args[0], "|", args[1])], nil
	case "balanceOf":
		return new(big.Int).Lsh(big.NewInt(1), 128), nil
	default:
		return nil, fmt.Errorf("mockfacilitator: read %s is not supported", method)
	}
}

// VerifyTypedData implements evm.FacilitatorEvmSigner: real EIP-712 hashing
// and ECDSA recovery.
func (s *Signer) VerifyTypedData(_ context.Context, address string, domain evm.TypedDataDomain,
	types map[string][]evm.TypedDataField, primaryType string, message map[string]any, signature []byte,
) (bool, error) {
	hash, err := evm.HashTypedData(domain, types, primaryType, message)
	if err != nil {
		return false, err
	}
	return evm.VerifyEOASignature(hash, signature, common.HexToAddress(address))
}

// WriteContract implements evm.FacilitatorEvmSigner: transferWithAuthorization
// records the nonce (once) and returns a deterministic transaction hash.
func (s *Signer) WriteContract(_ context.Context, _ string, _ []byte, method string, _ []byte, args ...any) (string, error) {
	if method != evm.FunctionTransferWithAuthorization {
		return "", fmt.Errorf("mockfacilitator: write %s is not supported", method)
	}
	key, err := nonceKey(args)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used[key] {
		return "", ErrAuthorizationUsed
	}
	s.used[key] = true
	s.Settled.Add(1)
	return common.BytesToHash(crypto.Keccak256([]byte(key))).Hex(), nil
}

// SendTransaction implements evm.FacilitatorEvmSigner (smart-wallet
// deployment): not supported.
func (s *Signer) SendTransaction(context.Context, string, []byte) (string, error) {
	return "", errors.New("mockfacilitator: raw transactions are not supported")
}

// WaitForTransactionReceipt implements evm.FacilitatorEvmSigner: every
// transaction this signer returned succeeded at once. No logs are returned,
// so the SDK skips its Transfer-event check.
func (s *Signer) WaitForTransactionReceipt(_ context.Context, txHash string) (*evm.TransactionReceipt, error) {
	return &evm.TransactionReceipt{Status: evm.TxStatusSuccess, BlockNumber: 1, TxHash: txHash}, nil
}

// nonceKey is from|nonce of a transferWithAuthorization call (arguments
// from, to, value, validAfter, validBefore, nonce, ...).
func nonceKey(args []any) (string, error) {
	if len(args) < 6 {
		return "", fmt.Errorf("mockfacilitator: transferWithAuthorization with %d arguments", len(args))
	}
	return fmt.Sprint(args[0], "|", args[5]), nil
}

// Handler exposes f as POST /verify, POST /settle and GET /supported in the
// wire format the SDK's HTTPFacilitatorClient speaks. Verification and
// settlement failures are answered with 200 and isValid=false /
// success=false, as public facilitators do.
func Handler(f *x402.X402Facilitator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /supported", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, f.GetSupported())
	})
	mux.HandleFunc("POST /verify", func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeRequest(w, r)
		if !ok {
			return
		}
		resp, err := f.Verify(r.Context(), req.PaymentPayload, req.PaymentRequirements)
		var verr *x402.VerifyError
		switch {
		case errors.As(err, &verr):
			resp = &x402.VerifyResponse{InvalidReason: verr.InvalidReason, InvalidMessage: verr.InvalidMessage, Payer: verr.Payer}
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /settle", func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeRequest(w, r)
		if !ok {
			return
		}
		resp, err := f.Settle(r.Context(), req.PaymentPayload, req.PaymentRequirements)
		var serr *x402.SettleError
		switch {
		case errors.As(err, &serr):
			resp = &x402.SettleResponse{
				ErrorReason:  serr.ErrorReason,
				ErrorMessage: serr.ErrorMessage,
				Payer:        serr.Payer,
				Transaction:  serr.Transaction,
				Network:      serr.Network,
			}
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	return mux
}

type facilitatorRequest struct {
	PaymentPayload      json.RawMessage `json:"paymentPayload"`
	PaymentRequirements json.RawMessage `json:"paymentRequirements"`
}

func decodeRequest(w http.ResponseWriter, r *http.Request) (facilitatorRequest, bool) {
	var req facilitatorRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return req, false
	}
	if len(req.PaymentPayload) == 0 || len(req.PaymentRequirements) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "paymentPayload and paymentRequirements are required"})
		return req, false
	}
	return req, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
