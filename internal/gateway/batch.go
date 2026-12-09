package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	x402 "github.com/x402-foundation/x402/go/v2"
	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"
	bsclient "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/client"
	"github.com/x402-foundation/x402/go/v2/types"
	"go.opentelemetry.io/otel/attribute"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// CodeChannelBusy: another request is paying on the same channel (here or
// at the seller); retryable with the same Idempotency-Key.
const CodeChannelBusy = "channel_busy"

// DefaultDepositMultiplier sizes a deposit without a policy deposit_amount:
// this many times the request amount (the SDK client's default).
const DefaultDepositMultiplier = bsclient.DefaultDepositMultiplier

// BatchConfig configures batch-settlement payments (ADR-0007).
type BatchConfig struct {
	// LeaseTimeout bounds one payment on a channel (CHANNEL_LEASE_TIMEOUT);
	// it must exceed the egress timeout. Zero means channels.DefaultLeaseTimeout.
	LeaseTimeout time.Duration
	// LeaseWait is how long a payment waits for a busy channel before 409
	// channel_busy (CHANNEL_LEASE_WAIT). Zero means channels.DefaultLeaseWait.
	LeaseWait time.Duration
	// Reader reads channels(id) at the latest block, for the SDK client's
	// session recovery only. Nil disables recovery.
	Reader signer.ContractReader
}

