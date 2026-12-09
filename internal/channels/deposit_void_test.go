package channels_test

import (
	"context"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recovery"
)

type fixedHead struct{ h *types.Header }

func (f fixedHead) Finalized(context.Context) (*types.Header, error) { return f.h, nil }

// authState answers authorizationState(from, nonce) with used for every
// authorization, and counts the calls.
type authState struct {
	used  atomic.Bool
	calls atomic.Int64
}

func (a *authState) CallContractAtHash(context.Context, ethereum.CallMsg, common.Hash) ([]byte, error) {
	a.calls.Add(1)
	out := make([]byte, 32)
	if a.used.Load() {
		out[31] = 1
	}
	return out, nil
}

// The finality poller voids a signed deposit whose authorization is unused
// at a finalized block past validBefore: the wallet gets the escrow back
// and the payment that only deposited is voided. A used or unexpired one
// is left alone (the indexer books a used one from Deposited).
func TestPollerVoidsExpiredUnusedDeposits(t *testing.T) {
	ctx := t.Context()
	f := newFx(t, 1_000_000, 1_000_000, 1_000_000)
	res, err := f.intent(ctx, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	ch := *res.Channel
	depID, _, err := f.deposit(ctx, ch, res.Intent.ID, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	// An unsigned reservation is the recovery job's, never the poller's.
	unsigned, err := f.intent(ctx, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	unsignedID, err := reserveUnsignedDeposit(ctx, f, ch, unsigned.Intent.ID, 50_000)
	if err != nil {
		t.Fatal(err)
	}
	state := func(id uuid.UUID) string {
		var s string
		if err := f.pool.QueryRow(ctx, `SELECT state FROM channel_deposits WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	tick := func(at time.Time, chain *authState, deposits bool) finality.Stats {
		t.Helper()
		head := &types.Header{Number: big.NewInt(f.blockNum + 100), Time: uint64(at.Unix())} // #nosec G115 -- test time
		p := &finality.Poller{DB: f.pool, Head: fixedHead{head}, Chain: chain, Network: network, Deposits: deposits}
		st, err := p.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	// Not expired yet (validBefore is now + 1h).
	chain := &authState{}
	if st := tick(time.Now(), chain, true); st.Voided != 0 || state(depID) != "reserved" {
		t.Fatalf("unexpired deposit: %+v, state %s", st, state(depID))
	}
	// Expired, but the authorization was used: the indexer books it.
	chain.used.Store(true)
	if st := tick(time.Now().Add(2*time.Hour), chain, true); st.Voided != 0 || state(depID) != "reserved" {
		t.Fatalf("used deposit: %+v, state %s", st, state(depID))
	}
	if chain.calls.Load() == 0 {
		t.Fatal("authorizationState was not read")
	}
	// Deposits off: nothing is looked at.
	chain.used.Store(false)
	calls := chain.calls.Load()
	if st := tick(time.Now().Add(2*time.Hour), chain, false); st.Voided != 0 || chain.calls.Load() != calls {
		t.Fatalf("Deposits=false: %+v, %d calls", st, chain.calls.Load()-calls)
	}
	// Expired and unused: voided back to the wallet. Other tests of the package
	// share the database and leave expired deposits too; a tick voids a bounded
	// batch, so tick until nothing is left.
	drain := func(at time.Time) int {
		t.Helper()
		total := 0
		for range 1_000 {
			st := tick(at, chain, true)
			total += st.Voided
			if st.Voided == 0 {
				return total
			}
		}
		t.Fatal("the poller keeps voiding")
		return total
	}
	before := f.balance(t, ledger.WalletAccount(f.wallet))
	if n := drain(time.Now().Add(2 * time.Hour)); n < 1 || state(depID) != "voided" {
		t.Fatalf("expired unused deposit: %d voided, state %s", n, state(depID))
	}
	if got := f.balance(t, ledger.WalletAccount(f.wallet)); got != before+100_000 {
		t.Fatalf("wallet %d, want %d", got, before+100_000)
	}
	in, err := intents.Get(ctx, f.pool, res.Intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if in.State != intents.StateVoided {
		t.Fatalf("the deposit's payment is %s, want voided", in.State)
	}
	got := f.channel(t, ch.ID)
	if got.DepositVoided.Int64() != 100_000 {
		t.Fatalf("deposit_voided %s", got.DepositVoided)
	}
	if state(unsignedID) != "reserved" {
		t.Fatalf("the unsigned reservation was touched: %s", state(unsignedID))
	}
	// Idempotent: voided once, the wallet is refunded once.
	if st := tick(time.Now().Add(2*time.Hour), chain, true); st.Voided != 0 {
		t.Fatalf("second tick voided %d", st.Voided)
	}
	if got := f.balance(t, ledger.WalletAccount(f.wallet)); got != before+100_000 || state(depID) != "voided" {
		t.Fatalf("after a second tick: wallet %d, state %s", got, state(depID))
	}
}

// reserveUnsignedDeposit reserves a deposit and does not sign it.
func reserveUnsignedDeposit(ctx context.Context, f *fx, ch channels.Channel, intentID uuid.UUID, amount int64) (uuid.UUID, error) {
	return channels.ReserveDeposit(ctx, f.pool, channels.DepositRequest{
		ChannelID: ch.ID, IntentID: intentID, From: f.wallet, Amount: big.NewInt(amount), Nonce: nonce(),
		ValidAfter: 0, ValidBefore: time.Now().Add(time.Hour).Unix(), Now: time.Now(),
	})
}

// The recovery job voids a batch payment that stopped before its voucher
// was signed (with its unsigned deposit reservation), and never one with
// a signed voucher.
func TestRecoveryVoidsUnsignedBatchPayments(t *testing.T) {
	ctx := t.Context()
	f := newFx(t, 1_000_000, 1_000_000, 1_000_000)
	stale, err := f.intent(ctx, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	ch := *stale.Channel
	depID, err := reserveUnsignedDeposit(ctx, f, ch, stale.Intent.ID, 40_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: stale.Intent.ID, Attempt: 1, Ceiling: big.NewInt(1_000),
	}); err != nil {
		t.Fatal(err)
	}
	signed, err := f.intent(ctx, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.deposit(ctx, ch, signed.Intent.ID, 10_000); err != nil {
		t.Fatal(err)
	}
	if _, err := f.voucher(ctx, ch, signed.Intent.ID, big.NewInt(2_000)); err != nil {
		t.Fatal(err)
	}
	walletBefore := f.balance(t, ledger.WalletAccount(f.wallet))

	time.Sleep(20 * time.Millisecond)
	job := &recovery.Job{DB: f.pool, After: 10 * time.Millisecond}
	if _, err := job.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	get := func(id uuid.UUID) intents.Intent {
		in, err := intents.Get(ctx, f.pool, id)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	if in := get(stale.Intent.ID); in.State != intents.StateVoided || in.FailureReason != recovery.BatchVoidReason {
		t.Fatalf("unsigned payment: %s %v, want voided (%s)", in.State, in.FailureReason, recovery.BatchVoidReason)
	}
	var depState string
	if err := f.pool.QueryRow(ctx, `SELECT state FROM channel_deposits WHERE id = $1`, depID).Scan(&depState); err != nil {
		t.Fatal(err)
	}
	if depState != "voided" {
		t.Fatalf("unsigned deposit reservation: %s, want voided", depState)
	}
	if got := f.balance(t, ledger.WalletAccount(f.wallet)); got != walletBefore+40_000 {
		t.Fatalf("wallet %d, want %d (the unsigned deposit back)", got, walletBefore+40_000)
	}
	if in := get(signed.Intent.ID); in.State != intents.StateAuthorized {
		t.Fatalf("payment with a signed voucher: %s, want authorized (the finality and claims decide)", in.State)
	}
}
