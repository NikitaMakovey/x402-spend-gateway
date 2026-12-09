// Package payments holds the money-moving step of the `exact` flow that must
// be atomic: Reserve evaluates the agent's spend policy against its budget,
// then creates the intent, the ledger hold, the EIP-3009 nonce and validity
// window, and the accepted requirement in the caller's transaction, or asks
// for a human mandate instead. The nonce is committed before anything is
// signed (I3); the window is computed by the gateway, never taken from the
// seller (I11).
package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/x402-foundation/x402/go/v2/types"
	"go.opentelemetry.io/otel/attribute"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// ValidAfterSkew backdates validAfter, so a chain whose clock is slightly
// behind the gateway's still accepts the authorization immediately (EIP-3009
// requires block.timestamp > validAfter).
const ValidAfterSkew = 60 * time.Second

// ReserveRequest describes a payment the seller asked for.
type ReserveRequest struct {
	AgentID uuid.UUID
	Wallet  common.Address
	// URL is the URL the agent asked to fetch (egress-validated). Its origin
	// is the counterparty; it is the intent's resource_url.
	URL *url.URL
	// Choices are the seller's requirements that passed the gateway's
	// requirements policy, in the seller's order of preference. The first one
	// the agent's policy does not deny is used (one matching an approved
	// mandate is preferred when resuming).
	Choices []requirements.Choice
	// Resource and Extensions come from the seller's PAYMENT-REQUIRED and are
	// echoed in the PaymentPayload. Resource.URL must name URL.
	Resource   *types.ResourceInfo
	Extensions map[string]any
	Now        time.Time
	// MandateTTL is the lifetime of a new mandate; zero means
	// mandates.DefaultTTL.
	MandateTTL time.Duration
	// Resume is the approval_required intent this request retries (the
	// Idempotency-Key's recovery point), or uuid.Nil for a new payment.
	Resume uuid.UUID
	// Method, RequestHash and Body describe what the paid request does
	// (its HTTP method, the Idempotency-Key request hash over method, URL,
	// headers and body, and the body). A mandate shows them to the operator,
	// and its hash covers the method and the request hash, so an approval
	// covers exactly this request. An empty Method means GET.
	Method      string
	RequestHash [32]byte
	Body        string
}

// Outcome of Reserve.
type Outcome string

// Outcomes.
const (
	// OutcomeAuthorized: intent authorized with a hold and an unsigned
	// authorization; sign and pay it.
	OutcomeAuthorized Outcome = "authorized"
	// OutcomeApprovalRequired: intent approval_required with a pending
	// mandate; nothing held, nothing to sign.
	OutcomeApprovalRequired Outcome = "approval_required"
	// OutcomeMandateRejected / OutcomeMandateExpired: the resumed intent's
	// mandate was rejected or expired (the intent is failed or expired).
	OutcomeMandateRejected Outcome = "mandate_rejected"
	OutcomeMandateExpired  Outcome = "mandate_expired"
)

// Reservation is the result of Reserve.
type Reservation struct {
	Outcome       Outcome
	Intent        intents.Intent
	Authorization intents.Authorization // OutcomeAuthorized only, `exact`
	// Channel is the channel of an authorized batch-settlement intent.
	Channel       *channels.Channel
	Choice        requirements.Choice
	PolicyVersion int
	// Mandate is the pending mandate (OutcomeApprovalRequired), the mandate
	// that was used (OutcomeAuthorized after approval), or the rejected or
	// expired one.
	Mandate *mandates.Mandate
	// Superseded is the mandate this request replaced because the seller's
	// requirements changed after it was requested.
	Superseded *mandates.Mandate
}

// DeniedError is a policy denial. Nothing was written: no intent, no hold.
type DeniedError struct {
	Reason policy.Reason
	Detail string
}

func (e *DeniedError) Error() string {
	return fmt.Sprintf("payments: policy denied (%s): %s", e.Reason, e.Detail)
}

// ErrNotResumable: Resume names an intent that is not waiting for approval.
var ErrNotResumable = errors.New("payments: intent is not waiting for approval")

type candidate struct {
	choice   requirements.Choice
	decision policy.Decision
	hash     [32]byte
}

