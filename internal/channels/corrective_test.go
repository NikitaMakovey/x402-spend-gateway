package channels_test

import (
	"errors"
	"math/big"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// A seller answers the voucher of attempt 1 with a corrective 402 that
// reports that same voucher as already charged. The SDK would sign
// ceiling + amount again: two increments for one request. The attempts of
// one intent raise the ceiling by at most its amount (review R2, money #1).
func TestCorrectiveAttemptCannotPayTwice(t *testing.T) {
	ctx := t.Context()
	f := newFx(t, 1_000_000, 1_000_000, 1_000_000)
	res, err := f.intent(ctx, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	ch := *res.Channel
	if _, _, err := f.deposit(ctx, ch, res.Intent.ID, 100_000); err != nil {
		t.Fatal(err)
	}
	if _, err := f.voucher(ctx, ch, res.Intent.ID, big.NewInt(10_000)); err != nil {
		t.Fatal(err)
	}
	_, err = channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: res.Intent.ID, Attempt: 2, Ceiling: big.NewInt(20_000),
	})
	if !errors.Is(err, channels.ErrOvercharge) {
		t.Fatalf("attempt 2 raising the ceiling by the amount again: %v, want ErrOvercharge", err)
	}
	got := f.channel(t, ch.ID)
	if got.SignedCeiling.Int64() != 10_000 || f.balance(t, ledger.EscrowHeldAccount(ch.ID)) != 10_000 {
		t.Fatalf("signed_ceiling %s, escrow_held %d; want 10000 each", got.SignedCeiling, f.balance(t, ledger.EscrowHeldAccount(ch.ID)))
	}
	// A corrective attempt below the ceiling (the seller lost a voucher)
	// raises nothing and is allowed.
	v2, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: res.Intent.ID, Attempt: 2, Ceiling: big.NewInt(10_000),
	})
	if err != nil || v2.Increment.Sign() != 0 {
		t.Fatalf("attempt 2 at the ceiling: %v, increment %v", err, v2.Increment)
	}

	// The legitimate corrective case: attempt 1 signed a stale ceiling
	// (increment 0), attempt 2 pays the amount once.
	next, err := f.intent(ctx, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	v1, err := f.voucher(ctx, ch, next.Intent.ID, big.NewInt(5_000))
	if err != nil || v1.Increment.Sign() != 0 {
		t.Fatalf("stale attempt 1: %v, increment %v", err, v1.Increment)
	}
	v2, err = channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: next.Intent.ID, Attempt: 2, Ceiling: big.NewInt(20_000),
	})
	if err != nil || v2.Increment.Int64() != 10_000 {
		t.Fatalf("corrective attempt 2: %v, increment %v", err, v2.Increment)
	}
}

// The database backstop: a second channel_hold for the same intent beyond
// its amount is refused even when written past ReserveVoucher.
func TestChannelHoldsPerIntentBackstop(t *testing.T) {
	ctx := t.Context()
	f := newFx(t, 1_000_000, 1_000_000, 1_000_000)
	res, err := f.intent(ctx, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	ch := *res.Channel
	if _, _, err := f.deposit(ctx, ch, res.Intent.ID, 100_000); err != nil {
		t.Fatal(err)
	}
	if _, err := f.voucher(ctx, ch, res.Intent.ID, big.NewInt(4_000)); err != nil {
		t.Fatal(err)
	}
	in, err := intents.Get(ctx, f.pool, res.Intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	hold := func(amount int64) error {
		return store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
			_, err := ledger.RecordChannel(ctx, tx, ledger.ChannelEntry{
				Kind: ledger.KindChannelHold, ChannelID: ch.ID, IntentID: in.ID, Period: in.PeriodStart, Asset: f.asset(),
				Amount: big.NewInt(amount), ExternalRef: "test:hold:" + in.ID.String(),
				Debit: ledger.EscrowHeldAccount(ch.ID), Credit: ledger.EscrowAccount(ch.ID),
			})
			return err
		})
	}
	if err := hold(6_001); !store.IsConstraint(err, store.CodeCheckViolation, "budgets_policy") {
		t.Fatalf("holds of 4000 + 6001 for a 10000 intent: %v, want budgets_policy", err)
	}
}

// VoidIntent never voids an intent whose payload was stored (it may have
// reached the seller, which can claim it): the intent is submitted and the
// claims settle it (review R2, money #4).
func TestVoidIntentKeepsSentPayment(t *testing.T) {
	ctx := t.Context()
	f := newFx(t, 1_000_000, 1_000_000, 1_000_000)
	res, err := f.intent(ctx, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	ch := *res.Channel
	if _, _, err := f.deposit(ctx, ch, res.Intent.ID, 50_000); err != nil {
		t.Fatal(err)
	}
	if _, err := f.voucher(ctx, ch, res.Intent.ID, big.NewInt(10_000)); err != nil {
		t.Fatal(err)
	}
	if err := channels.StorePayload(ctx, f.pool, res.Intent.ID, 1, types.PaymentPayload{X402Version: 2}); err != nil {
		t.Fatal(err)
	}
	var voided bool
	if err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
		var err error
		voided, err = channels.VoidIntent(ctx, tx, res.Intent.ID, "corrective payment failed")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	in, err := intents.Get(ctx, f.pool, res.Intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if voided || in.State != intents.StateSubmitted {
		t.Fatalf("voided %v, state %s; want false, submitted", voided, in.State)
	}
	// The voucher's exposure stays held until a claim or a refund.
	if held := f.balance(t, ledger.EscrowHeldAccount(ch.ID)); held != 10_000 {
		t.Fatalf("escrow_held %d, want 10000", held)
	}
}
