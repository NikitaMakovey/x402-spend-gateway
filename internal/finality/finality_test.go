package finality_test

import (
	"context"
	"errors"
	"math/big"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	x402types "github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

var chainIDs atomic.Int64

func init() { chainIDs.Store(20_000) }

const (
	price  = 10_000
	funds  = 1_000_000
	origin = "https://seller.example"
)

// The simulated backend serves the "finalized" tag: every 32nd block. This is
// what lets the tests use FinalizedTag rather than a fake head.
func TestFinalizedTagOnSimulatedBackend(t *testing.T) {
	chain := testchain.New(t)
	tag := finality.FinalizedTag{Client: chain.Client}

	chain.Mine(40)
	latest, _ := chain.Client.HeaderByNumber(t.Context(), nil)
	h, err := tag.Finalized(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := (latest.Number.Uint64() - 1) / testchain.FinalizedEvery * testchain.FinalizedEvery; h.Number.Uint64() != want {
		t.Fatalf("finalized = %d at head %d, want %d", h.Number, latest.Number, want)
	}

	n := chain.Finalize(t)
	if h, _ := tag.Finalized(t.Context()); h.Number.Uint64() != n {
		t.Fatalf("finalized = %d after Finalize, want head %d", h.Number, n)
	}

	lm := finality.LatestMinus{Client: chain.Client, Depth: 5}
	if h, err := lm.Finalized(t.Context()); err != nil || h.Number.Uint64() != n-5 {
		t.Fatalf("latest-5 = %v, %v; want %d", h.Number, err, n-5)
	}
	if h, err := (finality.LatestMinus{Client: chain.Client, Depth: 1 << 40}).Finalized(t.Context()); err != nil || h.Number.Uint64() != 0 {
		t.Fatalf("depth beyond genesis = %v, %v", h, err)
	}
}

type env struct {
	chain  *testchain.Chain
	pool   *pgxpool.Pool
	agent  agents.Agent
	asset  ledger.Asset
	svc    *signer.Service
	poller *finality.Poller
}

func setup(t *testing.T) *env {
	t.Helper()
	pool := pgtest.Pool(t)
	// Tests share the database: a chain id per test keeps each poller to its
	// own intents.
	chain := testchain.New(t, testchain.WithAgentFunds(funds), testchain.WithChainID(chainIDs.Add(1)))
	chain.Finalize(t) // the token deployment and the mint are final
	key, err := signer.ParsePrivateKey(chain.Agent.KeyHex())
	if err != nil {
		t.Fatal(err)
	}
	_, hash, _ := agents.NewAPIKey()
	agent, err := agents.Create(t.Context(), pool, t.Name(), hash, chain.Agent.Address)
	if err != nil {
		t.Fatal(err)
	}
	pgtest.PutPolicy(t, pool, agent.ID, pgtest.OpenRules(origin, chain.Seller.Address))
	asset := ledger.Asset{Network: string(chain.Network), Token: chain.Token}
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := ledger.Fund(t.Context(), tx, ledger.FundRequest{
			Wallet: chain.Agent.Address, Asset: asset, Amount: big.NewInt(funds), ExternalRef: "fund:" + uuid.NewString(),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return &env{
		chain: chain, pool: pool, agent: agent, asset: asset,
		svc: &signer.Service{DB: pool, Keys: signer.NewKeyring(key), Allowlist: config.Allowlist{chain.Asset()}},
		poller: &finality.Poller{
			DB: pool, Head: finality.FinalizedTag{Client: chain.Client}, Chain: chain, Network: string(chain.Network),
		},
	}
}

// signedIntent reserves and signs a payment to the seller, as the gateway
// does, and returns the signed authorization.
func (e *env) signedIntent(t *testing.T, timeout int) signer.Signed {
	t.Helper()
	a := e.chain.Asset()
	choice, err := requirements.Policy{Allowlist: config.Allowlist{a}}.Check(x402types.PaymentRequirements{
		Scheme: "exact", Network: string(a.Network), Asset: a.Address, Amount: big.NewInt(price).String(),
		PayTo: e.chain.Seller.Address.Hex(), MaxTimeoutSeconds: timeout,
		Extra: map[string]any{"name": a.Domain.Name, "version": a.Domain.Version},
	})
	if err != nil {
		t.Fatal(err)
	}
	var res payments.Reservation
	if err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		res, err = payments.Reserve(t.Context(), tx, payments.ReserveRequest{
			AgentID: e.agent.ID, Wallet: e.chain.Agent.Address, URL: mustURL(origin + "/paid"),
			Resource: &x402types.ResourceInfo{URL: origin + "/paid"}, Choices: []requirements.Choice{choice}, Now: time.Now(),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	signed, err := e.svc.SignIntent(t.Context(), res.Intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// execute submits the signed authorization onchain from the facilitator account.
func (e *env) execute(t *testing.T, s signer.Signed) {
	t.Helper()
	opts, err := bind.NewKeyedTransactorWithChainID(e.chain.Facilitator.Key, e.chain.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	opts.GasLimit = 300_000
	a := s.Authorization
	tx, err := e.chain.USDC.TransferWithAuthorization(opts, a.From, s.Intent.PayTo, s.Intent.Amount,
		big.NewInt(a.ValidAfter), big.NewInt(a.ValidBefore), a.Nonce, a.Signature)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.chain.Client.TransactionReceipt(t.Context(), tx.Hash())
	if err != nil || r.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("transfer receipt = %+v, %v", r, err)
	}
}

func (e *env) submit(t *testing.T, id uuid.UUID) {
	t.Helper()
	if err := intents.Transition(t.Context(), e.pool, id, intents.StateAuthorized, intents.StateSubmitted); err != nil {
		t.Fatal(err)
	}
}

func (e *env) tick(t *testing.T) finality.Stats {
	t.Helper()
	st, err := e.poller.Tick(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (e *env) requireState(t *testing.T, id uuid.UUID, want intents.State) intents.Intent {
	t.Helper()
	in, err := intents.Get(t.Context(), e.pool, id)
	if err != nil || in.State != want {
		t.Fatalf("intent %s = %s, %v; want %s", id, in.State, err, want)
	}
	return in
}

func (e *env) balances(t *testing.T) (available, held, expense *big.Int) {
	t.Helper()
	var err error
	if available, err = ledger.Available(t.Context(), e.pool, e.chain.Agent.Address, e.asset); err != nil {
		t.Fatal(err)
	}
	if held, err = ledger.Held(t.Context(), e.pool, e.agent.ID, e.asset); err != nil {
		t.Fatal(err)
	}
	if expense, err = ledger.Balance(t.Context(), e.pool, ledger.ExpenseAccount(origin), e.asset); err != nil {
		t.Fatal(err)
	}
	return available, held, expense
}

// I5: post only once authorizationState is true at a finalized block, with
// the onchain evidence as external_ref, and only once.
func TestPollerPostsOnlyFinalized(t *testing.T) {
	e := setup(t)
	s := e.signedIntent(t, 120)
	e.submit(t, s.Intent.ID)
	e.execute(t, s)

	// Executed, but not finalized yet: nothing happens.
	if st := e.tick(t); st.Checked != 1 || st.Settled != 0 || st.Voided != 0 {
		t.Fatalf("before finality: %+v", st)
	}
	e.requireState(t, s.Intent.ID, intents.StateSubmitted)

	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 1 {
		t.Fatalf("after finality: %+v", st)
	}
	e.requireState(t, s.Intent.ID, intents.StateSettled)

	available, held, expense := e.balances(t)
	if available.Int64() != funds-price || held.Sign() != 0 || expense.Int64() != price {
		t.Fatalf("available %s, held %s, expense %s", available, held, expense)
	}
	onchain, _ := e.chain.USDC.BalanceOf(nil, e.chain.Agent.Address)
	if total := new(big.Int).Add(available, held); total.Cmp(onchain) != 0 {
		t.Fatalf("ledger wallet+held = %s, chain balance = %s", total, onchain)
	}
	if tb, _ := ledger.TrialBalance(t.Context(), e.pool, e.asset); tb.Sign() != 0 {
		t.Fatalf("trial balance = %s", tb)
	}
	var ref string
	if err := e.pool.QueryRow(t.Context(), `
		SELECT external_ref FROM ledger_transactions WHERE intent_id = $1 AND kind = 'post'`, s.Intent.ID).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	if want := payments.SettlementRef(e.chain.ChainID, s.Authorization.From, s.Authorization.Nonce); ref != want ||
		!strings.HasPrefix(ref, "eip3009:"+e.chain.ChainID.String()+":0x") {
		t.Fatalf("external_ref = %q, want %q", ref, want)
	}

	// Nothing left to do: no second post.
	if st := e.tick(t); st.Checked != 0 {
		t.Fatalf("second tick: %+v", st)
	}
}

// A signed intent still in authorized (the process died between signing and
// recording submitted) is settled from authorized.
func TestPollerSettlesSignedAuthorized(t *testing.T) {
	e := setup(t)
	s := e.signedIntent(t, 120)
	e.execute(t, s)
	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 1 {
		t.Fatalf("tick: %+v", st)
	}
	e.requireState(t, s.Intent.ID, intents.StateSettled)
}

// I6: void only when the authorization is unused at a finalized block whose
// timestamp is at or past validBefore.
func TestPollerVoidsExpired(t *testing.T) {
	e := setup(t)
	s := e.signedIntent(t, 60)
	e.submit(t, s.Intent.ID)

	e.chain.Finalize(t)
	if st := e.tick(t); st.Checked != 1 || st.Voided != 0 {
		t.Fatalf("inside the window: %+v", st)
	}

	// validBefore passed on the chain, but not at the finalized block yet.
	e.chain.AdjustTime(t, 2*time.Minute)
	if st := e.tick(t); st.Voided != 0 {
		t.Fatalf("expired but not finalized: %+v", st)
	}
	e.requireState(t, s.Intent.ID, intents.StateSubmitted)

	e.chain.Finalize(t)
	if st := e.tick(t); st.Voided != 1 {
		t.Fatalf("expired and finalized: %+v", st)
	}
	in := e.requireState(t, s.Intent.ID, intents.StateVoided)
	if !strings.Contains(in.FailureReason, "validBefore") {
		t.Fatalf("failure reason = %q", in.FailureReason)
	}
	available, held, expense := e.balances(t)
	if available.Int64() != funds || held.Sign() != 0 || expense.Sign() != 0 {
		t.Fatalf("available %s, held %s, expense %s", available, held, expense)
	}
	if used, _ := e.chain.USDC.AuthorizationState(nil, s.Authorization.From, s.Authorization.Nonce); used {
		t.Fatal("voided authorization is used onchain")
	}
}

// Unsigned holds are left to the recovery job.
func TestPollerSkipsUnsigned(t *testing.T) {
	e := setup(t)
	a := e.chain.Asset()
	choice, err := requirements.Policy{Allowlist: config.Allowlist{a}}.Check(x402types.PaymentRequirements{
		Scheme: "exact", Network: string(a.Network), Asset: a.Address, Amount: "1", PayTo: e.chain.Seller.Address.Hex(),
		MaxTimeoutSeconds: 60, Extra: map[string]any{"name": "USDC", "version": "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		_, err := payments.Reserve(t.Context(), tx, payments.ReserveRequest{
			AgentID: e.agent.ID, Wallet: e.chain.Agent.Address, URL: mustURL(origin + "/paid"),
			Resource: &x402types.ResourceInfo{URL: origin + "/paid"}, Choices: []requirements.Choice{choice}, Now: time.Now(),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.chain.AdjustTime(t, 2*time.Minute)
	e.chain.Finalize(t)
	if st := e.tick(t); st.Checked != 0 {
		t.Fatalf("unsigned intent checked: %+v", st)
	}
}

type fakeHead struct{ numbers []int64 }

func (f *fakeHead) Finalized(context.Context) (*types.Header, error) {
	n := f.numbers[0]
	f.numbers = f.numbers[1:]
	return &types.Header{Number: big.NewInt(n)}, nil
}

// I8 (part): the finalized head never moves backwards.
func TestPollerRefusesFinalityRegression(t *testing.T) {
	p := &finality.Poller{
		DB: pgtest.Pool(t), Head: &fakeHead{numbers: []int64{10, 12, 11}}, Network: "eip155:999999",
		Chain: nil, // no intents on this network: the chain is never called
	}
	for range 2 {
		if _, err := p.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Tick(t.Context()); !errors.Is(err, finality.ErrFinalityRegressed) {
		t.Fatalf("err = %v, want ErrFinalityRegressed", err)
	}
}

// forkedHead reports the finalized block number and timestamp of the real
// chain but a different block hash: what a lagging or forked RPC backend
// behind a load balancer could answer for the same height.
type forkedHead struct{ inner finality.Head }

func (f forkedHead) Finalized(ctx context.Context) (*types.Header, error) {
	h, err := f.inner.Finalized(ctx)
	if err != nil {
		return nil, err
	}
	c := types.CopyHeader(h)
	c.Extra = []byte("another block at the same height")
	return c, nil
}

// I5, I6: authorizationState is read at the finalized block's hash, not its
// number. A head that is not the canonical block makes the call fail, so the
// poller neither voids nor posts on the strength of another block's state.
func TestPollerReadsStateAtFinalizedHash(t *testing.T) {
	e := setup(t)
	s := e.signedIntent(t, 60)
	e.submit(t, s.Intent.ID)
	e.chain.AdjustTime(t, 2*time.Minute) // past validBefore, never executed
	e.chain.Finalize(t)

	forked := &finality.Poller{
		DB: e.pool, Head: forkedHead{inner: e.poller.Head}, Chain: e.chain, Network: e.poller.Network,
	}
	st, err := forked.Tick(t.Context())
	if err == nil || st.Voided != 0 {
		t.Fatalf("tick at a non-canonical hash = %+v, %v; want an error and no void", st, err)
	}
	e.requireState(t, s.Intent.ID, intents.StateSubmitted)

	if st := e.tick(t); st.Voided != 1 {
		t.Fatalf("tick at the canonical head: %+v", st)
	}
	e.requireState(t, s.Intent.ID, intents.StateVoided)
}

// Each tick continues where the previous one stopped: an old intent that is
// pending for its whole window cannot keep a newer, settled one from being
// checked (Batch 1 here; 100 in production).
func TestPollerBatchesRoundRobin(t *testing.T) {
	e := setup(t)
	pendingIntent := e.signedIntent(t, 300) // submitted, never executed
	e.submit(t, pendingIntent.Intent.ID)
	settled := e.signedIntent(t, 60)
	e.submit(t, settled.Intent.ID)
	e.execute(t, settled)
	e.chain.Finalize(t)

	e.poller.Batch = 1
	if st := e.tick(t); st.Checked != 1 || st.Settled != 0 {
		t.Fatalf("tick 1: %+v", st)
	}
	if st := e.tick(t); st.Checked != 1 || st.Settled != 1 {
		t.Fatalf("tick 2: %+v (the newer settled intent was not reached)", st)
	}
	e.requireState(t, settled.Intent.ID, intents.StateSettled)
	for i := range 2 { // wraps around to the pending one
		if st := e.tick(t); st.Settled != 0 || st.Voided != 0 {
			t.Fatalf("tick %d: %+v", i+3, st)
		}
	}
	e.requireState(t, pendingIntent.Intent.ID, intents.StateSubmitted)
}

func mustURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}
