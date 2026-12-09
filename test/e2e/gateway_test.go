package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	"pgregory.net/rapid"

	"github.com/NikitaMakovey/x402-spend-gateway/examples/seller"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/admin"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recovery"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

// clock is a test clock: real time plus an adjustable offset.
type clock struct{ offset atomic.Int64 }

func (c *clock) Now() time.Time          { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *clock) Advance(d time.Duration) { c.offset.Add(int64(d)) }

// Tests share one database; a chain id per test keeps each finality poller
// to its own intents. The recovery job has no such filter (it voids every
// stale unsigned hold in the database), so these tests must not call
// t.Parallel: one test's recovery tick would void another's in-flight hold.
var gwChainIDs atomic.Int64

func init() { gwChainIDs.Store(30_000) }

type gwOptions struct {
	sellerDomain *config.EIP712Domain
	sellerAsset  string                          // override the advertised token address
	sellerWrap   func(http.Handler) http.Handler // e.g. never settle
	maxTimeout   time.Duration                   // policy cap; zero = default (300 s)
	hooks        gateway.Hooks
	strictEgress bool // production egress options: https only, nothing private
	noFunding    bool
	// rules is the agent's policy; nil means pgtest.OpenRules for the seller.
	rules    func(e *gwEnv) policy.Rules
	noPolicy bool // the agent has no policy at all
	// altPrice, if set, is a second seller price, served while e.altPrice is
	// true (a price change between two requests).
	altPrice int64
	// altPayTo is the alternate seller's payTo; zero means chain.Seller.
	altPayTo common.Address
	// batch, if set, deploys the batch-settlement contract and puts a
	// batch-settlement seller (testchain.StartBatchSeller) in front instead
	// of the demo seller; the gateway accepts batch-settlement.
	batch *testchain.BatchSellerOptions
}

// gwEnv is a running gateway in front of the demo seller, on a simulated
// chain with the SDK facilitator, backed by Postgres.
type gwEnv struct {
	chain      *testchain.Chain
	pool       *pgxpool.Pool
	agent      agents.Agent
	apiKey     string
	asset      ledger.Asset
	gatewayURL string
	sellerURL  string
	origin     string
	paidHits   atomic.Int32 // seller requests carrying PAYMENT-SIGNATURE
	gwClock    *clock       // validity windows (gateway and signer)
	idemClock  *clock       // idempotency locks
	poller     *finality.Poller
	recovery   *recovery.Job
	useAlt     atomic.Bool   // serve gwOptions.altPrice
	admin      *admin.Client // the admin listener, with an admin key
	adminURL   string
	// batchSeller is the batch-settlement seller (gwOptions.batch).
	batchSeller *testchain.BatchSeller
}

