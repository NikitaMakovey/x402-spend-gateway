package requirements

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	"github.com/x402-foundation/x402/go/v2/types"
)

// Batch-settlement bounds (the contract's withdrawDelay range).
const (
	MinWithdrawDelay = 900
	MaxWithdrawDelay = 2592000
)

var maxUint128 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

// BatchTerms are the channel terms of a batch-settlement requirement.
type BatchTerms struct {
	ReceiverAuthorizer common.Address
	WithdrawDelay      int
	// MinDeposit is extra.minDeposit, or nil.
	MinDeposit *big.Int
}

// checkBatch accepts a batch-settlement requirement (ADR-0007) iff: the
// asset is allowlisted with extra.name/extra.version equal to the pinned
// domain (the deposit is an EIP-3009 authorization under it); amount is
// positive and fits uint128 (the contract's amounts); payTo is non-zero;
// maxTimeoutSeconds is within the bounds (it is the deposit authorization's
// window, I11); extra.receiverAuthorizer is a non-zero address;
// extra.withdrawDelay is an integer in the contract's range; the deposit
// goes through EIP-3009 (assetTransferMethod absent or eip3009); the seller
// manages vouchers (voucherManager absent or server) and asks for no refund
// authorizer; extra.minDeposit, when present, is a canonical integer at
// least the amount.
func (p Policy) checkBatch(r types.PaymentRequirements) (Choice, error) {
	asset, err := checkAssetAndDomain(p.Allowlist, r.Network, r.Asset, r.Extra)
	if err != nil {
		return Choice{}, err
	}
	amount, ok := evm.ParseUint256String(r.Amount)
	if !ok || amount.Sign() <= 0 || amount.String() != r.Amount || amount.Cmp(maxUint128) > 0 {
		return Choice{}, fmt.Errorf("amount %q is not a positive uint128", r.Amount)
	}
	if !common.IsHexAddress(r.PayTo) || common.HexToAddress(r.PayTo) == (common.Address{}) {
		return Choice{}, fmt.Errorf("payTo %q is not a non-zero address", r.PayTo)
	}
	window, err := p.window(r.MaxTimeoutSeconds)
	if err != nil {
		return Choice{}, err
	}
	ra, _ := r.Extra["receiverAuthorizer"].(string)
	if !common.IsHexAddress(ra) || common.HexToAddress(ra) == (common.Address{}) {
		return Choice{}, errors.New("extra.receiverAuthorizer is not a non-zero address")
	}
	delay, ok := integral(r.Extra["withdrawDelay"])
	if !ok || delay < MinWithdrawDelay || delay > MaxWithdrawDelay {
		return Choice{}, fmt.Errorf("extra.withdrawDelay %v is not an integer in [%d, %d]",
			r.Extra["withdrawDelay"], MinWithdrawDelay, MaxWithdrawDelay)
	}
	if !optionalStringIs(r.Extra, "voucherManager", "server") {
		return Choice{}, fmt.Errorf("extra.voucherManager %v is not server", r.Extra["voucherManager"])
	}
	if v, ok := r.Extra["refundAuthorizer"]; ok && v != nil {
		return Choice{}, errors.New("extra.refundAuthorizer is not supported")
	}
	terms := &BatchTerms{ReceiverAuthorizer: common.HexToAddress(ra), WithdrawDelay: int(delay)}
	if v, ok := r.Extra["minDeposit"]; ok && v != nil {
		s, isString := v.(string)
		m, ok := evm.ParseUint256String(s)
		if !isString || !ok || m.String() != s || m.Cmp(amount) < 0 || m.Cmp(maxUint128) > 0 {
			return Choice{}, fmt.Errorf("extra.minDeposit %v is not an integer of at least the amount", v)
		}
		terms.MinDeposit = m
	}
	return Choice{
		Requirement: r,
		Asset:       asset,
		Token:       common.HexToAddress(r.Asset),
		PayTo:       common.HexToAddress(r.PayTo),
		Amount:      amount,
		Window:      window,
		Batch:       terms,
	}, nil
}

// window checks maxTimeoutSeconds against the bounds.
func (p Policy) window(seconds int) (time.Duration, error) {
	if seconds <= 0 || int64(seconds) > int64(p.maxTimeout()/time.Second) {
		return 0, fmt.Errorf("maxTimeoutSeconds %d is above the cap of %d", seconds, int(p.maxTimeout()/time.Second))
	}
	timeout := time.Duration(seconds) * time.Second
	if timeout < p.minTimeout() {
		return 0, fmt.Errorf("maxTimeoutSeconds %d is below the minimum of %d", seconds, int(p.minTimeout()/time.Second))
	}
	return min(timeout, p.maxTimeout()), nil
}

// integral reads a JSON number that is an exact integer.
func integral(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || n < math.MinInt32 || n > math.MaxInt32 {
			return 0, false
		}
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

func (p Policy) schemes() string {
	if p.BatchSettlement {
		return SchemeExact + `" or "` + SchemeBatch
	}
	return SchemeExact
}

// IsBatch reports whether the choice is a batch-settlement requirement.
func (c Choice) IsBatch() bool { return c.Batch != nil }
