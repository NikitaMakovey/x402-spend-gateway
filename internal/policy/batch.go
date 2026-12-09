package policy

import (
	"errors"
	"fmt"
	"math/big"
)

// Batch-settlement channel limits (ADR-0007).
const (
	// MinWithdrawDelayS and MaxWithdrawDelayS are the contract's bounds of a
	// channel's withdrawDelay.
	MinWithdrawDelayS = 900
	MaxWithdrawDelayS = 2592000
	// DefaultMaxWithdrawDelayS: absent max_withdraw_delay_s accepts only the
	// contract minimum (the SDK seller default).
	DefaultMaxWithdrawDelayS = MinWithdrawDelayS
	// DefaultMaxChannelsPerOrigin: absent max_channels_per_origin.
	DefaultMaxChannelsPerOrigin = 2
)

// BatchSettlementRules are the agent's rules for payment channels:
//
//   - Enabled: batch-settlement requirements may be paid at all;
//   - Prefer (default true): when a seller offers both `exact` and
//     `batch-settlement`, the batch choices are tried first;
//   - DepositAmount: the deposit the gateway makes when a channel needs
//     funds (at least what the request needs; absent: 5 times the request
//     amount, the SDK client's default multiplier). The seller's
//     extra.minDeposit is not followed: a seller asking for more than this
//     refuses the deposit, and the operator decides by setting
//     deposit_amount;
//   - EscrowMax (required): what the agent may have in its channels on one
//     (network, asset), signed or not, at any time;
//   - MaxWithdrawDelayS: the longest withdrawDelay (how long escrow stays
//     locked if the seller stops cooperating) a channel may have;
//   - MaxChannelsPerOrigin: how many open channels one seller can make the
//     agent fund (by rotating receiverAuthorizer, withdrawDelay or payTo).
//
// per_payment_max, the payTo pins, the mandate threshold and the daily
// limits apply to channel payments too; the daily limits count exposure
// increments (ADR-0007).
type BatchSettlementRules struct {
	Enabled              bool    `json:"enabled"`
	Prefer               *bool   `json:"prefer,omitempty"`
	DepositAmount        *Amount `json:"deposit_amount,omitempty"`
	EscrowMax            Amount  `json:"escrow_max"`
	MaxWithdrawDelayS    int     `json:"max_withdraw_delay_s,omitempty"`
	MaxChannelsPerOrigin int     `json:"max_channels_per_origin,omitempty"`
}

func (b *BatchSettlementRules) normalize() error {
	if b.EscrowMax.v == nil || b.EscrowMax.v.Sign() <= 0 {
		return errors.New("policy: batch_settlement.escrow_max is required and must be positive")
	}
	if b.EscrowMax.v.Cmp(maxUint128) > 0 {
		return errors.New("policy: batch_settlement.escrow_max is above 2^128-1")
	}
	if b.DepositAmount != nil {
		if b.DepositAmount.v == nil || b.DepositAmount.v.Sign() <= 0 {
			return errors.New("policy: batch_settlement.deposit_amount must be positive")
		}
		if b.DepositAmount.v.Cmp(b.EscrowMax.v) > 0 {
			return errors.New("policy: batch_settlement.deposit_amount is above escrow_max")
		}
	}
	if b.MaxWithdrawDelayS != 0 && (b.MaxWithdrawDelayS < MinWithdrawDelayS || b.MaxWithdrawDelayS > MaxWithdrawDelayS) {
		return fmt.Errorf("policy: batch_settlement.max_withdraw_delay_s must be between %d and %d",
			MinWithdrawDelayS, MaxWithdrawDelayS)
	}
	if b.MaxChannelsPerOrigin < 0 || b.MaxChannelsPerOrigin > 100 {
		return errors.New("policy: batch_settlement.max_channels_per_origin must be between 1 and 100")
	}
	return nil
}

var maxUint128 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

// BatchEnabled reports whether the rules allow batch-settlement payments.
func (r Rules) BatchEnabled() bool { return r.BatchSettlement != nil && r.BatchSettlement.Enabled }

// PreferBatch reports whether batch choices go before `exact` ones.
func (r Rules) PreferBatch() bool {
	return r.BatchEnabled() && (r.BatchSettlement.Prefer == nil || *r.BatchSettlement.Prefer)
}

// MaxWithdrawDelay is the effective max_withdraw_delay_s.
func (b *BatchSettlementRules) MaxWithdrawDelay() int {
	if b == nil || b.MaxWithdrawDelayS == 0 {
		return DefaultMaxWithdrawDelayS
	}
	return b.MaxWithdrawDelayS
}

// MaxChannels is the effective max_channels_per_origin.
func (b *BatchSettlementRules) MaxChannels() int {
	if b == nil || b.MaxChannelsPerOrigin == 0 {
		return DefaultMaxChannelsPerOrigin
	}
	return b.MaxChannelsPerOrigin
}

// Deposit is the configured deposit amount, or nil.
func (b *BatchSettlementRules) Deposit() *big.Int {
	if b == nil || b.DepositAmount == nil {
		return nil
	}
	return b.DepositAmount.Int()
}

// CheckExposure decides whether a channel hold of increment fits the daily
// limits: spent + held + increment within daily_max, and within the
// origin's daily_max when it has one. It is the evaluation for a voucher,
// whose increment can be below the request amount (ADR-0007).
func CheckExposure(r Rules, origin string, u Usage, increment *big.Int) Decision {
	if day := sum(u.DaySpent, u.DayHeld, increment); day.Cmp(r.DailyMax.Int()) > 0 {
		return deny(ReasonDailyLimit, "spent %s + held %s + exposure %s is above daily_max %s",
			orZero(u.DaySpent), orZero(u.DayHeld), increment, r.DailyMax)
	}
	if o := r.Origin(origin); o != nil && o.DailyMax != nil {
		if at := sum(u.OriginSpent, u.OriginHeld, increment); at.Cmp(o.DailyMax.Int()) > 0 {
			return deny(ReasonOriginDailyLimit, "spent %s + held %s + exposure %s at %s is above its daily_max %s",
				orZero(u.OriginSpent), orZero(u.OriginHeld), increment, origin, o.DailyMax)
		}
	}
	return Decision{Outcome: Allow}
}