func newGateway(t *testing.T, o gwOptions) *gwEnv {
	t.Helper()
	pool := pgtest.Pool(t)
	chain := testchain.New(t, testchain.WithChainID(gwChainIDs.Add(1)))
	chain.Finalize(t) // token deployment and mint are final

	facilitator := x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: chain.StartFacilitator(t)})
	asset := chain.Asset()
	if o.sellerDomain != nil {
		asset.Domain = *o.sellerDomain
	}
	if o.sellerAsset != "" {
		asset.Address = o.sellerAsset
	}
	h, err := seller.NewHandler(t.Context(), seller.Config{
		Asset: asset, PayTo: chain.Seller.Address.Hex(), Amount: big.NewInt(price).String(), Facilitator: facilitator,
	})
	if err != nil {
		t.Fatalf("seller: %v", err)
	}
	alt := h
	if o.altPrice != 0 {
		altPayTo := chain.Seller.Address
		if o.altPayTo != (common.Address{}) {
			altPayTo = o.altPayTo
		}
		if alt, err = seller.NewHandler(t.Context(), seller.Config{
			Asset: asset, PayTo: altPayTo.Hex(), Amount: big.NewInt(o.altPrice).String(), Facilitator: facilitator,
		}); err != nil {
			t.Fatalf("seller: %v", err)
		}
	}
	if o.sellerWrap != nil {
		h, alt = o.sellerWrap(h), o.sellerWrap(alt)
	}
	e := &gwEnv{chain: chain, pool: pool, gwClock: &clock{}, idemClock: &clock{}}
	sellerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(gateway.HeaderPaymentSignature) != "" {
			e.paidHits.Add(1)
		}
		if e.useAlt.Load() {
			alt.ServeHTTP(w, r)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(sellerSrv.Close)
	e.sellerURL = sellerSrv.URL + seller.PaidPath
	e.origin = strings.TrimSuffix(sellerSrv.URL, "/")
	if o.batch != nil {
		chain.DeployBatchSettlement(t)
		chain.Finalize(t)
		e.batchSeller = chain.StartBatchSeller(t, *o.batch)
		e.sellerURL = e.batchSeller.URL + "/paid/x"
		e.origin = strings.TrimSuffix(e.batchSeller.URL, "/")
	}

	key, hash, err := agents.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	e.apiKey = key
	if e.agent, err = agents.Create(t.Context(), pool, t.Name(), hash, chain.Agent.Address); err != nil {
		t.Fatal(err)
	}
	e.asset = ledger.Asset{Network: string(chain.Network), Token: chain.Token}
	if !o.noFunding {
		e.fund(t, testchain.DefaultAgentFunds)
	}
	rules := pgtest.OpenRules(e.origin, chain.Seller.Address)
	if o.rules != nil {
		rules = o.rules(e)
	}
	if !o.noPolicy {
		pgtest.PutPolicy(t, pool, e.agent.ID, rules)
	}

	allow := config.Allowlist{chain.Asset()}
	key2, err := signer.ParsePrivateKey(chain.Agent.KeyHex())
	if err != nil {
		t.Fatal(err)
	}
	egressOpts := egress.Options{AllowHTTP: true, AllowAnyPort: true, AllowPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	if o.strictEgress {
		egressOpts = egress.Options{}
	}
	gw, err := gateway.New(gateway.Config{
		DB:          pool,
		Egress:      egress.New(egressOpts),
		Policy:      requirements.Policy{Allowlist: allow, MaxTimeout: o.maxTimeout, BatchSettlement: o.batch != nil},
		Signer:      &signer.Service{DB: pool, Keys: signer.NewKeyring(key2), Allowlist: allow, MaxWindow: o.maxTimeout, Now: e.gwClock.Now},
		Idempotency: &idempotency.Store{DB: pool, Now: e.idemClock.Now},
		Now:         e.gwClock.Now,
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		TestHooks:   o.hooks,
		Batch:       gateway.BatchConfig{Reader: chain.Client},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wired as in `spendgate serve` (cmd/gateway listeners, tested there):
	// tracing and metrics middleware on both listeners, /metrics on the
	// admin listener only.
	gwSrv := httptest.NewServer(telemetry.AgentHandler(gw.Handler()))
	t.Cleanup(gwSrv.Close)
	e.gatewayURL = gwSrv.URL

	e.poller = &finality.Poller{
		DB: pool, Head: finality.FinalizedTag{Client: chain.Client}, Chain: chain, Network: string(chain.Network),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Deposits: o.batch != nil,
	}
	e.recovery = &recovery.Job{DB: pool, After: time.Millisecond, Now: e.gwClock.Now}

	adm, err := admin.New(admin.Config{DB: pool, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DefaultWallet: chain.Agent.Address, CanSign: func(common.Address) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := telemetry.NewRegistry(&telemetry.DBCollector{DB: pool, MinInterval: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	admSrv := httptest.NewServer(telemetry.AdminHandler(adm.Handler(), reg))
	t.Cleanup(admSrv.Close)
	_, adminKey, err := admin.CreateKey(t.Context(), pool, "e2e-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	e.adminURL = admSrv.URL
	e.admin = &admin.Client{BaseURL: admSrv.URL, Key: adminKey}
	return e
}

func (e *gwEnv) fund(t *testing.T, amount int64) {
	t.Helper()
	if err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		_, err := ledger.Fund(t.Context(), tx, ledger.FundRequest{
			Wallet: e.chain.Agent.Address, Asset: e.asset, Amount: big.NewInt(amount),
			ExternalRef: fmt.Sprintf("test-deposit:%s:%s", e.chain.Network, uuid.NewString()),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type gwResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func (r gwResponse) errorCode() string { return r.Header.Get(gateway.HeaderError) }

// fetch calls POST /v1/fetch as the agent.
func (e *gwEnv) fetch(t *testing.T, idemKey string, req gateway.FetchRequest) gwResponse {
	t.Helper()
	return e.fetchAs(t, e.apiKey, idemKey, req)
}

func (e *gwEnv) fetchAs(t *testing.T, apiKey, idemKey string, req gateway.FetchRequest) gwResponse {
	t.Helper()
	body, _ := json.Marshal(req)
	r, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.gatewayURL+"/v1/fetch", bytes.NewReader(body))
	if err != nil {
		t.Error(err)
		return gwResponse{}
	}
	if apiKey != "" {
		r.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if idemKey != "" {
		r.Header.Set(gateway.HeaderIdempotencyKey, idemKey)
	}
	resp, err := agentClient.Do(r)
	if err != nil {
		t.Error(err)
		return gwResponse{}
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return gwResponse{Status: resp.StatusCode, Header: resp.Header, Body: b}
}

// agentClient does not follow redirects: a 3xx from the gateway is the
// seller's, passed through.
var agentClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (e *gwEnv) paidRequest() gateway.FetchRequest { return gateway.FetchRequest{URL: e.sellerURL} }

func (e *gwEnv) tick(t *testing.T) finality.Stats {
	t.Helper()
	st, err := e.poller.Tick(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// counts returns this agent's intents, authorizations (nonces) and holds.
func (e *gwEnv) counts(t *testing.T) (nIntents, nAuths, nHolds int) {
	t.Helper()
	err := e.pool.QueryRow(t.Context(), `
		SELECT
		  (SELECT count(*) FROM payment_intents WHERE agent_id = $1),
		  (SELECT count(*) FROM authorizations a JOIN payment_intents i ON i.id = a.intent_id WHERE i.agent_id = $1),
		  (SELECT count(*) FROM ledger_transactions l JOIN payment_intents i ON i.id = l.intent_id
		   WHERE i.agent_id = $1 AND l.kind = 'hold')`, e.agent.ID).Scan(&nIntents, &nAuths, &nHolds)
	if err != nil {
		t.Fatal(err)
	}
	return nIntents, nAuths, nHolds
}

func (e *gwEnv) onlyIntent(t *testing.T) (intents.Intent, intents.Authorization) {
	t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(t.Context(), `SELECT id FROM payment_intents WHERE agent_id = $1`, e.agent.ID).Scan(&id); err != nil {
		t.Fatalf("only intent: %v", err)
	}
	in, err := intents.Get(t.Context(), e.pool, id)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := intents.GetAuthorization(t.Context(), e.pool, id)
	if err != nil {
		t.Fatal(err)
	}
	return in, auth
}

// requireLedgerMatchesChain: every transaction balances, and the ledger's
// view of the wallet (available + held) equals the token balance at the
// finalized block. (At latest a paid transfer is visible before the poller
// may post it, so latest is not the comparison point.)
func (e *gwEnv) requireLedgerMatchesChain(t *testing.T) (available, held *big.Int) {
	t.Helper()
	var err error
	if tb, err := ledger.TrialBalance(t.Context(), e.pool, e.asset); err != nil || tb.Sign() != 0 {
		t.Fatalf("trial balance = %s, %v", tb, err)
	}
	if available, err = ledger.Available(t.Context(), e.pool, e.chain.Agent.Address, e.asset); err != nil {
		t.Fatal(err)
	}
	if held, err = ledger.Held(t.Context(), e.pool, e.agent.ID, e.asset); err != nil {
		t.Fatal(err)
	}
	fin, err := finality.FinalizedTag{Client: e.chain.Client}.Finalized(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	onchain, err := e.chain.USDC.BalanceOf(&bind.CallOpts{BlockNumber: fin.Number}, e.chain.Agent.Address)
	if err != nil {
		t.Fatal(err)
	}
	if total := new(big.Int).Add(available, held); total.Cmp(onchain) != 0 {
		t.Fatalf("ledger available %s + held %s != chain balance %s", available, held, onchain)
	}
	return available, held
}

func (e *gwEnv) expense(t *testing.T) *big.Int {
	t.Helper()
	v, err := ledger.Balance(t.Context(), e.pool, ledger.ExpenseAccount(e.origin), e.asset)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func requireStatus(t *testing.T, r gwResponse, status int, code string) {
	t.Helper()
	if r.Status != status || r.errorCode() != code {
		t.Fatalf("status %d (%s), want %d (%s); body %s", r.Status, r.errorCode(), status, code, r.Body)
	}
}

// Agent -> gateway -> seller 402 -> gateway pays -> 200; the poller posts
// once the transfer is final; the ledger balances and matches the chain; a
// retry with the same key replays the response without paying again.
func TestGatewayPaysAndSettles(t *testing.T) {
	e := newGateway(t, gwOptions{})
	sellerBefore := balance(t, e.chain, e.chain.Seller.Address)

	res := e.fetch(t, "order-1", e.paidRequest())
	if res.Status != http.StatusOK || !strings.Contains(string(res.Body), "paid content") {
		t.Fatalf("status %d, body %s", res.Status, res.Body)
	}
	settle, err := x402http.Newx402HTTPClient(nil).GetPaymentSettleResponse(map[string]string{
		"PAYMENT-RESPONSE": res.Header.Get(gateway.HeaderPaymentResponse),
	})
	if err != nil || !settle.Success || settle.Transaction == "" {
		t.Fatalf("PAYMENT-RESPONSE = %+v, %v", settle, err)
	}
	in, auth := e.onlyIntent(t)
	if res.Header.Get(gateway.HeaderIntentID) != in.ID.String() {
		t.Fatalf("intent header = %q, want %s", res.Header.Get(gateway.HeaderIntentID), in.ID)
	}
	// The seller's PAYMENT-RESPONSE is a claim, not evidence: tx_hash stays
	// empty for the indexer (I4) to fill from the chain.
	if in.State != intents.StateSubmitted || in.TxHash != nil {
		t.Fatalf("intent = %s, tx %v", in.State, in.TxHash)
	}
	if in.Origin != e.origin || in.ResourceURL != e.sellerURL || in.Amount.Int64() != price || in.PayTo != e.chain.Seller.Address {
		t.Fatalf("intent terms = %+v", in)
	}
	if window := auth.ValidBefore - time.Now().Unix(); window > 120 || window < 100 {
		t.Fatalf("validBefore - now = %d, want ~120 (the seller's maxTimeoutSeconds)", window)
	}
	wantDelta(t, "seller", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), +price)
	if used, _ := e.chain.USDC.AuthorizationState(nil, e.chain.Agent.Address, auth.Nonce); !used {
		t.Fatal("authorizationState = false after a 200")
	}

	// Paid, but not final: the hold stays.
	if _, held := e.requireLedgerMatchesChain(t); held.Int64() != price {
		t.Fatalf("held = %s before finality", held)
	}
	if st := e.tick(t); st.Settled != 0 {
		t.Fatalf("posted before finality: %+v", st)
	}
	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 1 {
		t.Fatalf("tick after finality: %+v", st)
	}
	if in, _ := intents.Get(t.Context(), e.pool, in.ID); in.State != intents.StateSettled {
		t.Fatalf("intent = %s, want settled", in.State)
	}
	available, held := e.requireLedgerMatchesChain(t)
	if available.Int64() != testchain.DefaultAgentFunds-price || held.Sign() != 0 || e.expense(t).Int64() != price {
		t.Fatalf("available %s, held %s, expense %s", available, held, e.expense(t))
	}
	// Post moved the budget from held to spent.
	if b := e.requireProjectionMatchesLedger(t); b.Held.Sign() != 0 || b.Spent.Int64() != price {
		t.Fatalf("budget after post = %+v", b)
	}

	// Retry: the stored response, byte for byte; no new nonce, hold or payment.
	head := blockNumber(t, e.chain)
	again := e.fetch(t, "order-1", e.paidRequest())
	if again.Status != res.Status || !bytes.Equal(again.Body, res.Body) ||
		again.Header.Get(gateway.HeaderPaymentResponse) != res.Header.Get(gateway.HeaderPaymentResponse) ||
		again.Header.Get(gateway.HeaderIntentID) != in.ID.String() || again.Header.Get(gateway.HeaderReplayed) != "true" {
		t.Fatalf("replay = %d %s %v", again.Status, again.Body, again.Header)
	}
	if ni, na, nh := e.counts(t); ni != 1 || na != 1 || nh != 1 {
		t.Fatalf("after retry: %d intents, %d authorizations, %d holds", ni, na, nh)
	}
	if e.paidHits.Load() != 1 || blockNumber(t, e.chain) != head {
		t.Fatalf("seller paid requests = %d, blocks %d -> %d", e.paidHits.Load(), head, blockNumber(t, e.chain))
	}

	// Same key, different request: 422.
	other := e.paidRequest()
	other.Headers = map[string]string{"X-Variant": "b"}
	requireStatus(t, e.fetch(t, "order-1", other), http.StatusUnprocessableEntity, gateway.CodeIdempotencyMismatch)

	// An unpaid (non-402) response is proxied too.
	free := e.fetch(t, "free-1", gateway.FetchRequest{URL: e.origin + "/free"})
	if free.Status != http.StatusNotFound || free.Header.Get(gateway.HeaderIntentID) != "" {
		t.Fatalf("free = %d %v", free.Status, free.Header)
	}
}

// However many identical requests race with one Idempotency-Key (2, 8, 16),
// the gateway creates one intent, one nonce and one hold, pays once, and every
// later retry gets the same response. TestGatewayRetriesProperty generates
// such bursts together with crashes and stale locks.
func TestGatewayConcurrentRetriesPayOnce(t *testing.T) {
	e := newGateway(t, gwOptions{})
	sellerBefore := balance(t, e.chain, e.chain.Seller.Address)
	rounds := []int{2, 8, 16}
	for round, n := range rounds {
		key := fmt.Sprintf("race-%d", round)
		responses := make([]gwResponse, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() { responses[i] = e.fetch(t, key, e.paidRequest()) })
		}
		wg.Wait()

		var first *gwResponse
		for i, r := range responses {
			switch {
			case r.Status == http.StatusOK:
				if first == nil {
					first = &responses[i]
				} else if !bytes.Equal(r.Body, first.Body) || r.Header.Get(gateway.HeaderIntentID) != first.Header.Get(gateway.HeaderIntentID) {
					t.Fatalf("round %d: two different 200s", round)
				}
			case r.Status == http.StatusConflict && r.errorCode() == gateway.CodeInProgress:
			default:
				t.Fatalf("round %d: status %d (%s) %s", round, r.Status, r.errorCode(), r.Body)
			}
		}
		// Sequential retries now replay the one result.
		for range 3 {
			r := e.fetch(t, key, e.paidRequest())
			if r.Status != http.StatusOK || r.Header.Get(gateway.HeaderReplayed) != "true" ||
				(first != nil && !bytes.Equal(r.Body, first.Body)) {
				t.Fatalf("round %d: retry = %d %s", round, r.Status, r.Body)
			}
		}
		if ni, na, nh := e.counts(t); ni != round+1 || na != round+1 || nh != round+1 {
			t.Fatalf("after round %d: %d intents, %d nonces, %d holds; want %d each", round, ni, na, nh, round+1)
		}
		if got := e.paidHits.Load(); int(got) != round+1 {
			t.Fatalf("after round %d: seller saw %d paid requests", round, got)
		}
	}
	wantDelta(t, "seller", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), int64(len(rounds))*price)
	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != len(rounds) {
		t.Fatalf("tick: %+v", st)
	}
	if available, held := e.requireLedgerMatchesChain(t); held.Sign() != 0 ||
		available.Int64() != testchain.DefaultAgentFunds-int64(len(rounds))*price {
		t.Fatalf("available %s, held %s", available, held)
	}
}

// requireNothingPaid: no intent, no hold, no signature reached the seller.
func (e *gwEnv) requireNothingPaid(t *testing.T) {
	t.Helper()
	if ni, na, nh := e.counts(t); ni+na+nh != 0 {
		t.Fatalf("%d intents, %d authorizations, %d holds; want none", ni, na, nh)
	}
	if e.paidHits.Load() != 0 {
		t.Fatalf("seller received %d PAYMENT-SIGNATURE requests", e.paidHits.Load())
	}
	if available, held := e.requireLedgerMatchesChain(t); available.Int64() != testchain.DefaultAgentFunds || held.Sign() != 0 {
		t.Fatalf("available %s, held %s", available, held)
	}
}

// I11: the demo seller asks for maxTimeoutSeconds = 120; a gateway capped at
// 60 s refuses instead of signing a longer-lived authorization.
func TestGatewayRefusesMaxTimeoutAboveCap(t *testing.T) {
	e := newGateway(t, gwOptions{maxTimeout: 60 * time.Second})
	res := e.fetch(t, "k", e.paidRequest())
	requireStatus(t, res, http.StatusForbidden, gateway.CodePaymentRefused)
	if !strings.Contains(string(res.Body), "maxTimeoutSeconds 120 is above the cap of 60") {
		t.Fatalf("body = %s", res.Body)
	}
	e.requireNothingPaid(t)
}

// A seller advertising another EIP-712 domain, or another token, gets no
// signature: the gateway only signs under the pinned (network, asset, domain).
func TestGatewayRefusesForeignDomainOrAsset(t *testing.T) {
	for _, tt := range []struct {
		name   string
		opts   gwOptions
		reason string
	}{
		{"foreign domain", gwOptions{sellerDomain: &config.EIP712Domain{Name: "USD Coin", Version: "2"}}, "does not match the pinned"},
		{"foreign version", gwOptions{sellerDomain: &config.EIP712Domain{Name: "USDC", Version: "1"}}, "does not match the pinned"},
		{"foreign asset", gwOptions{sellerAsset: "0x00000000000000000000000000000000000000ee"}, "is not allowlisted"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newGateway(t, tt.opts)
			res := e.fetch(t, "k", e.paidRequest())
			requireStatus(t, res, http.StatusForbidden, gateway.CodePaymentRefused)
			if !strings.Contains(string(res.Body), tt.reason) {
				t.Fatalf("body = %s", res.Body)
			}
			e.requireNothingPaid(t)
		})
	}
}

// SSRF: the production egress guard refuses metadata, loopback and private
// addresses and plain http; redirects are returned, never followed.
func TestGatewayEgressGuard(t *testing.T) {
	var internalHits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { internalHits.Add(1) }))
	t.Cleanup(internal.Close)
	port := internal.URL[strings.LastIndex(internal.URL, ":")+1:]

	strict := newGateway(t, gwOptions{strictEgress: true})
	for _, tt := range []struct {
		url    string
		status int
		code   string
	}{
		{"https://169.254.169.254/latest/meta-data/iam/security-credentials/", http.StatusForbidden, gateway.CodeEgressBlocked},
		{"https://[::ffff:169.254.169.254]/latest/meta-data/", http.StatusForbidden, gateway.CodeEgressBlocked},
		{"https://localhost/", http.StatusForbidden, gateway.CodeEgressBlocked},
		{"https://127.0.0.1/", http.StatusForbidden, gateway.CodeEgressBlocked},
		{"https://[::1]/", http.StatusForbidden, gateway.CodeEgressBlocked},
		{"https://10.0.0.1/", http.StatusForbidden, gateway.CodeEgressBlocked},
		{"https://192.168.1.1/", http.StatusForbidden, gateway.CodeEgressBlocked},
		{"https://0.0.0.0/", http.StatusForbidden, gateway.CodeEgressBlocked},
		// Only port 443: no other services on public hosts, no port scans.
		{"https://localhost:" + port + "/", http.StatusBadRequest, gateway.CodeURLNotAllowed},
		{"https://1.1.1.1:53/", http.StatusBadRequest, gateway.CodeURLNotAllowed},
		{"https://1.1.1.1:22/", http.StatusBadRequest, gateway.CodeURLNotAllowed},
		{internal.URL, http.StatusBadRequest, gateway.CodeURLNotAllowed}, // http
		{"file:///etc/passwd", http.StatusBadRequest, gateway.CodeURLNotAllowed},
		{"https://user:pw@seller.example/", http.StatusBadRequest, gateway.CodeURLNotAllowed},
	} {
		t.Run(tt.url, func(t *testing.T) {
			res := strict.fetch(t, "ssrf-"+uuid.NewString(), gateway.FetchRequest{URL: tt.url})
			requireStatus(t, res, tt.status, tt.code)
			// The resolved address is never echoed: "localhost" must not
			// tell the agent what it resolves to.
			if tt.code == gateway.CodeEgressBlocked && !strings.Contains(string(res.Body), `"the destination is not allowed"`) {
				t.Fatalf("blocked body = %s", res.Body)
			}
		})
	}
	if internalHits.Load() != 0 {
		t.Fatalf("internal server reached %d times", internalHits.Load())
	}

	// Redirects: even with loopback allowed (test egress), the gateway hands
	// the 3xx back and never visits the target.
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("to"), http.StatusFound) // #nosec G710 -- an open redirect is the point of this test seller
	}))
	t.Cleanup(redirector.Close)
	lax := newGateway(t, gwOptions{})
	for _, target := range []string{internal.URL + "/admin", "http://169.254.169.254/latest/meta-data/"} {
		res := lax.fetch(t, "redirect-"+uuid.NewString(), gateway.FetchRequest{URL: redirector.URL + "/?to=" + target})
		if res.Status != http.StatusFound || res.Header.Get("Location") != target {
			t.Fatalf("redirect to %s: %d %v", target, res.Status, res.Header)
		}
	}
	if internalHits.Load() != 0 {
		t.Fatalf("redirect target reached %d times", internalHits.Load())
	}
}

// Crash after hold: intent, hold and nonce are committed, the process dies
// before signing. A retry with the same key, once the lock is stale, resumes
// the intent with the same nonce and the same hold and pays.
func TestGatewayCrashAfterHoldResumes(t *testing.T) {
	var crash atomic.Bool
	crash.Store(true)
	e := newGateway(t, gwOptions{hooks: gateway.Hooks{AfterReserve: func(context.Context, uuid.UUID) error {
		if crash.Load() {
			return errors.New("crash after hold")
		}
		return nil
	}}})

	requireStatus(t, e.fetch(t, "k", e.paidRequest()), http.StatusInternalServerError, gateway.CodeInternal)
	in, auth := e.onlyIntent(t)
	if in.State != intents.StateAuthorized || auth.Signature != nil || e.paidHits.Load() != 0 {
		t.Fatalf("after crash: %s, signature %x, paid %d", in.State, auth.Signature, e.paidHits.Load())
	}
	if _, held := e.requireLedgerMatchesChain(t); held.Int64() != price {
		t.Fatalf("held = %s", held)
	}

	// The dead request still holds the key.
	crash.Store(false)
	requireStatus(t, e.fetch(t, "k", e.paidRequest()), http.StatusConflict, gateway.CodeInProgress)

	e.idemClock.Advance(idempotency.DefaultLockTimeout + time.Second)
	res := e.fetch(t, "k", e.paidRequest())
	if res.Status != http.StatusOK || res.Header.Get(gateway.HeaderIntentID) != in.ID.String() {
		t.Fatalf("resumed = %d %s", res.Status, res.Body)
	}
	if ni, na, nh := e.counts(t); ni != 1 || na != 1 || nh != 1 {
		t.Fatalf("after resume: %d intents, %d nonces, %d holds", ni, na, nh)
	}
	in2, auth2 := e.onlyIntent(t)
	if in2.ID != in.ID || auth2.Nonce != auth.Nonce || auth2.Signature == nil || in2.State != intents.StateSubmitted {
		t.Fatalf("resumed intent %s nonce %x state %s", in2.ID, auth2.Nonce, in2.State)
	}
	if used, _ := e.chain.USDC.AuthorizationState(nil, e.chain.Agent.Address, auth.Nonce); !used {
		t.Fatal("the recorded nonce was not the one paid")
	}
	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 1 {
		t.Fatalf("tick: %+v", st)
	}
	e.requireLedgerMatchesChain(t)
}

// Crash after signing: the retry re-sends the stored signature, not a new one.
func TestGatewayCrashAfterSignResendsSameSignature(t *testing.T) {
	var crash atomic.Bool
	crash.Store(true)
	e := newGateway(t, gwOptions{hooks: gateway.Hooks{AfterSign: func(context.Context, uuid.UUID) error {
		if crash.Load() {
			return errors.New("crash after sign")
		}
		return nil
	}}})
	requireStatus(t, e.fetch(t, "k", e.paidRequest()), http.StatusInternalServerError, gateway.CodeInternal)
	_, auth := e.onlyIntent(t)
	if auth.Signature == nil || e.paidHits.Load() != 0 {
		t.Fatalf("after crash: signature %x, paid %d", auth.Signature, e.paidHits.Load())
	}

	crash.Store(false)
	e.idemClock.Advance(idempotency.DefaultLockTimeout + time.Second)
	if res := e.fetch(t, "k", e.paidRequest()); res.Status != http.StatusOK {
		t.Fatalf("resumed = %d %s", res.Status, res.Body)
	}
	_, auth2 := e.onlyIntent(t)
	if !bytes.Equal(auth2.Signature, auth.Signature) || auth2.Nonce != auth.Nonce || e.paidHits.Load() != 1 {
		t.Fatalf("signature or nonce changed on resume (paid %d)", e.paidHits.Load())
	}
}

// Crash after hold and nobody retries: the recovery job voids the unsigned
// hold. A late retry gets the intent's final state, not a new payment.
func TestGatewayCrashAfterHoldRecoveryVoids(t *testing.T) {
	e := newGateway(t, gwOptions{hooks: gateway.Hooks{AfterReserve: func(context.Context, uuid.UUID) error {
		return errors.New("crash after hold")
	}}})
	requireStatus(t, e.fetch(t, "k", e.paidRequest()), http.StatusInternalServerError, gateway.CodeInternal)
	time.Sleep(5 * time.Millisecond)
	if n, err := e.recovery.Tick(t.Context()); err != nil || n < 1 {
		t.Fatalf("recovery = %d, %v", n, err)
	}
	in, _ := e.onlyIntent(t)
	if in.State != intents.StateVoided {
		t.Fatalf("intent = %s, want voided", in.State)
	}
	if available, held := e.requireLedgerMatchesChain(t); available.Int64() != testchain.DefaultAgentFunds || held.Sign() != 0 {
		t.Fatalf("available %s, held %s", available, held)
	}

	e.idemClock.Advance(idempotency.DefaultLockTimeout + time.Second)
	res := e.fetch(t, "k", e.paidRequest())
	requireStatus(t, res, http.StatusConflict, gateway.CodeIntentResolved)
	if ni, na, nh := e.counts(t); ni != 1 || na != 1 || nh != 1 || e.paidHits.Load() != 0 {
		t.Fatalf("after late retry: %d intents, %d nonces, %d holds, %d paid", ni, na, nh, e.paidHits.Load())
	}
}

// I4: a retry after validBefore gets `expired`, never a new nonce.
func TestGatewayRetryAfterValidBeforeExpired(t *testing.T) {
	e := newGateway(t, gwOptions{hooks: gateway.Hooks{AfterReserve: func(context.Context, uuid.UUID) error {
		return errors.New("crash after hold")
	}}})
	requireStatus(t, e.fetch(t, "k", e.paidRequest()), http.StatusInternalServerError, gateway.CodeInternal)

	e.gwClock.Advance(3 * time.Minute) // past validBefore (now + 120 s)
	e.idemClock.Advance(idempotency.DefaultLockTimeout + time.Second)
	res := e.fetch(t, "k", e.paidRequest())
	requireStatus(t, res, http.StatusGone, gateway.CodeAuthorizationExpired)
	again := e.fetch(t, "k", e.paidRequest()) // stored
	if again.Status != http.StatusGone || again.Header.Get(gateway.HeaderReplayed) != "true" {
		t.Fatalf("second retry = %d", again.Status)
	}
	if ni, na, nh := e.counts(t); ni != 1 || na != 1 || nh != 1 || e.paidHits.Load() != 0 {
		t.Fatalf("%d intents, %d nonces, %d holds, %d paid", ni, na, nh, e.paidHits.Load())
	}
	_, auth := e.onlyIntent(t)
	if auth.Signature != nil {
		t.Fatal("expired authorization was signed")
	}
}

// I6: the seller takes the signed payment but never settles it. The hold
// stays until a finalized block is past validBefore with the authorization
// unused; then it is voided.
func TestGatewayUnsettledAuthorizationVoided(t *testing.T) {
	e := newGateway(t, gwOptions{sellerWrap: func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(gateway.HeaderPaymentSignature) != "" {
				http.Error(w, "seller is down", http.StatusServiceUnavailable)
				return
			}
			h.ServeHTTP(w, r)
		})
	}})
	res := e.fetch(t, "k", e.paidRequest())
	if res.Status != http.StatusServiceUnavailable || res.Header.Get(gateway.HeaderIntentID) == "" {
		t.Fatalf("status %d, headers %v", res.Status, res.Header)
	}
	in, auth := e.onlyIntent(t)
	if in.State != intents.StateSubmitted || e.paidHits.Load() != 1 {
		t.Fatalf("intent %s, paid %d", in.State, e.paidHits.Load())
	}

	e.chain.Finalize(t)
	if st := e.tick(t); st.Voided != 0 {
		t.Fatalf("voided inside the window: %+v", st)
	}
	if _, held := e.requireLedgerMatchesChain(t); held.Int64() != price {
		t.Fatalf("held = %s", held)
	}

	// validBefore passes onchain; void only once that block is final.
	e.chain.AdjustTime(t, time.Duration(auth.ValidBefore-time.Now().Unix()+30)*time.Second)
	if st := e.tick(t); st.Voided != 0 {
		t.Fatalf("voided before the expired block was final: %+v", st)
	}
	e.chain.Finalize(t)
	if st := e.tick(t); st.Voided != 1 {
		t.Fatalf("tick: %+v", st)
	}
	if in, _ := intents.Get(t.Context(), e.pool, in.ID); in.State != intents.StateVoided {
		t.Fatalf("intent = %s", in.State)
	}
	if available, held := e.requireLedgerMatchesChain(t); available.Int64() != testchain.DefaultAgentFunds || held.Sign() != 0 {
		t.Fatalf("available %s, held %s", available, held)
	}
	if e.expense(t).Sign() != 0 {
		t.Fatalf("expense = %s", e.expense(t))
	}
	// Void released the day's budget (DoD: void releases budget).
	if b := e.requireProjectionMatchesLedger(t); b.Held.Sign() != 0 || b.Spent.Sign() != 0 {
		t.Fatalf("budget after void = %+v", b)
	}
}

func TestGatewayInsufficientFunds(t *testing.T) {
	e := newGateway(t, gwOptions{noFunding: true})
	requireStatus(t, e.fetch(t, "k", e.paidRequest()), http.StatusForbidden, gateway.CodeInsufficientFunds)
	if ni, na, nh := e.counts(t); ni+na+nh != 0 || e.paidHits.Load() != 0 {
		t.Fatalf("%d intents, %d nonces, %d holds, %d paid", ni, na, nh, e.paidHits.Load())
	}
	// Nothing was stored under the key: after a deposit the same key works.
	e.fund(t, testchain.DefaultAgentFunds)
	if res := e.fetch(t, "k", e.paidRequest()); res.Status != http.StatusOK {
		t.Fatalf("after funding: %d %s", res.Status, res.Body)
	}
}

func TestGatewayAuthAndValidation(t *testing.T) {
	e := newGateway(t, gwOptions{})
	req := e.paidRequest()

	requireStatus(t, e.fetchAs(t, "", "k", req), http.StatusUnauthorized, gateway.CodeUnauthorized)
	requireStatus(t, e.fetchAs(t, e.apiKey+"x", "k", req), http.StatusUnauthorized, gateway.CodeUnauthorized)
	requireStatus(t, e.fetchAs(t, "sgk_unknown", "k", req), http.StatusUnauthorized, gateway.CodeUnauthorized)

	// X-Agent-Key is accepted as well as Authorization: Bearer.
	body, _ := json.Marshal(gateway.FetchRequest{URL: e.origin + "/free"})
	r, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, e.gatewayURL+"/v1/fetch", bytes.NewReader(body))
	r.Header.Set(gateway.HeaderAgentKey, e.apiKey)
	r.Header.Set(gateway.HeaderIdempotencyKey, "x-agent-key")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || resp.Header.Get(gateway.HeaderError) != "" {
		t.Fatalf("X-Agent-Key: %d %s", resp.StatusCode, resp.Header.Get(gateway.HeaderError))
	}

	requireStatus(t, e.fetch(t, "", req), http.StatusBadRequest, gateway.CodeIdempotencyKey)
	requireStatus(t, e.fetch(t, "has space", req), http.StatusBadRequest, gateway.CodeIdempotencyKey)
	for _, h := range []string{"PAYMENT-SIGNATURE", "x-payment", "Host", "Transfer-Encoding", "Spendgate-Intent-Id"} {
		bad := e.paidRequest()
		bad.Headers = map[string]string{h: "x"}
		requireStatus(t, e.fetch(t, "h-"+h, bad), http.StatusBadRequest, gateway.CodeHeaderNotAllowed)
	}
	requireStatus(t, e.fetch(t, "m", gateway.FetchRequest{URL: e.sellerURL, Method: "CONNECT"}), http.StatusBadRequest, gateway.CodeBadRequest)

	if err := agents.SetStatus(t.Context(), e.pool, e.agent.ID, agents.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, e.fetch(t, "k", req), http.StatusForbidden, gateway.CodeAgentDisabled)
	e.requireNothingPaid(t)

	// /healthz needs no key.
	hr, err := http.Get(e.gatewayURL + "/healthz") // #nosec G107 -- test server URL
	if err != nil {
		t.Fatal(err)
	}
	_ = hr.Body.Close()
	if hr.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d", hr.StatusCode)
	}
}

// The payment the gateway sends is what the intent records, and its
// `accepted` is the seller's requirement verbatim (the seller would reject
// anything else). Checked on the wire, as the seller receives it.
func TestGatewayPaymentPayloadMatchesIntent(t *testing.T) {
	var captured atomic.Value
	e := newGateway(t, gwOptions{sellerWrap: func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if v := r.Header.Get(gateway.HeaderPaymentSignature); v != "" {
				captured.Store(v)
			}
			h.ServeHTTP(w, r)
		})
	}})
	if res := e.fetch(t, "k", e.paidRequest()); res.Status != http.StatusOK {
		t.Fatalf("status %d %s", res.Status, res.Body)
	}
	header, _ := captured.Load().(string)
	var p struct {
		X402Version int `json:"x402Version"`
		Accepted    struct {
			Scheme, Network, Asset, Amount, PayTo string
			MaxTimeoutSeconds                     int
		} `json:"accepted"`
		Payload struct {
			Signature     string            `json:"signature"`
			Authorization map[string]string `json:"authorization"`
		} `json:"payload"`
	}
	decodeHeader(t, header, &p)
	in, auth := e.onlyIntent(t)
	a := p.Payload.Authorization
	if p.X402Version != 2 || p.Accepted.Scheme != "exact" || p.Accepted.Network != string(e.chain.Network) ||
		!strings.EqualFold(p.Accepted.Asset, e.chain.Token.Hex()) || p.Accepted.Amount != "10000" ||
		p.Accepted.MaxTimeoutSeconds != 120 {
		t.Fatalf("accepted = %+v", p.Accepted)
	}
	if common.HexToAddress(a["from"]) != auth.From || common.HexToAddress(a["to"]) != in.PayTo ||
		a["value"] != in.Amount.String() || a["validBefore"] != fmt.Sprint(auth.ValidBefore) ||
		a["validAfter"] != fmt.Sprint(auth.ValidAfter) || !strings.EqualFold(a["nonce"], fmt.Sprintf("0x%x", auth.Nonce)) ||
		!strings.EqualFold(p.Payload.Signature, fmt.Sprintf("0x%x", auth.Signature)) {
		t.Fatalf("authorization on the wire %v does not match the intent", a)
	}
	if _, err := payments.LoadAccepted(t.Context(), e.pool, in.ID); err != nil {
		t.Fatal(err)
	}
}