// Reserve runs one reservation in tx, which must be READ COMMITTED
// (store.InTx). Lock order: the agent row (FOR SHARE), the budget row and
// the counterparty row (budgets.Lock), then, when resuming, the mandate and
// the intent. The agent row lock conflicts with policy.Put (FOR NO KEY
// UPDATE on the same row), so the policy read here stays the active one
// until this transaction ends: a policy put while a reservation runs waits
// for it, and a reservation started while a put is open waits for the put
// and then reads the new version.
//
//   - no active policy, or every choice denied: *DeniedError, nothing written
//     (the caller rolls back);
//   - a choice needs a mandate: intent approval_required + pending mandate;
//   - resuming an approved mandate whose requirements hash still matches,
//     with the amount within max_amount, unexpired, and every rule but the
//     threshold passing: the mandate is consumed and the same intent is
//     authorized with a hold;
//   - resuming after the seller changed the requirements: the old mandate is
//     superseded, its intent failed, and the new requirements are evaluated
//     as a new payment (usually a new mandate);
//   - otherwise: intent authorized, hold, nonce and window, requirement.
//
// The hold fails with ledger.ErrInsufficientFunds when the wallet cannot
// cover it; the projection trigger moves the budget in the same transaction.
func Reserve(ctx context.Context, tx pgx.Tx, r ReserveRequest) (Reservation, error) {
	if len(r.Choices) == 0 || r.URL == nil {
		return Reservation{}, errors.New("payments: nothing to reserve")
	}
	if r.Method == "" {
		r.Method = "GET"
	}
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT true FROM agents WHERE id = $1 FOR SHARE`, r.AgentID).Scan(&locked); err != nil {
		return Reservation{}, fmt.Errorf("payments: lock agent: %w", err)
	}
	active, err := policy.Active(ctx, tx, r.AgentID)
	if errors.Is(err, policy.ErrNoPolicy) {
		return Reservation{}, &DeniedError{Reason: policy.ReasonNoPolicy, Detail: "the agent has no active spend policy"}
	}
	if err != nil {
		return Reservation{}, err
	}
	rules := active.Rules
	origin := policy.Origin(r.URL)
	period := budgets.Period(r.Now)
	var originMax *big.Int
	if o := rules.Origin(origin); o != nil && o.DailyMax != nil {
		originMax = o.DailyMax.Int()
	}
	// FOR UPDATE on the budget and counterparty rows: where concurrent
	// payments of one agent queue (the span shows the wait).
	lctx, lspan := telemetry.Start(ctx, "budgets.lock")
	usage, err := budgets.Lock(lctx, tx, r.AgentID, period, rules.DailyMax.Int(), origin, originMax)
	telemetry.End(lspan, err)
	if err != nil {
		return Reservation{}, err
	}

	var (
		prev *intents.Intent
		m    *mandates.Mandate
	)
	if r.Resume != uuid.Nil {
		mm, err := mandates.ForIntentForUpdate(ctx, tx, r.Resume)
		if errors.Is(err, mandates.ErrNotFound) {
			return Reservation{}, fmt.Errorf("%w: intent %s has no mandate", ErrNotResumable, r.Resume)
		}
		if err != nil {
			return Reservation{}, err
		}
		in, err := intents.GetForUpdate(ctx, tx, r.Resume)
		if err != nil {
			return Reservation{}, err
		}
		if in.AgentID != r.AgentID || mm.AgentID != r.AgentID {
			return Reservation{}, fmt.Errorf("%w: intent %s belongs to another agent", ErrNotResumable, in.ID)
		}
		if (mm.Status == mandates.StatusPending || mm.Status == mandates.StatusApproved) &&
			mm.ConsumedAt == nil && !r.Now.Before(mm.ExpiresAt) {
			if mm, err = mandates.Expire(ctx, tx, mm); err != nil {
				return Reservation{}, err
			}
			in.State = intents.StateExpired
		}
		switch mm.Status {
		case mandates.StatusRejected:
			return Reservation{Outcome: OutcomeMandateRejected, Intent: in, Mandate: &mm}, nil
		case mandates.StatusExpired:
			return Reservation{Outcome: OutcomeMandateExpired, Intent: in, Mandate: &mm}, nil
		}
		if in.State != intents.StateApprovalRequired || mm.ConsumedAt != nil || mm.Status == mandates.StatusSuperseded {
			return Reservation{}, fmt.Errorf("%w: intent %s is %s, mandate %s", ErrNotResumable, in.ID, in.State, mm.Status)
		}
		prev, m = &in, &mm
	}

	// Evaluate every acceptable requirement in the seller's order.
	var (
		pick  *candidate
		first *DeniedError
	)
	_, espan := telemetry.Start(ctx, "policy.evaluate", attribute.Int("spendgate.choices", len(r.Choices)),
		attribute.Int("spendgate.policy_version", active.Version))
	for _, c := range order(rules, r.Choices) {
		if c.IsBatch() {
			if d := batchAllowed(rules, c); d != nil {
				if first == nil {
					first = d
				}
				continue
			}
		}
		d := policy.Evaluate(rules, policy.Payment{
			URL:         r.URL,
			ResourceURL: resourceURL(r.Resource),
			Network:     c.Requirement.Network,
			Asset:       c.Token,
			PayTo:       c.PayTo,
			Amount:      c.Amount,
			Window:      c.Window,
		}, usage)
		if d.Outcome == policy.Deny {
			if first == nil {
				first = &DeniedError{Reason: d.Reason, Detail: d.Detail}
			}
			continue
		}
		cand := candidate{choice: c, decision: d, hash: mandates.Hash(terms(r, c, origin))}
		if m != nil && m.Status == mandates.StatusApproved && cand.hash == m.RequirementsHash {
			pick = &cand // the approved requirement is still offered
			break
		}
		if pick == nil {
			pick = &cand
		}
	}
	if pick == nil {
		espan.SetAttributes(attribute.String("spendgate.decision", "deny"))
		if first != nil {
			espan.SetAttributes(attribute.String("spendgate.reason", string(first.Reason)))
		}
		espan.End()
		return Reservation{}, first
	}
	espan.SetAttributes(attribute.String("spendgate.decision", string(pick.decision.Outcome)),
		attribute.String("spendgate.scheme", pick.choice.Requirement.Scheme))
	espan.End()

	res := Reservation{Choice: pick.choice, PolicyVersion: active.Version}
	if m != nil {
		switch {
		case m.Status == mandates.StatusApproved && pick.hash == m.RequirementsHash &&
			pick.choice.Amount.Cmp(m.MaxAmount) <= 0:
			// The human approved exactly these requirements: the threshold
			// no longer applies, every other rule passed above.
			if err := mandates.Consume(ctx, tx, m.ID, r.Now); err != nil {
				return Reservation{}, err
			}
			if err := intents.Transition(ctx, tx, prev.ID, intents.StateApprovalRequired, intents.StateAuthorized,
				intents.WithBudget(period, active.Version)); err != nil {
				return Reservation{}, err
			}
			in, err := intents.Get(ctx, tx, prev.ID)
			if err != nil {
				return Reservation{}, err
			}
			used, err := mandates.Get(ctx, tx, m.ID)
			if err != nil {
				return Reservation{}, err
			}
			res.Mandate = &used
			return authorize(ctx, tx, r, in, pick, res)
		case m.Status == mandates.StatusPending && pick.hash == m.RequirementsHash &&
			pick.decision.Outcome == policy.NeedsMandate:
			res.Outcome, res.Intent, res.Mandate = OutcomeApprovalRequired, *prev, m
			return res, nil
		}
		// The seller changed the requirements (or the policy no longer needs
		// a mandate): the old mandate cannot be used for this payment.
		reason := mandates.ReasonRequirementsChanged
		if pick.hash == m.RequirementsHash {
			reason = mandates.ReasonNoLongerRequired
		}
		if err := mandates.Supersede(ctx, tx, *m, reason); err != nil {
			return Reservation{}, err
		}
		res.Superseded = m
	}

	in, err := intents.Create(ctx, tx, intents.New{
		AgentID:       r.AgentID,
		ResourceURL:   r.URL.String(),
		Origin:        origin,
		Scheme:        pick.choice.Requirement.Scheme,
		Network:       pick.choice.Requirement.Network,
		Asset:         pick.choice.Token,
		PayTo:         pick.choice.PayTo,
		Amount:        pick.choice.Amount,
		PeriodStart:   &period,
		PolicyVersion: active.Version,
	})
	if err != nil {
		return Reservation{}, err
	}
	if pick.decision.Outcome == policy.NeedsMandate {
		if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateApprovalRequired); err != nil {
			return Reservation{}, err
		}
		in.State = intents.StateApprovalRequired
		ttl := r.MandateTTL
		if ttl <= 0 {
			ttl = mandates.DefaultTTL
		}
		md, err := mandates.Create(ctx, tx, mandates.New{
			AgentID:       r.AgentID,
			IntentID:      in.ID,
			Terms:         terms(r, pick.choice, origin),
			BodyPreview:   mandates.Preview(r.Body),
			PolicyVersion: active.Version,
			ExpiresAt:     r.Now.Add(ttl),
		})
		if err != nil {
			return Reservation{}, err
		}
		res.Outcome, res.Intent, res.Mandate = OutcomeApprovalRequired, in, &md
		return res, nil
	}
	if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
		return Reservation{}, err
	}
	in.State = intents.StateAuthorized
	return authorize(ctx, tx, r, in, pick, res)
}

// authorize places the hold, records the nonce and window and the accepted
// requirement for an intent already in authorized.
func authorize(ctx context.Context, tx pgx.Tx, r ReserveRequest, in intents.Intent, pick *candidate, res Reservation) (Reservation, error) {
	if pick.choice.IsBatch() {
		return authorizeBatch(ctx, tx, r, in, pick, res)
	}
	if _, err := ledger.Hold(ctx, tx, ledger.HoldRequest{
		IntentID: in.ID,
		AgentID:  r.AgentID,
		Wallet:   r.Wallet,
		Asset:    ledger.Asset{Network: in.Network, Token: in.Asset},
		Amount:   in.Amount,
	}); err != nil {
		if budgets.IsBackstop(err) {
			// The database refused the hold under the active policy: the
			// evaluation above missed something. Nothing is kept (the
			// caller rolls back), and the agent is denied, not paid.
			return Reservation{}, &DeniedError{Reason: policy.ReasonBackstop, Detail: err.Error()}
		}
		return Reservation{}, err
	}
	window := pick.decision.Window
	if window <= 0 {
		return Reservation{}, errors.New("payments: empty validity window")
	}
	nonce, err := intents.NewNonce()
	if err != nil {
		return Reservation{}, err
	}
	auth := intents.Authorization{
		IntentID:    in.ID,
		From:        r.Wallet,
		Nonce:       nonce,
		ValidAfter:  max(0, r.Now.Add(-ValidAfterSkew).Unix()),
		ValidBefore: r.Now.Add(window).Unix(),
	}
	if err := intents.RecordAuthorization(ctx, tx, auth); err != nil {
		return Reservation{}, err
	}
	if err := recordRequirement(ctx, tx, in.ID, pick.choice.Requirement, r.Resource, r.Extensions); err != nil {
		return Reservation{}, err
	}
	res.Outcome, res.Intent, res.Authorization = OutcomeAuthorized, in, auth
	return res, nil
}

func terms(r ReserveRequest, c requirements.Choice, origin string) mandates.Terms {
	return mandates.Terms{
		Scheme:      c.Requirement.Scheme,
		Network:     c.Requirement.Network,
		Asset:       c.Token,
		PayTo:       c.PayTo,
		Amount:      c.Amount,
		Origin:      origin,
		ResourceURL: r.URL.String(),
		Method:      r.Method,
		RequestHash: r.RequestHash,
	}
}

func resourceURL(r *types.ResourceInfo) string {
	if r == nil {
		return ""
	}
	return r.URL
}

func recordRequirement(ctx context.Context, tx pgx.Tx, intentID uuid.UUID,
	accepted types.PaymentRequirements, resource *types.ResourceInfo, extensions map[string]any,
) error {
	acc, err := json.Marshal(accepted)
	if err != nil {
		return fmt.Errorf("payments: encode accepted: %w", err)
	}
	var res, ext []byte
	if resource != nil {
		if res, err = json.Marshal(resource); err != nil {
			return fmt.Errorf("payments: encode resource: %w", err)
		}
	}
	if extensions != nil {
		if ext, err = json.Marshal(extensions); err != nil {
			return fmt.Errorf("payments: encode extensions: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO intent_requirements (intent_id, accepted, resource, extensions)
		VALUES ($1, $2, $3, $4)`, intentID, acc, res, ext); err != nil {
		return fmt.Errorf("payments: record requirement: %w", err)
	}
	return nil
}

