package channels_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/x402-foundation/x402/go/v2/types"
	"pgregory.net/rapid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

const network = "eip155:1337"

var chainIDs atomic.Int64

func init() { chainIDs.Store(70_000) }

func TestExposure(t *testing.T) {
	for _, c := range []struct{ sc, committed, claimed, want int64 }{
		{0, 0, 0, 0},
		{30, 50, 0, 30},  // all signed is covered
		{80, 50, 0, 50},  // only what is committed can be claimed
		{30, 50, 30, 0},  // all claimed
		{30, 50, 10, 20}, //
		{30, 20, 25, 0},  // refunded below claimed: never negative
	} {
		got := channels.Exposure(big.NewInt(c.sc), big.NewInt(c.committed), big.NewInt(c.claimed))
		if got.Int64() != c.want {
			t.Errorf("Exposure(%d, %d, %d) = %s, want %d", c.sc, c.committed, c.claimed, got, c.want)
		}
	}
}

// fx is an agent with its own wallet, token and chain id, funded in the
// ledger, with a batch_settlement policy.
type fx struct {
	pool     *pgxpool.Pool
	agent    agents.Agent
	wallet   common.Address
	token    common.Address
	payTo    common.Address
	ra       common.Address
	allow    config.Allowlist
	origin   string
	chainID  int64
	funds    int64
	blockNum int64
}