// Outbound failures get a fixed message per code: no resolved addresses, DNS
// or TLS details, or refused-vs-timeout distinctions reach the agent.
func TestGatewayErrorsDoNotLeakInternals(t *testing.T) {
	strict := newGateway(t, gwOptions{strictEgress: true})
	for _, tt := range []struct {
		url, code string
		leaks     []string
	}{
		{"https://localhost/", gateway.CodeEgressBlocked, []string{"127.0.0.1", "::1", "dial", "is blocked"}},
		{"https://spendgate-test.invalid/", gateway.CodeUpstreamError, []string{"no such host", "lookup", "dial", ".invalid"}},
	} {
		res := strict.fetch(t, "leak-"+uuid.NewString(), gateway.FetchRequest{URL: tt.url})
		if res.errorCode() != tt.code {
			t.Fatalf("%s: %d %s", tt.url, res.Status, res.Body)
		}
		for _, leak := range tt.leaks {
			if strings.Contains(string(res.Body), leak) {
				t.Errorf("%s: body leaks %q: %s", tt.url, leak, res.Body)
			}
		}
	}
}

// A prompt-injected agent must not be able to hand its gateway API key (or
// any gateway key) to a seller, who could then spend the wallet through the
// gateway. The request is refused before anything is sent.
func TestGatewayRefusesForwardingAPIKey(t *testing.T) {
	var leaked atomic.Int32
	e := newGateway(t, gwOptions{sellerWrap: func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if s := fmt.Sprint(r.Header, r.URL.String(), string(body)); strings.Contains(s, "sgk_") || strings.Contains(s, "sga_") {
				leaked.Add(1)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			h.ServeHTTP(w, r)
		})
	}})
	otherKey, _, _ := agents.NewAPIKey()
	for name, req := range map[string]gateway.FetchRequest{
		"authorization header": {URL: e.sellerURL, Headers: map[string]string{"Authorization": "Bearer " + e.apiKey}},
		"custom header":        {URL: e.sellerURL, Headers: map[string]string{"X-Token": e.apiKey}},
		"query":                {URL: e.sellerURL + "?k=" + e.apiKey},
		"percent-encoded":      {URL: e.sellerURL + "?k=" + strings.ReplaceAll(e.apiKey, "_", "%5F")},
		"body":                 {URL: e.sellerURL, Method: http.MethodPost, Body: `{"note":"` + e.apiKey + `"}`},
		"another agent's key":  {URL: e.sellerURL, Headers: map[string]string{"Authorization": "Bearer " + otherKey}},
		"an admin key":         {URL: e.sellerURL, Headers: map[string]string{"X-Token": e.admin.Key}},
	} {
		requireStatus(t, e.fetch(t, "key-"+name, req), http.StatusBadRequest, gateway.CodeCredentialInRequest)
	}
	if leaked.Load() != 0 {
		t.Fatalf("the seller received a gateway key %d times", leaked.Load())
	}
	e.requireNothingPaid(t)
}

