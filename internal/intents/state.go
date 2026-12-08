package intents

import (
	"cmp"
	"slices"
)

// State is the lifecycle state of a payment intent.
//
// Ledger correspondence: authorized, submitted and cancelling carry an open
// hold; settled means the hold was posted; voided means it was voided. created,
// approval_required, failed and expired never had a hold.
type State string

// Intent states.
const (
	// StateCreated: the row exists; the policy decision is made in the same
	// database transaction, so this state is not normally visible to others.
	StateCreated State = "created"
	// StateApprovalRequired: the amount is above the mandate threshold and a
	// human must approve it through the admin API.
	StateApprovalRequired State = "approval_required"
	// StateAuthorized: hold placed and nonce/window recorded; the signature
	// may or may not exist yet.
	StateAuthorized State = "authorized"
	// StateSubmitted: the signed payment was sent to the seller.
	StateSubmitted State = "submitted"
	// StateSettled: authorizationState(from, nonce) is true at a finalized
	// block; the hold was posted.
	StateSettled State = "settled"
	// StateCancelling: cancelAuthorization was sent; waiting for it (or the
	// transfer that raced it) to finalize.
	StateCancelling State = "cancelling"
	// StateVoided: the transfer can no longer execute (finalized timestamp >=
	// validBefore, or a finalized cancel); the hold was voided.
	StateVoided State = "voided"
	// StateFailed: rejected before any hold (policy denial, mandate rejected,
	// seller requirements refused).
	StateFailed State = "failed"
	// StateExpired: the approval window passed before a human decided.
	StateExpired State = "expired"
)

// States lists every state, in lifecycle order.
var States = []State{
	StateCreated, StateApprovalRequired, StateAuthorized, StateSubmitted,
	StateSettled, StateCancelling, StateVoided, StateFailed, StateExpired,
}

// transitions is the state machine (I7). The migration
// 00001_agents_intents.sql loads the same pairs into
// payment_intent_transitions; TestTransitionTableMatchesDatabase keeps the two
// in sync.
var transitions = map[State][]State{
	StateCreated:          {StateApprovalRequired, StateAuthorized, StateFailed},
	StateApprovalRequired: {StateAuthorized, StateFailed, StateExpired},
	// authorized -> settled: the gateway may crash after sending the payment
	// but before recording submitted; the finality poller still sees the
	// transfer onchain and must be able to post it.
	StateAuthorized: {StateSubmitted, StateSettled, StateCancelling, StateVoided},
	StateSubmitted:  {StateSettled, StateCancelling, StateVoided},
	// cancelling -> settled: the transfer can win the race against
	// cancelAuthorization.
	StateCancelling: {StateSettled, StateVoided},
}

// Valid reports whether s is a known state.
func (s State) Valid() bool { return slices.Contains(States, s) }

// Terminal reports whether no transition leaves s.
func (s State) Terminal() bool { return s.Valid() && len(transitions[s]) == 0 }

// HasOpenHold reports whether an intent in state s has an unresolved ledger hold.
func (s State) HasOpenHold() bool {
	return s == StateAuthorized || s == StateSubmitted || s == StateCancelling
}

// CanTransition reports whether from -> to is allowed.
func CanTransition(from, to State) bool { return slices.Contains(transitions[from], to) }

// Edge is an allowed (from, to) transition.
type Edge struct{ From, To State }

// Edges returns every allowed transition, sorted.
func Edges() []Edge {
	var out []Edge
	for from, tos := range transitions {
		for _, to := range tos {
			out = append(out, Edge{from, to})
		}
	}
	slices.SortFunc(out, func(a, b Edge) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To))
	})
	return out
}