// Accepted is the stored requirement of an intent.
type Accepted struct {
	Requirement types.PaymentRequirements
	Resource    *types.ResourceInfo
	Extensions  map[string]any
}

// LoadAccepted reads the requirement stored by Reserve.
func LoadAccepted(ctx context.Context, q store.DBTX, intentID uuid.UUID) (Accepted, error) {
	var acc, res, ext []byte
	err := q.QueryRow(ctx, `
		SELECT accepted, resource, extensions FROM intent_requirements WHERE intent_id = $1`,
		intentID).Scan(&acc, &res, &ext)
	if errors.Is(err, pgx.ErrNoRows) {
		return Accepted{}, intents.ErrNotFound
	}
	if err != nil {
		return Accepted{}, fmt.Errorf("payments: load requirement: %w", err)
	}
	var a Accepted
	if err := json.Unmarshal(acc, &a.Requirement); err != nil {
		return Accepted{}, fmt.Errorf("payments: decode accepted: %w", err)
	}
	if res != nil {
		a.Resource = new(types.ResourceInfo)
		if err := json.Unmarshal(res, a.Resource); err != nil {
			return Accepted{}, fmt.Errorf("payments: decode resource: %w", err)
		}
	}
	if ext != nil {
		if err := json.Unmarshal(ext, &a.Extensions); err != nil {
			return Accepted{}, fmt.Errorf("payments: decode extensions: %w", err)
		}
	}
	return a, nil
}

// SettlementRef is the ledger external_ref of a settled EIP-3009
// authorization: one (chain, payer, nonce) can be posted once (I5).
func SettlementRef(chainID *big.Int, from common.Address, nonce [32]byte) string {
	return fmt.Sprintf("eip3009:%s:%s:0x%x", chainID, strings.ToLower(from.Hex()), nonce)
}

// Origin is the counterparty of a resource URL: lower-case scheme://host[:port],
// with the scheme's default port dropped (policy.Origin).
func Origin(u *url.URL) string { return policy.Origin(u) }