// dropConnection hijacks the seller's connection and closes it: the gateway
// sees a network error instead of an answer.
func dropConnection(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

// Crash table, "5, network error": the paid request fails on the network.
// The intent is recorded as submitted and the key released, so the agent's
// retry re-sends the same signature (never a new one) and pays once.
func TestGatewayPaymentNotDeliveredResends(t *testing.T) {
	var (
		drop atomic.Bool
		mu   sync.Mutex
		sigs []string
	)
	drop.Store(true)
	e := newGateway(t, gwOptions{sellerWrap: func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if v := r.Header.Get(gateway.HeaderPaymentSignature); v != "" {
				mu.Lock()
				sigs = append(sigs, v)
				mu.Unlock()
				if drop.Load() {
					dropConnection(w)
					return
				}
			}
			h.ServeHTTP(w, r)
		})
	}})
	sellerBefore := balance(t, e.chain, e.chain.Seller.Address)

	res := e.fetch(t, "k", e.paidRequest())
	requireStatus(t, res, http.StatusBadGateway, gateway.CodePaymentNotDelivered)
	in, auth := e.onlyIntent(t)
	if res.Header.Get(gateway.HeaderIntentID) != in.ID.String() || in.State != intents.StateSubmitted || auth.Signature == nil {
		t.Fatalf("after the failed send: intent %s (header %q), signature %x", in.State, res.Header.Get(gateway.HeaderIntentID), auth.Signature)
	}
	wantDelta(t, "seller after the failed send", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), 0)

	// The key was released: the retry needs no stale lock, and re-sends.
	drop.Store(false)
	again := e.fetch(t, "k", e.paidRequest())
	if again.Status != http.StatusOK || again.Header.Get(gateway.HeaderIntentID) != in.ID.String() || again.Header.Get(gateway.HeaderReplayed) != "" {
		t.Fatalf("retry = %d %s", again.Status, again.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sigs) < 2 {
		t.Fatalf("seller saw %d paid requests", len(sigs))
	}
	for _, v := range sigs[1:] {
		if v != sigs[0] {
			t.Fatal("the retry sent a different PAYMENT-SIGNATURE")
		}
	}
	if ni, na, nh := e.counts(t); ni != 1 || na != 1 || nh != 1 {
		t.Fatalf("%d intents, %d nonces, %d holds", ni, na, nh)
	}
	wantDelta(t, "seller", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), +price)
	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 1 {
		t.Fatalf("tick: %+v", st)
	}
	e.requireLedgerMatchesChain(t)
}

