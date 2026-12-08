package intents

import (
	"slices"
	"testing"
)

// TestTransitionTable pins the state machine; changing it must be deliberate
// (and mirrored in the migration).
func TestTransitionTable(t *testing.T) {
	want := []Edge{
		{StateApprovalRequired, StateAuthorized},
		{StateApprovalRequired, StateExpired},
		{StateApprovalRequired, StateFailed},
		{StateAuthorized, StateCancelling},
		{StateAuthorized, StateSettled},
		{StateAuthorized, StateSubmitted},
		{StateAuthorized, StateVoided},
		{StateCancelling, StateSettled},
		{StateCancelling, StateVoided},
		{StateCreated, StateApprovalRequired},
		{StateCreated, StateAuthorized},
		{StateCreated, StateFailed},
		{StateSubmitted, StateCancelling},
		{StateSubmitted, StateSettled},
		{StateSubmitted, StateVoided},
	}
	if got := Edges(); !slices.Equal(got, want) {
		t.Fatalf("Edges() =\n%v\nwant\n%v", got, want)
	}
	for _, from := range States {
		for _, to := range States {
			if got, want := CanTransition(from, to), slices.Contains(want, Edge{from, to}); got != want {
				t.Errorf("CanTransition(%s, %s) = %v, want %v", from, to, got, want)
			}
		}
	}
}

func TestStateProperties(t *testing.T) {
	terminal := []State{StateSettled, StateVoided, StateFailed, StateExpired}
	for _, s := range States {
		if !s.Valid() {
			t.Errorf("%s not valid", s)
		}
		if got, want := s.Terminal(), slices.Contains(terminal, s); got != want {
			t.Errorf("%s.Terminal() = %v, want %v", s, got, want)
		}
		if CanTransition(s, s) {
			t.Errorf("self transition %s allowed", s)
		}
	}
	if State("bogus").Valid() || State("bogus").Terminal() {
		t.Error("unknown state reported valid or terminal")
	}

	for _, e := range Edges() {
		// Money safety: an open hold can only end in post (settled) or void
		// (voided), never in a state that has no ledger resolution.
		if e.From.HasOpenHold() && !e.To.HasOpenHold() && e.To != StateSettled && e.To != StateVoided {
			t.Errorf("%s -> %s drops an open hold", e.From, e.To)
		}
		// settled/voided resolve a hold, so they need one.
		if (e.To == StateSettled || e.To == StateVoided) && !e.From.HasOpenHold() {
			t.Errorf("%s -> %s resolves a hold that does not exist", e.From, e.To)
		}
		// No way back to the pre-hold states.
		if e.To == StateCreated || (e.To == StateApprovalRequired && e.From != StateCreated) {
			t.Errorf("%s -> %s goes backwards", e.From, e.To)
		}
	}

	// Every state is reachable from created and reaches a terminal state.
	reach := reachable(StateCreated)
	for _, s := range States {
		if !reach[s] {
			t.Errorf("%s unreachable from created", s)
		}
		if !slices.ContainsFunc(States, func(term State) bool { return term.Terminal() && reachable(s)[term] }) {
			t.Errorf("%s cannot reach a terminal state", s)
		}
	}
}

func reachable(from State) map[State]bool {
	seen := map[State]bool{from: true}
	queue := []State{from}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		for _, next := range transitions[s] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return seen
}