func newFx(t testing.TB, funds int64, daily int64, escrowMax int64) *fx {
	t.Helper()
	f := &fx{
		pool: pgtest.Pool(t), wallet: pgtest.RandomAddress(), token: pgtest.RandomAddress(), payTo: pgtest.RandomAddress(),
		ra: pgtest.RandomAddress(), origin: "https://seller.example", chainID: chainIDs.Add(1), funds: funds,
	}
	_, hash, _ := agents.NewAPIKey()
	var err error
	if f.agent, err = agents.Create(context.Background(), f.pool, "ch-"+uuid.NewString(), hash, f.wallet); err != nil {
		t.Fatal(err)
	}
	f.allow = config.Allowlist{{Network: network, Address: strings.ToLower(f.token.Hex()), Decimals: 6,
		Domain: config.EIP712Domain{Name: "USDC", Version: "2"}}}
	if err := store.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		_, err := ledger.Fund(context.Background(), tx, ledger.FundRequest{
			Wallet: f.wallet, Asset: f.asset(), Amount: big.NewInt(funds), ExternalRef: "fund:" + uuid.NewString(),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"per_payment_max":"1000000000","daily_max":"%d","origins":[{"origin":%q,"pay_to":[%q]}],
		"batch_settlement":{"enabled":true,"escrow_max":"%d"}}`, daily, f.origin, f.payTo.Hex(), escrowMax)
	r, err := policy.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	pgtest.PutPolicy(t, f.pool, f.agent.ID, r)
	return f
}

func (f *fx) asset() ledger.Asset { return ledger.Asset{Network: network, Token: f.token} }

// intent reserves an authorized batch-settlement intent of amount.
func (f *fx) intent(ctx context.Context, amount int64) (payments.Reservation, error) {
	res, err := f.intentAt(ctx, amount, uuid.NewString())
	if err == nil && res.Channel == nil {
		err = fmt.Errorf("reservation %v has no channel", res.Outcome)
	}
	return res, err
}

func sig() []byte {
	b := make([]byte, 65)
	_, _ = rand.Read(b)
	return b
}

func nonce() [32]byte {
	var n [32]byte
	_, _ = rand.Read(n[:])
	return n
}

// deposit reserves (and signs) a deposit of amount for the intent.
func (f *fx) deposit(ctx context.Context, ch channels.Channel, intentID uuid.UUID, amount int64) (uuid.UUID, [32]byte, error) {
	n := nonce()
	id, err := channels.ReserveDeposit(ctx, f.pool, channels.DepositRequest{
		ChannelID: ch.ID, IntentID: intentID, From: f.wallet, Amount: big.NewInt(amount), Nonce: n,
		ValidAfter: 0, ValidBefore: time.Now().Add(time.Hour).Unix(), Now: time.Now(),
	})
	if err != nil {
		return uuid.Nil, n, err
	}
	return id, n, channels.AttachDepositSignature(ctx, f.pool, id, sig())
}

// voucher reserves and signs ceiling for the intent.
func (f *fx) voucher(ctx context.Context, ch channels.Channel, intentID uuid.UUID, ceiling *big.Int) (channels.Voucher, error) {
	v, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: intentID, Attempt: 1, Ceiling: ceiling,
	})
	if err != nil {
		return v, err
	}
	return v, channels.AttachVoucherSignature(ctx, f.pool, v.ID, sig())
}

// event applies a finalized contract event in its own finalized block. A
// deposit event also stores the AuthorizationUsed of its nonce.
func (f *fx) event(ctx context.Context, e channels.Event, usedNonce *[32]byte) (channels.Applied, error) {
	f.blockNum++
	var hash, txh [32]byte
	_, _ = rand.Read(hash[:])
	_, _ = rand.Read(txh[:])
	e.ChainID, e.TxHash, e.LogIndex = big.NewInt(f.chainID), txh, 1
	var a channels.Applied
	err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized)
			VALUES ($1, $2, $3, $4, $5, true)`, f.chainID, f.blockNum, hash[:], make([]byte, 32), time.Now().Unix()); err != nil {
			return err
		}
		if usedNonce != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO chain_events (chain_id, tx_hash, log_index, block_number, block_hash, token,
				kind, authorizer, nonce) VALUES ($1, $2, 0, $3, $4, $5, 'authorization_used', $6, $7)`,
				f.chainID, txh[:], f.blockNum, hash[:], f.token.Bytes(), f.wallet.Bytes(), usedNonce[:]); err != nil {
				return err
			}
		}
		var err error
		a, err = channels.ApplyFinalized(ctx, tx, e)
		return err
	})
	return a, err
}

// tb is the part of testing.TB that *rapid.T has.
type tb interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func (f *fx) channel(t tb, id [32]byte) channels.Channel {
	t.Helper()
	ch, err := channels.Get(context.Background(), f.pool, id)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func (f *fx) balance(t tb, code string) int64 {
	t.Helper()
	v, err := ledger.Balance(context.Background(), f.pool, code, f.asset())
	if err != nil {
		t.Fatal(err)
	}
	return v.Int64()
}

// model is the channel accounting of ADR-0007, independent of the code.
type model struct {
	reserved, voided, final, refunded, sc, claimed int64
	onchainBal, onchainClaimed                     int64
	deposits                                       map[uuid.UUID]depositModel
}

type depositModel struct {
	amount int64
	nonce  [32]byte
	state  string
}

func (m *model) committed() int64 { return m.reserved - m.voided - m.refunded }
func (m *model) held() int64      { return max(0, min(m.sc, m.committed())-m.claimed) }

// requireInvariants compares the database with the models and checks the
// money invariants per channel and for the agent.
func (f *fx) requireInvariants(t tb, models map[[32]byte]*model) {
	t.Helper()
	var committed, claimed, held int64
	for id, m := range models {
		ch := f.channel(t, id)
		got := []int64{ch.DepositReserved.Int64(), ch.DepositVoided.Int64(), ch.DepositFinal.Int64(), ch.Refunded.Int64(),
			ch.SignedCeiling.Int64(), ch.Claimed.Int64()}
		want := []int64{m.reserved, m.voided, m.final, m.refunded, m.sc, m.claimed}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("channel (reserved, voided, final, refunded, ceiling, claimed) = %v, model %v", got, want)
			}
		}
		h := f.balance(t, ledger.EscrowHeldAccount(id))
		escrow := f.balance(t, ledger.EscrowAccount(id))
		if h != m.held() || h != ch.Exposure().Int64() {
			t.Fatalf("escrow_held = %d, model %d, exposure %s", h, m.held(), ch.Exposure())
		}
		if escrow != m.committed()-m.claimed-m.held() || escrow < 0 {
			t.Fatalf("escrow = %d, want committed %d - claimed %d - held %d", escrow, m.committed(), m.claimed, m.held())
		}
		if m.claimed > m.sc || m.claimed > m.final {
			t.Fatalf("claimed %d above ceiling %d or executed deposits %d", m.claimed, m.sc, m.final)
		}
		committed += m.committed()
		claimed += m.claimed
		held += m.held()
	}
	if avail, _ := ledger.Available(context.Background(), f.pool, f.wallet, f.asset()); avail.Int64() != f.funds-committed {
		t.Fatalf("available = %s, want funds - committed = %d", avail, f.funds-committed)
	}
	if tb, err := ledger.TrialBalance(context.Background(), f.pool, f.asset()); err != nil || tb.Sign() != 0 {
		t.Fatalf("trial balance %s, %v", tb, err)
	}
	if d, err := budgets.Reconcile(context.Background(), f.pool, f.agent.ID); err != nil || len(d) != 0 {
		t.Fatalf("budget drift %+v, %v", d, err)
	}
	b, err := budgets.Get(context.Background(), f.pool, f.agent.ID, budgets.Period(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if b.Spent.Int64() != claimed || b.Held.Int64() != held {
		t.Fatalf("budget spent %s held %s, models claimed %d held %d", b.Spent, b.Held, claimed, held)
	}
}

// TestChannelAccountingModel drives an agent's channels through random
// payments, deposits, deposit voids and executions, claims (also above
// anything signed) and refunds (also of more than is there), and checks
// after every step that each channel, the ledger and the budget follow
// ADR-0007: held = max(0, min(ceiling, committed) - claimed), escrow =
// committed - claimed - held >= 0, the wallet lost exactly what is
// committed, every transaction balances and the budget projection equals
// the ledger (spent = claimed). A channel the chain closes is replaced by a
// new one on the next payment.
func TestChannelAccountingModel(t *testing.T) {
	const funds = 1_000_000_000
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		f := newFx(t, funds, 1_000_000_000, 1_000_000_000_000)
		models := map[[32]byte]*model{}
		var (
			id  [32]byte
			cur *model
		)
		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for i := range steps {
			op := rapid.SampledFrom([]string{"pay", "pay", "pay", "execute", "void", "claim", "refund"}).Draw(rt, fmt.Sprintf("op%d", i))
			if cur == nil && op != "pay" {
				continue
			}
			switch op {
			case "pay":
				inc := rapid.Int64Range(1, 20_000).Draw(rt, "inc")
				res, err := f.intent(ctx, inc)
				if err != nil {
					rt.Fatalf("intent: %v", err)
				}
				id = res.Channel.ID
				if models[id] == nil {
					models[id] = &model{deposits: map[uuid.UUID]depositModel{}}
				}
				cur = models[id]
				ch := *res.Channel
				if cur.sc+inc > cur.committed() {
					// After refunds the shortfall alone can exceed 60 000.
					need := cur.sc + inc - cur.committed()
					amount := rapid.Int64Range(need, max(need, 60_000)).Draw(rt, "deposit")
					dep, n, err := f.deposit(ctx, ch, res.Intent.ID, amount)
					if err != nil {
						rt.Fatalf("deposit: %v", err)
					}
					cur.reserved += amount
					cur.deposits[dep] = depositModel{amount: amount, nonce: n, state: "reserved"}
				}
				v, err := f.voucher(ctx, ch, res.Intent.ID, big.NewInt(cur.sc+inc))
				if err != nil {
					rt.Fatalf("voucher: %v", err)
				}
				if v.Increment.Int64() != inc {
					rt.Fatalf("increment %s, want %d", v.Increment, inc)
				}
				cur.sc += inc
			case "execute", "void":
				var dep uuid.UUID
				for k, d := range cur.deposits {
					if d.state == "reserved" && (dep == uuid.Nil || k.String() < dep.String()) {
						dep = k
					}
				}
				if dep == uuid.Nil {
					continue
				}
				d := cur.deposits[dep]
				if op == "execute" {
					cur.onchainBal += d.amount
					a, err := f.event(ctx, channels.Event{Kind: channels.EventDeposited, ChannelID: id,
						Amount: big.NewInt(d.amount), NewTotal: big.NewInt(cur.onchainBal)}, &d.nonce)
					if err != nil || !a.DepositMatched {
						rt.Fatalf("execute deposit: %+v, %v", a, err)
					}
					cur.final += d.amount
					d.state = "deposited"
				} else {
					err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
						_, err := channels.VoidDeposit(ctx, tx, dep, "test")
						return err
					})
					if err != nil {
						rt.Fatalf("void deposit: %v", err)
					}
					cur.voided += d.amount
					d.state = "voided"
				}
				cur.deposits[dep] = d
			case "claim":
				// The chain may report anything at or above what it had;
				// the ledger books at most what the agent signed and funded.
				cur.onchainClaimed += rapid.Int64Range(0, 30_000).Draw(rt, "claim")
				if _, err := f.event(ctx, channels.Event{Kind: channels.EventClaimed, ChannelID: id,
					Amount: big.NewInt(1), NewTotal: big.NewInt(cur.onchainClaimed)}, nil); err != nil {
					rt.Fatalf("claim: %v", err)
				}
				cur.claimed = max(cur.claimed, min(cur.onchainClaimed, cur.sc, cur.final-cur.refunded))
			case "refund":
				amount := rapid.Int64Range(1, 60_000).Draw(rt, "refund")
				cur.onchainBal = max(0, cur.onchainBal-amount)
				if _, err := f.event(ctx, channels.Event{Kind: channels.EventRefunded, ChannelID: id,
					Amount: big.NewInt(amount)}, nil); err != nil {
					rt.Fatalf("refund: %v", err)
				}
				cur.refunded += max(0, min(amount, cur.final-cur.refunded-cur.claimed))
			}
			f.requireInvariants(rt, models)
		}
	})
}

// TestConcurrentPaymentsRespectDailyLimit: channel payments (serialized on
// their channel by the lease, as the gateway does) racing `exact` holds for
// the same daily budget never take spent + held above daily_max, and the
// projection equals the ledger afterwards.
func TestConcurrentPaymentsRespectDailyLimit(t *testing.T) {
	const daily, price, n = 50_000, 1_000, 100
	ctx := t.Context()
	f := newFx(t, 10_000_000, daily, 10_000_000)
	first, err := f.intent(ctx, price)
	if err != nil {
		t.Fatal(err)
	}
	ch := *first.Channel
	if _, _, err := f.deposit(ctx, ch, first.Intent.ID, 200_000); err != nil {
		t.Fatal(err)
	}
	exact, err := requirements.Policy{Allowlist: f.allow}.Check(types.PaymentRequirements{
		Scheme: "exact", Network: network, Asset: f.token.Hex(), Amount: big.NewInt(price).String(),
		PayTo: f.payTo.Hex(), MaxTimeoutSeconds: 60, Extra: map[string]any{"name": "USDC", "version": "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var (
		wg                      sync.WaitGroup
		mu                      sync.Mutex
		vouchers, holds, denied int
		failures                []error
	)
	fail := func(err error) {
		mu.Lock()
		failures = append(failures, err)
		mu.Unlock()
	}
	count := func(c *int) {
		mu.Lock()
		*c++
		mu.Unlock()
	}
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%5 == 0 { // 20 exact payments: the channel must fill the rest
				_, err := f.reserveExact(ctx, exact)
				var d *payments.DeniedError
				switch {
				case errors.As(err, &d):
					count(&denied)
				case err != nil:
					fail(err)
				default:
					count(&holds)
				}
				return
			}
			res, err := f.intent(ctx, price)
			var d *payments.DeniedError
			if errors.As(err, &d) {
				count(&denied)
				return
			}
			if err != nil {
				fail(err)
				return
			}
			lease, err := channels.AcquireLease(ctx, f.pool, ch.ID, time.Minute, time.Minute)
			if err != nil {
				fail(err)
				return
			}
			defer func() { _ = channels.ReleaseLease(context.WithoutCancel(ctx), f.pool, ch.ID, lease) }()
			cur, err := channels.Get(ctx, f.pool, ch.ID)
			if err != nil {
				fail(err)
				return
			}
			_, err = f.voucher(ctx, ch, res.Intent.ID, new(big.Int).Add(cur.SignedCeiling, big.NewInt(price)))
			var cd *channels.DeniedError
			switch {
			case errors.As(err, &cd):
				count(&denied)
			case err != nil:
				fail(err)
			default:
				count(&vouchers)
			}
		}()
	}
	wg.Wait()
	for _, err := range failures {
		t.Error(err)
	}
	b, err := budgets.Get(ctx, f.pool, f.agent.ID, budgets.Period(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	used := new(big.Int).Add(b.Spent, b.Held)
	if used.Cmp(big.NewInt(daily)) > 0 {
		t.Fatalf("spent + held = %s above daily_max %d", used, daily)
	}
	if int64(vouchers+holds)*price != b.Held.Int64() || vouchers+holds != daily/price || vouchers == 0 || holds == 0 ||
		denied != n-daily/price {
		t.Fatalf("vouchers %d, holds %d (held %s), denied %d", vouchers, holds, b.Held, denied)
	}
	if d, err := budgets.Reconcile(ctx, f.pool, f.agent.ID); err != nil || len(d) != 0 {
		t.Fatalf("budget drift %+v, %v", d, err)
	}
}

func (f *fx) reserveExact(ctx context.Context, c requirements.Choice) (payments.Reservation, error) {
	path := "/e/" + uuid.NewString()
	u, _ := url.Parse(f.origin + path)
	var res payments.Reservation
	err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
		var err error
		res, err = payments.Reserve(ctx, tx, payments.ReserveRequest{
			AgentID: f.agent.ID, Wallet: f.wallet, URL: u, Choices: []requirements.Choice{c},
			Resource: &types.ResourceInfo{URL: f.origin + path}, Now: time.Now(),
			Method: "GET", RequestHash: sha256.Sum256([]byte("GET " + f.origin + path)),
		})
		return err
	})
	return res, err
}

func (f *fx) intentAt(ctx context.Context, amount int64, suffix string) (payments.Reservation, error) {
	c, err := requirements.Policy{Allowlist: f.allow, BatchSettlement: true}.Check(types.PaymentRequirements{
		Scheme: channels.SchemeBatch, Network: network, Asset: f.token.Hex(), Amount: big.NewInt(amount).String(),
		PayTo: f.payTo.Hex(), MaxTimeoutSeconds: 60,
		Extra: map[string]any{"name": "USDC", "version": "2", "receiverAuthorizer": f.ra.Hex(), "withdrawDelay": 900},
	})
	if err != nil {
		return payments.Reservation{}, err
	}
	path := "/c/" + suffix
	u, _ := url.Parse(f.origin + path)
	var res payments.Reservation
	err = store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
		var err error
		res, err = payments.Reserve(ctx, tx, payments.ReserveRequest{
			AgentID: f.agent.ID, Wallet: f.wallet, URL: u, Choices: []requirements.Choice{c},
			Resource: &types.ResourceInfo{URL: f.origin + path}, Now: time.Now(),
			Method: "GET", RequestHash: sha256.Sum256([]byte("GET " + f.origin + path)),
		})
		return err
	})
	return res, err
}

// The database refuses what the code must never do (I3/I13): a signature
// for a voided payment, a voucher above the reserved ceiling, a counter
// going back, and the recovery void of a payment whose voucher is signed.
func TestChannelGuards(t *testing.T) {
	ctx := t.Context()
	f := newFx(t, 1_000_000, 1_000_000, 1_000_000)
	res, err := f.intent(ctx, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	ch := *res.Channel
	dep, _, err := f.deposit(ctx, ch, res.Intent.ID, 5_000)
	if err != nil {
		t.Fatal(err)
	}
	if err := channels.AttachDepositSignature(ctx, f.pool, dep, sig()); err == nil {
		t.Fatal("a deposit signature was replaced")
	}
	v, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: res.Intent.ID, Attempt: 1, Ceiling: big.NewInt(1_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Above the committed escrow: refused before anything is held.
	other, err := f.intent(ctx, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	var denied *channels.DeniedError
	if _, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: other.Intent.ID, Attempt: 1, Ceiling: big.NewInt(11_000),
	}); !errors.As(err, &denied) || denied.Reason != policy.ReasonChannelUnderfunded {
		t.Fatalf("underfunded voucher: %v", err)
	}
	// An increment above the payment's amount.
	if _, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: res.Intent.ID, Attempt: 2, Ceiling: big.NewInt(2_001),
	}); err == nil {
		t.Fatal("an increment above the intent amount was reserved")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE channels SET signed_ceiling = 0 WHERE id = $1`, ch.ID[:]); err == nil {
		t.Fatal("signed_ceiling went back")
	}
	if err := channels.AttachVoucherSignature(ctx, f.pool, v.ID, sig()); err != nil {
		t.Fatal(err)
	}
	// A voucher reserved, then its payment voided (recovery): its
	// signature is refused.
	third, err := f.intent(ctx, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	v3, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: third.Intent.ID, Attempt: 1, Ceiling: big.NewInt(2_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
		_, err := channels.VoidIntent(ctx, tx, third.Intent.ID, "test")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := channels.AttachVoucherSignature(ctx, f.pool, v3.ID, sig()); err == nil {
		t.Fatal("a voucher of a voided payment was signed")
	}
	// The payment is voided: nothing more may be signed for it.
	err = store.InTx(ctx, f.pool, func(tx pgx.Tx) error {
		_, err := channels.VoidIntent(ctx, tx, other.Intent.ID, "test")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{
		ChannelID: ch.ID, IntentID: other.Intent.ID, Attempt: 2, Ceiling: big.NewInt(2_000),
	}); err == nil {
		t.Fatal("a voucher was reserved for a voided payment")
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM channels WHERE id = $1`, ch.ID[:]); err == nil {
		t.Fatal("a channel was deleted")
	}
}