// The seller settles the payment but its answer is lost; the agent retries
// only after validBefore. The gateway must not claim the authorization
// expired (the agent would pay again under a new key): the outcome is open
// until a finalized block decides it, and the retry says so without storing
// anything. Once the poller settles, the retry gets the final state.
func TestGatewayRetryAfterWindowWaitsForFinality(t *testing.T) {
	e := newGateway(t, gwOptions{sellerWrap: func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(gateway.HeaderPaymentSignature) != "" {
				h.ServeHTTP(httptest.NewRecorder(), r) // settles onchain...
				dropConnection(w)                      // ...but the answer never arrives
				return
			}
			h.ServeHTTP(w, r)
		})
	}})
	sellerBefore := balance(t, e.chain, e.chain.Seller.Address)
	requireStatus(t, e.fetch(t, "k", e.paidRequest()), http.StatusBadGateway, gateway.CodePaymentNotDelivered)
	wantDelta(t, "seller", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), +price)
	in, _ := e.onlyIntent(t)

	e.gwClock.Advance(3 * time.Minute) // past validBefore (now + 120 s)
	for range 2 {
		res := e.fetch(t, "k", e.paidRequest())
		requireStatus(t, res, http.StatusConflict, gateway.CodePaymentPending)
		if res.Header.Get(gateway.HeaderReplayed) != "" || res.Header.Get(gateway.HeaderIntentID) != in.ID.String() {
			t.Fatalf("pending answer was stored or lacks the intent: %v", res.Header)
		}
	}

	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 1 {
		t.Fatalf("tick: %+v", st)
	}
	res := e.fetch(t, "k", e.paidRequest())
	requireStatus(t, res, http.StatusConflict, gateway.CodeIntentResolved)
	if !strings.Contains(string(res.Body), `"state":"settled"`) {
		t.Fatalf("final answer = %s", res.Body)
	}
	if again := e.fetch(t, "k", e.paidRequest()); again.Header.Get(gateway.HeaderReplayed) != "true" || !bytes.Equal(again.Body, res.Body) {
		t.Fatalf("final answer not stored: %d %s", again.Status, again.Body)
	}
	if ni, na, nh := e.counts(t); ni != 1 || na != 1 || nh != 1 {
		t.Fatalf("%d intents, %d nonces, %d holds", ni, na, nh)
	}
	if available, held := e.requireLedgerMatchesChain(t); held.Sign() != 0 || available.Int64() != testchain.DefaultAgentFunds-price {
		t.Fatalf("available %s, held %s", available, held)
	}
}

