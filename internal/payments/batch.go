package payments

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
)

// order returns the choices to evaluate: batch-settlement choices first
// when the policy prefers them (a stable partition), the seller's order
// otherwise.
func order(rules policy.Rules, choices []requirements.Choice) []requirements.Choice {
	if !rules.PreferBatch() {
		return choices
	}
	out := make([]requirements.Choice, 0, len(choices))
	for _, c := range choices {
		if c.IsBatch() {
			out = append(out, c)
		}
	}
	for _, c := range choices {
		if !c.IsBatch() {
			out = append(out, c)
		}
	}
	return out
}

// batchAllowed applies the batch_settlement rules that are not about the
// amount: enabled, and the channel's withdrawDelay within the cap.
func batchAllowed(rules policy.Rules, c requirements.Choice) *DeniedError {
	if !rules.BatchEnabled() {
		return &DeniedError{Reason: policy.ReasonBatchDisabled, Detail: "the policy does not enable batch_settlement"}
	}
	if limit := rules.BatchSettlement.MaxWithdrawDelay(); c.Batch.WithdrawDelay > limit {
		return &DeniedError{Reason: policy.ReasonWithdrawDelay,
			Detail: fmt.Sprintf("withdrawDelay %ds is above batch_settlement.max_withdraw_delay_s %d", c.Batch.WithdrawDelay, limit)}
	}
	return nil
}

// authorizeBatch: a batch-settlement intent in authorized has no hold (its
// money moves on the channel when the deposit and the voucher are reserved,
// ADR-0007); it records the requirement and makes sure the channel row
// exists (without locking it).
func authorizeBatch(ctx context.Context, tx pgx.Tx, r ReserveRequest, in intents.Intent, pick *candidate, res Reservation) (Reservation, error) {
	active, err := policy.Active(ctx, tx, r.AgentID)
	if err != nil {
		return Reservation{}, err
	}
	ch, err := channels.Ensure(ctx, tx, channels.EnsureRequest{
		AgentID: r.AgentID, Wallet: r.Wallet, Network: in.Network, Token: in.Asset, Receiver: in.PayTo,
		ReceiverAuthorizer: pick.choice.Batch.ReceiverAuthorizer, WithdrawDelay: pick.choice.Batch.WithdrawDelay,
		Origin: in.Origin, MaxChannels: active.Rules.BatchSettlement.MaxChannels(),
	})
	var d *channels.DeniedError
	if errors.As(err, &d) {
		return Reservation{}, &DeniedError{Reason: d.Reason, Detail: d.Detail}
	}
	if err != nil {
		return Reservation{}, err
	}
	if err := recordRequirement(ctx, tx, in.ID, pick.choice.Requirement, r.Resource, r.Extensions); err != nil {
		return Reservation{}, err
	}
	res.Outcome, res.Intent, res.Channel = OutcomeAuthorized, in, &ch
	return res, nil
}
