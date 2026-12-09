package ledger_test

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"pgregory.net/rapid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

// TestLedgerProperties runs random sequences of fund/hold/post/void against a
// fresh asset and compares the ledger with a model after every step:
//
//   - the trial balance is zero (every transaction balanced, I1);
//   - available = funded - open holds - posted - never negative;
//   - held = sum of open holds; expense = sum of posted holds;
//   - a hold above the available balance is refused;
//   - a resolved hold can be neither posted nor voided again (I12);
//   - the balance projection equals the entries (CheckProjection).
func TestLedgerProperties(t *testing.T) {
	base := newFixture(t)
	rapid.Check(t, func(rt *rapid.T) {
		f := *base
		f.t = rt
		f.asset.Token = pgtest.RandomAddress()

		var (
			funded, posted int64
			open           = map[uuid.UUID]int64{}
			resolved       []uuid.UUID
		)
		available := func() int64 {
			var held int64
			for _, v := range open {
				held += v
			}
			return funded - held - posted
		}
		pickOpen := func(rt *rapid.T) (uuid.UUID, int64) {
			if len(open) == 0 {
				rt.Skip("no open hold")
			}
			ids := slices.SortedFunc(maps.Keys(open), func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
			id := rapid.SampledFrom(ids).Draw(rt, "hold")
			return id, open[id]
		}

		rt.Repeat(map[string]func(*rapid.T){
			"fund": func(rt *rapid.T) {
				amount := rapid.Int64Range(1, 1000).Draw(rt, "amount")
				f.fund(amount)
				funded += amount
			},
			"hold": func(rt *rapid.T) {
				amount := rapid.Int64Range(1, 600).Draw(rt, "amount")
				in := f.intent(amount)
				err := f.hold(in)
				switch {
				case amount > available():
					if !errors.Is(err, ledger.ErrInsufficientFunds) {
						rt.Fatalf("hold %d with %d available: %v", amount, available(), err)
					}
				case err != nil:
					rt.Fatalf("hold %d with %d available: %v", amount, available(), err)
				default:
					open[in.ID] = amount
				}
			},
			"post": func(rt *rapid.T) {
				id, amount := pickOpen(rt)
				if err := f.post(id); err != nil {
					rt.Fatal(err)
				}
				delete(open, id)
				posted += amount
				resolved = append(resolved, id)
			},
			"void": func(rt *rapid.T) {
				id, _ := pickOpen(rt)
				if err := f.void(id); err != nil {
					rt.Fatal(err)
				}
				delete(open, id)
				resolved = append(resolved, id)
			},
			"resolve again": func(rt *rapid.T) {
				if len(resolved) == 0 {
					rt.Skip("nothing resolved")
				}
				id := rapid.SampledFrom(resolved).Draw(rt, "resolved")
				post := rapid.Bool().Draw(rt, "post")
				var err error
				if post {
					err = f.post(id)
				} else {
					err = f.void(id)
				}
				if !errors.Is(err, ledger.ErrAlreadyResolved) {
					rt.Fatalf("re-resolve (post=%v): %v, want ErrAlreadyResolved", post, err)
				}
			},
			"": func(rt *rapid.T) {
				var held int64
				for _, v := range open {
					held += v
				}
				f.expect(available(), held, posted)
				f.expectProjection()
			},
		})
	})
}