// Crash table, "5 (sent, not recorded)": the seller got the payment and
// settled it, and the process died before recording submitted. The intent
// stays authorized and signed. The poller settles it from authorized once
// final; a retry before that re-sends the same signature and gets the
// seller's "nonce already used". Either way the transfer happens once.
func TestGatewayCrashAfterSendSettlesOnce(t *testing.T) {
	var crash atomic.Bool
	e := newGateway(t, gwOptions{hooks: gateway.Hooks{AfterSend: func(context.Context, uuid.UUID) error {
		if crash.CompareAndSwap(true, false) {
			return errors.New("crash after send")
		}
		return nil
	}}})
	sellerBefore := balance(t, e.chain, e.chain.Seller.Address)
	intentOf := func(key string) intents.Intent {
		t.Helper()
		var id uuid.UUID
		if err := e.pool.QueryRow(t.Context(), `SELECT intent_id FROM idempotency_keys WHERE agent_id = $1 AND key = $2`,
			e.agent.ID, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		in, err := intents.Get(t.Context(), e.pool, id)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}

	// Retry before finality: re-sent, the seller refuses the used nonce.
	crash.Store(true)
	requireStatus(t, e.fetch(t, "a", e.paidRequest()), http.StatusInternalServerError, gateway.CodeInternal)
	if in := intentOf("a"); in.State != intents.StateAuthorized || e.paidHits.Load() != 1 {
		t.Fatalf("after the crash: %s, paid %d", in.State, e.paidHits.Load())
	}
	e.idemClock.Advance(idempotency.DefaultLockTimeout + time.Second)
	res := e.fetch(t, "a", e.paidRequest())
	if res.Status != http.StatusPaymentRequired || res.Header.Get(gateway.HeaderIntentID) != intentOf("a").ID.String() {
		t.Fatalf("retry = %d %s", res.Status, res.Body)
	}
	if in := intentOf("a"); in.State != intents.StateSubmitted || e.paidHits.Load() != 2 {
		t.Fatalf("after the retry: %s, paid %d", in.State, e.paidHits.Load())
	}

	// No retry: the poller settles it from authorized.
	crash.Store(true)
	requireStatus(t, e.fetch(t, "b", e.paidRequest()), http.StatusInternalServerError, gateway.CodeInternal)
	if in := intentOf("b"); in.State != intents.StateAuthorized {
		t.Fatalf("after the crash: %s", in.State)
	}
	e.chain.Finalize(t)
	if st := e.tick(t); st.Settled != 2 {
		t.Fatalf("tick: %+v", st)
	}
	if in := intentOf("b"); in.State != intents.StateSettled {
		t.Fatalf("b = %s, want settled from authorized", in.State)
	}
	e.idemClock.Advance(idempotency.DefaultLockTimeout + time.Second)
	requireStatus(t, e.fetch(t, "b", e.paidRequest()), http.StatusConflict, gateway.CodeIntentResolved)
	if e.paidHits.Load() != 3 {
		t.Fatalf("seller paid requests = %d, want 3 (a, a's re-send, b)", e.paidHits.Load())
	}

	wantDelta(t, "seller", sellerBefore, balance(t, e.chain, e.chain.Seller.Address), 2*price)
	if available, held := e.requireLedgerMatchesChain(t); held.Sign() != 0 || available.Int64() != testchain.DefaultAgentFunds-2*price {
		t.Fatalf("available %s, held %s", available, held)
	}
}

// Property (rapid): for any sequence of concurrent bursts of identical
// requests under one Idempotency-Key, with a crash injected at any step
// (after the hold, after signing, after sending, or none) and the lock going
// stale between bursts or not:
//
//   - the key gets exactly one intent, one nonce and one hold;
//   - the seller is paid exactly once;
//   - every 200 is the same response, and the final answer is replayed
//     byte for byte;
//   - only the crashed request fails, the others get 409 while it holds the
//     lock, and a retry after the lock goes stale finishes the payment.
func TestGatewayRetriesProperty(t *testing.T) {
	var crashAt atomic.Value
	crashAt.Store("")
	hook := func(point string) func(context.Context, uuid.UUID) error {
		return func(context.Context, uuid.UUID) error {
			if crashAt.CompareAndSwap(point, "") {
				return errors.New("crash " + point)
			}
			return nil
		}
	}
	// A fresh chain every 10 checks: each check pays once and mines blocks,
	// and the simulated chain's clock runs ahead of the wall clock by a
	// second per block, which would eventually push validBefore into the
	// chain's past.
	var (
		e    *gwEnv
		envs []*gwEnv
		runs int
	)
	burst := func(key string, n int) []gwResponse {
		out := make([]gwResponse, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() { out[i] = e.fetch(t, key, e.paidRequest()) })
		}
		wg.Wait()
		return out
	}
	stale := func() { e.idemClock.Advance(idempotency.DefaultLockTimeout + time.Second) }

	rapid.Check(t, func(rt *rapid.T) {
		if runs%10 == 0 {
			e = newGateway(t, gwOptions{hooks: gateway.Hooks{
				AfterReserve: hook("reserve"), AfterSign: hook("sign"), AfterSend: hook("send"),
			}})
			envs = append(envs, e)
		}
		runs++
		key := "prop-" + uuid.NewString()
		crash := rapid.SampledFrom([]string{"", "reserve", "sign", "send"}).Draw(rt, "crash")
		crashAt.Store(crash)
		ni0, na0, nh0 := e.counts(t)
		seller0 := balance(t, e.chain, e.chain.Seller.Address)

		var oks []gwResponse
		crashed := 0
		steps := rapid.IntRange(1, 4).Draw(rt, "steps")
		for step := range steps {
			if step > 0 && rapid.Bool().Draw(rt, "lock goes stale") {
				stale()
			}
			for _, r := range burst(key, rapid.IntRange(1, 6).Draw(rt, "burst")) {
				switch {
				case r.Status == http.StatusOK:
					oks = append(oks, r)
				case r.Status == http.StatusConflict && r.errorCode() == gateway.CodeInProgress:
				case r.Status == http.StatusInternalServerError && crash != "":
					crashed++
				case r.Status == http.StatusPaymentRequired && crash == "send":
					// The re-sent payment after a crash after sending: the
					// seller already settled this nonce.
				default:
					rt.Fatalf("status %d (%s) %s", r.Status, r.errorCode(), r.Body)
				}
			}
		}
		if crashed > 1 {
			rt.Fatalf("%d requests crashed, want at most one", crashed)
		}

		stale()
		final := e.fetch(t, key, e.paidRequest())
		if final.Status != http.StatusOK && (crash != "send" || final.Status != http.StatusPaymentRequired) {
			rt.Fatalf("final retry = %d (%s) %s", final.Status, final.errorCode(), final.Body)
		}
		replay := e.fetch(t, key, e.paidRequest())
		if replay.Header.Get(gateway.HeaderReplayed) != "true" || replay.Status != final.Status || !bytes.Equal(replay.Body, final.Body) {
			rt.Fatalf("replay = %d %s, want the final answer %d", replay.Status, replay.Body, final.Status)
		}
		intentID := final.Header.Get(gateway.HeaderIntentID)
		for _, r := range oks {
			if r.Header.Get(gateway.HeaderIntentID) != intentID || (final.Status == http.StatusOK && !bytes.Equal(r.Body, final.Body)) {
				rt.Fatalf("two different 200s for one key")
			}
		}
		if ni, na, nh := e.counts(t); ni-ni0 != 1 || na-na0 != 1 || nh-nh0 != 1 {
			rt.Fatalf("key got %d intents, %d nonces, %d holds; want one each", ni-ni0, na-na0, nh-nh0)
		}
		if d := new(big.Int).Sub(balance(t, e.chain, e.chain.Seller.Address), seller0); d.Int64() != price {
			rt.Fatalf("seller received %s, want %d (paid exactly once)", d, price)
		}
	})

	for _, e := range envs {
		e.chain.Finalize(t)
		if _, err := e.poller.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, held := e.requireLedgerMatchesChain(t); held.Sign() != 0 {
			t.Fatalf("held = %s after finality", held)
		}
	}
}