// payBatch pays a batch-settlement intent on its channel: lease the
// channel, let the SDK client build the payload through the channel signer
// (each signature after its reservation, I3), check the payload against
// the reservations (I10), store it (I4), send it, and record the answer.
func (x *exchange) payBatch(in intents.Intent, ch channels.Channel) idempotency.Response {
	ctx, span := telemetry.Start(x.ctx, "channels.acquire_lease", attribute.String("spendgate.intent_id", in.ID.String()))
	lease, err := channels.AcquireLease(ctx, x.s.cfg.DB, ch.ID, x.leaseTimeout(), x.leaseWait())
	telemetry.End(span, err)
	if errors.Is(err, channels.ErrBusy) {
		// Nothing was signed: the retry with the same key continues this intent.
		r := errorResponse(http.StatusConflict, CodeChannelBusy,
			"another payment is in progress on this channel; retry with the same Idempotency-Key", intentHeader(in.ID))
		r.Header.Set("Retry-After", "1")
		return x.release(r)
	}
	if err != nil {
		x.s.cfg.Log.Error("channel lease", "intent", in.ID, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	defer func() {
		if err := channels.ReleaseLease(context.WithoutCancel(x.ctx), x.s.cfg.DB, ch.ID, lease); err != nil {
			x.s.cfg.Log.Error("release channel lease", "channel", ch.IDHex(), "err", err)
		}
	}()
	acc, err := payments.LoadAccepted(x.ctx, x.s.cfg.DB, in.ID)
	if err != nil {
		x.s.cfg.Log.Error("load requirement", "intent", in.ID, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	if err := matchesBatchIntent(acc.Requirement, in); err != nil {
		x.s.cfg.Log.Error("requirement does not match intent", "intent", in.ID, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	return x.batchAttempt(in, ch, acc, 1)
}

// batchAttempt signs, checks, stores and sends one payload.
func (x *exchange) batchAttempt(in intents.Intent, ch channels.Channel, acc payments.Accepted, attempt int) idempotency.Response {
	cs, err := x.s.cfg.Signer.ChannelSigner(x.ctx, x.s.cfg.DB, in, ch, attempt, x.s.cfg.Batch.Reader)
	if err != nil {
		x.s.cfg.Log.Error("channel signer", "intent", in.ID, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "signing failed", intentHeader(in.ID)))
	}
	scheme := x.batchScheme(cs, ch)
	payload, err := scheme.CreatePaymentPayload(x.ctx, acc.Requirement, x402.PaymentPayloadContext{})
	if err != nil {
		if attempt > 1 {
			return x.correctiveFailed(in, err)
		}
		return x.batchSignFailed(in, err)
	}
	payload.X402Version, payload.Accepted, payload.Resource, payload.Extensions = 2, acc.Requirement, acc.Resource, acc.Extensions
	if err := channels.CheckPayload(x.ctx, x.s.cfg.DB, ch, cs.VoucherID, cs.DepositID, payload); err != nil {
		x.s.cfg.Log.Error("payload does not match the reservations (I10)", "intent", in.ID, "err", err)
		if attempt > 1 {
			return x.correctiveFailed(in, err)
		}
		return x.voidBatch(in, "the built payload did not match the reservations", http.StatusInternalServerError, CodeInternal)
	}
	if err := channels.StorePayload(x.ctx, x.s.cfg.DB, in.ID, attempt, payload); err != nil {
		x.s.cfg.Log.Error("store payload", "intent", in.ID, "err", err)
		// Signed but never sent: a retry finds no payload and voids the intent.
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	if h := x.s.cfg.TestHooks.AfterSign; h != nil {
		if err := h(x.ctx, in.ID); err != nil {
			return crashed(err)
		}
	}
	return x.sendBatch(in, ch, acc, scheme, payload, attempt)
}

// sendBatch sends a stored payload and records the answer. attempt 1 may
// be followed by one corrective attempt 2.
func (x *exchange) sendBatch(in intents.Intent, ch channels.Channel, acc payments.Accepted, scheme *bsclient.BatchSettlementEvmScheme,
	payload types.PaymentPayload, attempt int,
) idempotency.Response {
	raw, err := json.Marshal(payload)
	if err != nil {
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	out, sendErr := x.send(base64.StdEncoding.EncodeToString(raw))
	if h := x.s.cfg.TestHooks.AfterSend; h != nil {
		if err := h(x.ctx, in.ID); err != nil {
			return crashed(err)
		}
	}
	if sendErr == nil && out.Status == http.StatusPaymentRequired {
		if pr, err := parsePaymentRequired(out.Header.Get(HeaderPaymentRequired)); err == nil {
			switch pr.Error {
			case batchsettlement.ErrCumulativeAmountMismatch, batchsettlement.ErrCumulativeBelowClaimed:
				if attempt == 1 {
					res, err := scheme.OnPaymentResponse(x.ctx, x402.PaymentResponseContext{
						PaymentRequired: &pr, PaymentPayload: payload, Requirements: acc.Requirement,
					})
					if err == nil && res.Recovered {
						x.s.cfg.Log.Info("corrective 402: retrying with the seller's channel state", "intent", in.ID)
						return x.batchAttempt(in, ch, acc, 2)
					}
				}
			case batchsettlement.ErrChannelBusy:
				return x.recordBatch(in, errorResponse(http.StatusConflict, CodeChannelBusy,
					"the seller reports the channel busy; retry with the same Idempotency-Key", intentHeader(in.ID)), false)
			}
		}
	}
	if sendErr != nil {
		resp := x.upstreamError(sendErr)
		return x.recordBatch(in, errorResponse(resp.Status, CodePaymentNotDelivered,
			"the signed payment may not have reached the seller; retry with the same Idempotency-Key to resend it",
			map[string]any{"cause": errorCode(resp), "intent_id": in.ID.String()}), false)
	}
	resp := passthrough(out, in.ID)
	if out.Status < 300 {
		x.onBatchResponse(in, scheme, acc, payload, out)
	}
	return x.recordBatch(in, resp, true)
}

// onBatchResponse feeds the seller's PAYMENT-RESPONSE to the SDK session
// (the cumulative base of the next voucher) and records the reported
// charge. Both are seller claims: the ledger waits for the chain.
func (x *exchange) onBatchResponse(in intents.Intent, scheme *bsclient.BatchSettlementEvmScheme, acc payments.Accepted,
	payload types.PaymentPayload, out *egress.Response,
) {
	header := out.Header.Get(HeaderPaymentResponse)
	raw, err := base64.StdEncoding.DecodeString(header)
	if header == "" || err != nil {
		return
	}
	var sr x402.SettleResponse
	if err := json.Unmarshal(raw, &sr); err != nil {
		return
	}
	if _, err := scheme.OnPaymentResponse(x.ctx, x402.PaymentResponseContext{
		SettleResponse: &sr, PaymentPayload: payload, Requirements: acc.Requirement,
	}); err != nil {
		x.s.cfg.Log.Warn("seller payment response not applied to the channel session", "intent", in.ID, "err", err)
	}
	if s, ok := sr.Extra["chargedAmount"].(string); ok {
		if v, ok := new(big.Int).SetString(s, 10); ok {
			if err := channels.RecordCharge(x.ctx, x.s.cfg.DB, in.ID, v); err != nil {
				x.s.cfg.Log.Warn("record reported charge", "intent", in.ID, "err", err)
			}
		}
	}
}

// recordBatch marks the intent submitted (the payload left the gateway)
// and completes the key, or releases it when the retry should resend.
func (x *exchange) recordBatch(in intents.Intent, resp idempotency.Response, complete bool) idempotency.Response {
	err := store.InTx(x.ctx, x.s.cfg.DB, func(tx pgx.Tx) error {
		err := intents.Transition(x.ctx, tx, in.ID, intents.StateAuthorized, intents.StateSubmitted)
		var conflict *intents.StateConflictError
		if errors.As(err, &conflict) {
			err = nil
		}
		if err != nil {
			return err
		}
		if !complete {
			return x.lock.Release(x.ctx, tx)
		}
		return x.lock.Complete(x.ctx, tx, resp)
	})
	result := "submitted"
	if !complete {
		result = "not_delivered"
	}
	telemetry.Payments.WithLabelValues(channels.SchemeBatch, result).Inc()
	if err != nil {
		x.s.cfg.Log.Error("record submission", "intent", in.ID, "err", err)
		return errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID))
	}
	x.s.cfg.Log.Info("channel payment submitted", "agent", x.agent.ID, "intent", in.ID, "seller_status", resp.Status)
	return resp
}

// batchSignFailed maps a failure while the SDK built the payload. Nothing
// left the gateway: the intent is voided (a signed deposit stays reserved
// until the finality poller sees it expire unused).
func (x *exchange) batchSignFailed(in intents.Intent, err error) idempotency.Response {
	var denied *channels.DeniedError
	switch {
	case errors.As(err, &denied):
		telemetry.PolicyDenials.WithLabelValues(string(denied.Reason)).Inc()
		x.s.cfg.Log.Info("channel payment denied by policy", "agent", x.agent.ID, "intent", in.ID, "reason", denied.Reason)
		resp := x.voidBatchResp(in, "denied: "+string(denied.Reason))
		if resp != nil {
			return *resp
		}
		r := errorResponse(http.StatusForbidden, CodePolicyDenied, denied.Detail,
			map[string]any{"reason": denied.Reason, "intent_id": in.ID.String()})
		return x.complete(r)
	case errors.Is(err, ledger.ErrInsufficientFunds):
		if resp := x.voidBatchResp(in, "insufficient funds for the channel deposit"); resp != nil {
			return *resp
		}
		return x.complete(errorResponse(http.StatusForbidden, CodeInsufficientFunds,
			"the wallet's available balance does not cover the channel deposit", intentHeader(in.ID)))
	}
	x.s.cfg.Log.Error("build channel payment", "intent", in.ID, "err", err)
	return x.voidBatch(in, "building the channel payment failed", http.StatusInternalServerError, CodeInternal)
}

// correctiveFailed answers a corrective attempt 2 that could not be built
// or checked. Attempt 1's payload was sent, so its voucher can be claimed:
// the intent is submitted (claims settle it), never voided; unsigned
// deposit reservations of attempt 2 are voided. ErrOvercharge is a seller
// that reported the voucher it was just sent as already charged, which
// would pay the request twice.
func (x *exchange) correctiveFailed(in intents.Intent, err error) idempotency.Response {
	msg := "the seller's corrective 402 could not be paid; the first signed payment was sent and may still be claimed"
	if errors.Is(err, channels.ErrOvercharge) {
		telemetry.BatchCorrectiveFailures.WithLabelValues("overcharge").Inc()
		x.s.cfg.Log.Warn("ALERT the seller's corrective 402 would pay the same request twice; not signing again",
			"agent", x.agent.ID, "intent", in.ID, "origin", in.Origin, "err", err)
		msg = "the seller's corrective 402 reports the payment it was just sent as already charged (paying it would pay the request twice); " +
			"not paid again. The first signed payment was sent and may still be claimed"
	} else {
		telemetry.BatchCorrectiveFailures.WithLabelValues("failed").Inc()
		x.s.cfg.Log.Error("corrective channel payment failed", "intent", in.ID, "err", err)
	}
	if resp := x.voidBatchResp(in, "corrective payment failed"); resp != nil {
		return *resp
	}
	return x.recordBatch(in, errorResponse(http.StatusBadGateway, CodeIntentResolved, msg, intentHeader(in.ID)), true)
}

// voidBatch voids the intent (nothing was sent) and completes the key.
func (x *exchange) voidBatch(in intents.Intent, reason string, status int, code string) idempotency.Response {
	if resp := x.voidBatchResp(in, reason); resp != nil {
		return *resp
	}
	return x.complete(errorResponse(status, code, reason, intentHeader(in.ID)))
}

func (x *exchange) voidBatchResp(in intents.Intent, reason string) *idempotency.Response {
	err := store.InTx(x.ctx, x.s.cfg.DB, func(tx pgx.Tx) error {
		_, err := channels.VoidIntent(x.ctx, tx, in.ID, reason)
		return err
	})
	if err != nil {
		x.s.cfg.Log.Error("void channel intent", "intent", in.ID, "err", err)
		r := x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
		return &r
	}
	return nil
}

// resumeBatch continues a batch intent recorded by an earlier holder of
// the key: the stored payload of its last attempt is sent again (never a
// new signature, I4). A signed voucher without a stored payload never left
// the gateway: the intent is voided. Nothing signed: it is paid now.
func (x *exchange) resumeBatch(in intents.Intent) idempotency.Response {
	ch, err := x.intentChannel(in)
	if err != nil {
		x.s.cfg.Log.Error("resume channel payment", "intent", in.ID, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	payload, attempt, err := channels.LastPayload(x.ctx, x.s.cfg.DB, in.ID)
	switch {
	case errors.Is(err, channels.ErrNoPayload):
		signed, err := channels.HasSignedVoucher(x.ctx, x.s.cfg.DB, in.ID)
		if err != nil {
			return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
		}
		if signed {
			resp := x.voidBatch(in, "the signed payment was never sent (lost before it was stored)", http.StatusGone, CodeIntentResolved)
			return resp
		}
		x.s.cfg.Log.Info("resuming channel payment", "agent", x.agent.ID, "intent", in.ID)
		return x.payBatch(in, ch)
	case err != nil:
		x.s.cfg.Log.Error("load payload", "intent", in.ID, "err", err)
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	lease, err := channels.AcquireLease(x.ctx, x.s.cfg.DB, ch.ID, x.leaseTimeout(), x.leaseWait())
	if errors.Is(err, channels.ErrBusy) {
		return x.release(errorResponse(http.StatusConflict, CodeChannelBusy,
			"another payment is in progress on this channel; retry with the same Idempotency-Key", intentHeader(in.ID)))
	}
	if err != nil {
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	defer func() { _ = channels.ReleaseLease(context.WithoutCancel(x.ctx), x.s.cfg.DB, ch.ID, lease) }()
	acc, err := payments.LoadAccepted(x.ctx, x.s.cfg.DB, in.ID)
	if err != nil {
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	cs, err := x.s.cfg.Signer.ChannelSigner(x.ctx, x.s.cfg.DB, in, ch, attempt, x.s.cfg.Batch.Reader)
	if err != nil {
		return x.release(errorResponse(http.StatusInternalServerError, CodeInternal, "internal error", intentHeader(in.ID)))
	}
	x.s.cfg.Log.Info("resending stored channel payment", "agent", x.agent.ID, "intent", in.ID, "attempt", attempt)
	// attempt 2 marks the corrective retry as used.
	return x.sendBatch(in, ch, acc, x.batchScheme(cs, ch), payload, 2)
}

// intentChannel finds the channel of a batch intent from its stored
// requirement (Reserve created it).
func (x *exchange) intentChannel(in intents.Intent) (channels.Channel, error) {
	acc, err := payments.LoadAccepted(x.ctx, x.s.cfg.DB, in.ID)
	if err != nil {
		return channels.Channel{}, err
	}
	c, err := x.s.cfg.Policy.Check(acc.Requirement)
	if err != nil || c.Batch == nil {
		return channels.Channel{}, fmt.Errorf("stored requirement is not an acceptable batch-settlement requirement: %w", err)
	}
	var ch channels.Channel
	err = store.InTx(x.ctx, x.s.cfg.DB, func(tx pgx.Tx) error {
		var err error
		ch, err = channels.Ensure(x.ctx, tx, channels.EnsureRequest{
			AgentID: in.AgentID, Wallet: x.agent.Wallet, Network: in.Network, Token: in.Asset, Receiver: in.PayTo,
			ReceiverAuthorizer: c.Batch.ReceiverAuthorizer, WithdrawDelay: c.Batch.WithdrawDelay, Origin: in.Origin,
		})
		return err
	})
	return ch, err
}

// batchScheme is the SDK client for one channel: sessions in the channel
// row, the channel's salt, and the policy's deposit size.
func (x *exchange) batchScheme(cs *signer.ChannelSigner, ch channels.Channel) *bsclient.BatchSettlementEvmScheme {
	return bsclient.NewBatchSettlementEvmScheme(cs, &bsclient.BatchSettlementEvmSchemeOptions{
		Storage:         &channels.ClientStorage{DB: x.s.cfg.DB},
		Salt:            ch.SaltString(),
		PayerAuthorizer: ch.PayerAuthorizer.Hex(),
		DepositStrategy: x.depositStrategy(ch),
	})
}

// depositStrategy sizes a deposit: the policy's deposit_amount, or else
// DefaultDepositMultiplier times the request amount (never the seller's
// extra.minDeposit, which would let the seller size the agent's escrow);
// at least what the request needs; trimmed to the room left under
// escrow_max when that still covers the request. The reservation is the
// binding check.
func (x *exchange) depositStrategy(ch channels.Channel) bsclient.DepositStrategy {
	return func(ctx context.Context, c bsclient.DepositStrategyContext) (bsclient.DepositStrategyResult, error) {
		minimum, ok := new(big.Int).SetString(c.MinimumDepositAmount, 10)
		if !ok {
			return bsclient.DepositStrategyResult{}, fmt.Errorf("deposit: minimum %q", c.MinimumDepositAmount)
		}
		request, _ := new(big.Int).SetString(c.RequestAmount, 10)
		active, err := policy.Active(ctx, x.s.cfg.DB, ch.AgentID)
		if err != nil {
			return bsclient.DepositStrategyResult{}, err
		}
		var room *big.Int
		if active.Rules.BatchSettlement != nil {
			open, err := channels.OpenEscrow(ctx, x.s.cfg.DB, ch.AgentID, ch.Network, ch.Token)
			if err != nil {
				return bsclient.DepositStrategyResult{}, err
			}
			room = new(big.Int).Sub(active.Rules.BatchSettlement.EscrowMax.Int(), open)
		}
		// c.DepositAmount (the seller's extra.minDeposit) is deliberately unused.
		amount := depositSize(minimum, request, active.Rules.BatchSettlement.Deposit(), room)
		return bsclient.DepositStrategyResult{Amount: amount.String()}, nil
	}
}

// depositSize is the sizing rule of depositStrategy: want (the policy's
// deposit_amount) or DefaultDepositMultiplier × request, at least minimum (what
// the request needs), trimmed to room (escrow_max − open escrow; nil = no cap)
// when room still covers the minimum.
func depositSize(minimum, request, want, room *big.Int) *big.Int {
	amount := new(big.Int).Set(minimum)
	switch {
	case want != nil:
		if want.Cmp(amount) > 0 {
			amount.Set(want)
		}
	case request != nil:
		if def := new(big.Int).Mul(request, big.NewInt(DefaultDepositMultiplier)); def.Cmp(amount) > 0 {
			amount.Set(def)
		}
	}
	if room != nil && amount.Cmp(room) > 0 && room.Cmp(minimum) >= 0 {
		amount.Set(room)
	}
	return amount
}

func (x *exchange) leaseTimeout() time.Duration {
	if x.s.cfg.Batch.LeaseTimeout > 0 {
		return x.s.cfg.Batch.LeaseTimeout
	}
	return channels.DefaultLeaseTimeout
}

func (x *exchange) leaseWait() time.Duration {
	if x.s.cfg.Batch.LeaseWait > 0 {
		return x.s.cfg.Batch.LeaseWait
	}
	return channels.DefaultLeaseWait
}

// matchesBatchIntent: the stored requirement describes the intent (I10).
func matchesBatchIntent(acc types.PaymentRequirements, in intents.Intent) error {
	switch {
	case acc.Scheme != in.Scheme || acc.Network != in.Network:
		return fmt.Errorf("%w: scheme/network", signer.ErrMismatch)
	case !common.IsHexAddress(acc.Asset) || common.HexToAddress(acc.Asset) != in.Asset:
		return fmt.Errorf("%w: asset", signer.ErrMismatch)
	case !common.IsHexAddress(acc.PayTo) || common.HexToAddress(acc.PayTo) != in.PayTo:
		return fmt.Errorf("%w: payee", signer.ErrMismatch)
	case acc.Amount != in.Amount.String():
		return fmt.Errorf("%w: amount", signer.ErrMismatch)
	}
	return nil
}
