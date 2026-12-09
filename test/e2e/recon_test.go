package e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/indexer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recon"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

// reconEnv is a gateway whose ledger is funded by the indexer (the agent's
// mint at deployment is its deposit), with a reconciler over the same chain.
type reconEnv struct {
	*gwEnv
	ix *indexer.Indexer
	rc *recon.Reconciler
}

func newReconEnv(t *testing.T, o gwOptions) *reconEnv {
	t.Helper()
	o.noFunding = true
	e := newGateway(t, o)
	start := uint64(0)
	r := &reconEnv{
		gwEnv: e,
		ix: &indexer.Indexer{
			DB: e.pool, Primary: indexer.Source{Head: finality.FinalizedTag{Client: e.chain.Client}, Chain: e.chain.Client},
			Network: string(e.chain.Network), Tokens: []common.Address{e.chain.Token}, StartBlock: &start,
			RecordDeposits: true, BatchSettlement: o.batch != nil, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
		rc: &recon.Reconciler{
			DB: e.pool, Network: string(e.chain.Network), Tokens: []common.Address{e.chain.Token}, Chain: e.chain,
			StuckMargin: time.Minute, PostGrace: time.Nanosecond,
		},
	}
	if st := r.index(t); st.Deposits != 1 {
		t.Fatalf("initial index = %+v, want the agent's mint as a deposit", st)
	}
	if v, _ := ledger.Available(t.Context(), e.pool, e.chain.Agent.Address, e.asset); v.Int64() != testchain.DefaultAgentFunds {
		t.Fatalf("available after the indexed deposit = %s", v)
	}
	return r
}

func (r *reconEnv) index(t *testing.T) indexer.Stats {
	t.Helper()
	st, err := r.ix.Tick(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// finalizeAndIndex mines a block, finalizes the head and indexes up to it
// (the cursor always advances).
func (r *reconEnv) finalizeAndIndex(t *testing.T) indexer.Stats {
	t.Helper()
	r.chain.Mine(1)
	r.chain.Finalize(t)
	return r.index(t)
}

func (r *reconEnv) reconcile(t *testing.T, w recon.Window) recon.Report {
	t.Helper()
	rep, err := r.rc.Run(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// requireKinds checks the report has exactly these discrepancy kinds (with
// multiplicity).
func requireKinds(t *testing.T, rep recon.Report, want ...recon.Kind) {
	t.Helper()
	var got []string
	for _, d := range rep.Discrepancies {
		got = append(got, string(d.Kind))
	}
	w := make([]string, len(want))
	for i, k := range want {
		w[i] = string(k)
	}
	sort.Strings(got)
	sort.Strings(w)
	if strings.Join(got, ",") != strings.Join(w, ",") {
		t.Fatalf("discrepancies = %v, want %v\n%+v", got, w, rep.Discrepancies)
	}
	wantStatus := "clean"
	if len(want) > 0 {
		wantStatus = "discrepancies"
	}
	if rep.Status != wantStatus || rep.RunID == 0 {
		t.Fatalf("status %q, run %d", rep.Status, rep.RunID)
	}
}

func neverSettles(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(gateway.HeaderPaymentSignature) != "" {
			http.Error(w, "seller is down", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Real payments through the gateway, indexed and reconciled: clean at every
// stage (paid but not final, final but not yet posted, posted), and the
// indexer links each intent to its onchain transaction.
func TestReconcileGatewayPaymentsClean(t *testing.T) {
	r := newReconEnv(t, gwOptions{})
	requireKinds(t, r.reconcile(t, recon.Window{}))

	for _, key := range []string{"order-1", "order-2"} {
		if res := r.fetch(t, key, r.paidRequest()); res.Status != http.StatusOK {
			t.Fatalf("%s: status %d, body %s", key, res.Status, res.Body)
		}
	}
	// Paid onchain, nothing final yet: the ledger holds both.
	r.index(t)
	requireKinds(t, r.reconcile(t, recon.Window{}))

	// Final and indexed, not posted yet: in transit, still clean.
	st := r.finalizeAndIndex(t)
	if st.Events != 4 { // two AuthorizationUsed + two Transfer
		t.Fatalf("index = %+v", st)
	}
	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep)
	if !rep.BalancesChecked || rep.Checked.Events != 3 || rep.Checked.Wallets == 0 {
		// 2 authorizations + 1 inflow (the mint); outflows with an
		// authorization are part of the authorization check.
		t.Fatalf("checked = %+v, balances %v", rep.Checked, rep.BalancesChecked)
	}

	// Posted: clean, and both posts have their AuthorizationUsed.
	if st := r.tick(t); st.Settled != 2 {
		t.Fatalf("poller = %+v", st)
	}
	rep = r.reconcile(t, recon.Window{})
	requireKinds(t, rep)
	if rep.Checked.Posts != 2 || rep.PendingPosts != 0 {
		t.Fatalf("posts checked %d, pending %d", rep.Checked.Posts, rep.PendingPosts)
	}
	rows, err := r.pool.Query(t.Context(), `
		SELECT i.tx_hash, e.tx_hash FROM payment_intents i
		JOIN authorizations a ON a.intent_id = i.id
		JOIN chain_events e ON e.chain_id = $2 AND e.kind = 'authorization_used' AND e.authorizer = a.from_addr AND e.nonce = a.nonce
		WHERE i.agent_id = $1`, r.agent.ID, r.chain.ChainID.Int64())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		var linked, onchain []byte
		if err := rows.Scan(&linked, &onchain); err != nil {
			t.Fatal(err)
		}
		if common.BytesToHash(linked) != common.BytesToHash(onchain) {
			t.Fatalf("intent tx_hash %x, onchain %x", linked, onchain)
		}
		n++
	}
	rows.Close()
	if n != 2 {
		t.Fatalf("linked intents = %d", n)
	}
	r.requireLedgerMatchesChain(t)
}

// onchain_no_intent: the agent key pays outside the gateway, with an
// EIP-3009 authorization and with a plain transfer. The wallet then holds
// less than the ledger says (wallet_balance_drift).
func TestReconcileOnchainNoIntent(t *testing.T) {
	r := newReconEnv(t, gwOptions{})
	before := r.chain.Head(t).Number.Uint64()
	a := testchain.Authorization{
		From: r.chain.Agent.Address, To: r.chain.Seller.Address, Value: big.NewInt(500),
		ValidBefore: time.Now().Add(time.Hour).Unix(), Nonce: testchain.RandomNonce(t),
	}
	rcpt := r.chain.ExecuteAuthorization(t, a, r.chain.SignAuthorization(t, r.chain.Agent, a))
	r.chain.Transfer(t, r.chain.Agent, r.chain.Seller.Address, 250)
	r.finalizeAndIndex(t)

	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep, recon.KindOnchainNoIntent, recon.KindOnchainNoIntent, recon.KindWalletBalanceDrift)
	for _, d := range rep.Discrepancies {
		switch d.Kind {
		case recon.KindWalletBalanceDrift:
			if d.Details["drift"] != "-750" {
				t.Fatalf("drift = %v", d.Details)
			}
		case recon.KindOnchainNoIntent:
			if !strings.HasPrefix(d.ChainRef, "chain:"+r.chain.ChainID.String()+":0x") {
				t.Fatalf("chain_ref = %q", d.ChainRef)
			}
		}
	}
	if !strings.Contains(rep.Discrepancies[0].ChainRef, strings.ToLower(rcpt.TxHash.Hex())) &&
		!strings.Contains(rep.Discrepancies[1].ChainRef, strings.ToLower(rcpt.TxHash.Hex())) {
		t.Fatalf("no discrepancy references %s: %+v", rcpt.TxHash, rep.Discrepancies)
	}

	// A block range that ends before the injection has no chain-side finding
	// (balances are always compared at the cursor).
	requireKinds(t, r.reconcile(t, recon.Window{ToBlock: &before}), recon.KindWalletBalanceDrift)

	// Stored, and resolvable once.
	var n int
	if err := r.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM recon_discrepancies WHERE run_id = $1 AND resolved_at IS NULL`, rep.RunID).Scan(&n); err != nil || n != 3 {
		t.Fatalf("stored discrepancies = %d, %v", n, err)
	}
	id := rep.Discrepancies[0].ID
	if err := recon.Resolve(t.Context(), r.pool, id); err != nil {
		t.Fatal(err)
	}
	if err := recon.Resolve(t.Context(), r.pool, id); !errors.Is(err, recon.ErrNotFound) {
		t.Fatalf("resolve twice: %v", err)
	}
	if _, err := r.pool.Exec(t.Context(), `UPDATE recon_discrepancies SET details = '{}' WHERE id = $1`, id); err == nil {
		t.Fatal("a discrepancy's details were edited")
	}
}

// posted_not_onchain: a post forged in the database (a writer with database
// access settles an intent whose authorization never executed).
func TestReconcilePostedNotOnchain(t *testing.T) {
	r := newReconEnv(t, gwOptions{sellerWrap: neverSettles})
	if res := r.fetch(t, "k", r.paidRequest()); res.Status != http.StatusServiceUnavailable {
		t.Fatalf("status %d", res.Status)
	}
	in, auth := r.onlyIntent(t)
	if err := store.InTx(t.Context(), r.pool, func(tx pgx.Tx) error {
		if _, err := ledger.Post(t.Context(), tx, ledger.PostRequest{
			IntentID: in.ID, Origin: in.Origin, ExternalRef: payments.SettlementRef(r.chain.ChainID, auth.From, auth.Nonce),
		}); err != nil {
			return err
		}
		return intents.Transition(t.Context(), tx, in.ID, intents.StateSubmitted, intents.StateSettled)
	}); err != nil {
		t.Fatal(err)
	}
	// Judged only once the indexer has moved past the post.
	r.rc.PostGrace = time.Hour
	r.finalizeAndIndex(t)
	if rep := r.reconcile(t, recon.Window{}); !rep.Clean() || rep.PendingPosts != 1 {
		t.Fatalf("within the grace period: %+v", rep)
	}
	r.rc.PostGrace = time.Nanosecond
	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep, recon.KindPostedNotOnchain)
	if d := rep.Discrepancies[0]; d.IntentID == nil || *d.IntentID != in.ID ||
		d.ChainRef != payments.SettlementRef(r.chain.ChainID, auth.From, auth.Nonce) {
		t.Fatalf("discrepancy = %+v", d)
	}
	// A time window that ends before the post does not report it.
	before := in.CreatedAt.Add(-time.Hour)
	requireKinds(t, r.reconcile(t, recon.Window{ToTime: &before}))
}

// stuck_submitted: a signed intent past validBefore + margin that the
// poller has not resolved (it was not running). Once it runs, the run is
// clean again.
func TestReconcileStuckSubmitted(t *testing.T) {
	r := newReconEnv(t, gwOptions{sellerWrap: neverSettles})
	if res := r.fetch(t, "k", r.paidRequest()); res.Status != http.StatusServiceUnavailable {
		t.Fatalf("status %d", res.Status)
	}
	in, auth := r.onlyIntent(t)
	r.finalizeAndIndex(t)
	requireKinds(t, r.reconcile(t, recon.Window{})) // inside the window

	r.chain.AdjustTime(t, time.Duration(auth.ValidBefore-time.Now().Unix())*time.Second+2*time.Minute)
	r.finalizeAndIndex(t)
	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep, recon.KindStuckSubmitted)
	if d := rep.Discrepancies[0]; d.IntentID == nil || *d.IntentID != in.ID || d.Details["state"] != "submitted" {
		t.Fatalf("discrepancy = %+v", d)
	}
	if st := r.tick(t); st.Voided != 1 {
		t.Fatalf("poller = %+v", st)
	}
	requireKinds(t, r.reconcile(t, recon.Window{}))
}

// amount_mismatch: the intent's authorization (same nonce) executes onchain
// for another amount, or to another payee, than the intent says.
func TestReconcileAmountMismatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value int64
		payee func(r *reconEnv) common.Address
		want  string
	}{
		{"amount", price + 1, func(r *reconEnv) common.Address { return r.chain.Seller.Address }, "amount"},
		{"payee", price, func(r *reconEnv) common.Address { return r.chain.Facilitator.Address }, "payee"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReconEnv(t, gwOptions{sellerWrap: neverSettles})
			if res := r.fetch(t, "k", r.paidRequest()); res.Status != http.StatusServiceUnavailable {
				t.Fatalf("status %d", res.Status)
			}
			in, auth := r.onlyIntent(t)
			a := testchain.Authorization{
				From: auth.From, To: tc.payee(r), Value: big.NewInt(tc.value),
				ValidAfter: auth.ValidAfter, ValidBefore: auth.ValidBefore, Nonce: auth.Nonce,
			}
			r.chain.ExecuteAuthorization(t, a, r.chain.SignAuthorization(t, r.chain.Agent, a))
			r.finalizeAndIndex(t)
			rep := r.reconcile(t, recon.Window{})
			requireKinds(t, rep, recon.KindAmountMismatch)
			d := rep.Discrepancies[0]
			if d.IntentID == nil || *d.IntentID != in.ID || d.Details["mismatch"] != tc.want ||
				d.Details["transfer_value"] != fmt.Sprint(tc.value) {
				t.Fatalf("discrepancy = %+v", d)
			}
		})
	}
}

// wallet_balance_drift: a deposit recorded twice (the indexer recorded it,
// and an operator also ran `spendgate fund`).
func TestReconcileWalletBalanceDrift(t *testing.T) {
	r := newReconEnv(t, gwOptions{})
	r.fund(t, 1234)
	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep, recon.KindWalletBalanceDrift)
	d := rep.Discrepancies[0].Details
	if d["drift"] != "-1234" || d["onchain"] != fmt.Sprint(testchain.DefaultAgentFunds) ||
		d["wallet"] != r.chain.Agent.Address.Hex() || d["agent_id"] != r.agent.ID.String() {
		t.Fatalf("details = %v", d)
	}
}

// unrecorded_inflow: tokens arrived in the wallet and the ledger has no
// deposit for them (deposits are recorded manually, or the indexer ran
// without RecordDeposits). The wallet holds more than the ledger says.
func TestReconcileUnrecordedInflow(t *testing.T) {
	r := newReconEnv(t, gwOptions{})
	r.ix.RecordDeposits = false
	mint := r.chain.Mint(t, r.chain.Agent.Address, 777)
	r.finalizeAndIndex(t)
	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep, recon.KindUnrecordedInflow, recon.KindWalletBalanceDrift)
	for _, d := range rep.Discrepancies {
		if d.Kind == recon.KindUnrecordedInflow && d.ChainRef != indexer.EventRef(r.chain.ChainID, mint.TxHash, mint.Logs[0].Index) {
			t.Fatalf("chain_ref = %q", d.ChainRef)
		}
	}
	// Recording the deposit under its chain reference resolves both.
	if err := store.InTx(t.Context(), r.pool, func(tx pgx.Tx) error {
		_, err := ledger.Fund(t.Context(), tx, ledger.FundRequest{
			Wallet: r.chain.Agent.Address, Asset: r.asset, Amount: big.NewInt(777),
			ExternalRef: indexer.EventRef(r.chain.ChainID, mint.TxHash, mint.Logs[0].Index),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	requireKinds(t, r.reconcile(t, recon.Window{}))
}

// ledger_projection_drift: the account balance projection (which holds read
// instead of summing the wallet's history) no longer equals the entries.
// Only a superuser with the triggers disabled can do this; recon must still
// notice. The tampering is undone the same way afterwards.
func TestReconcileLedgerProjectionDrift(t *testing.T) {
	r := newReconEnv(t, gwOptions{})
	requireKinds(t, r.reconcile(t, recon.Window{}))
	tamper := func(delta int64) {
		t.Helper()
		ctx := context.Background() // also from Cleanup, after t.Context is done
		if err := store.InTx(ctx, r.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				UPDATE ledger_account_balances b SET balance = balance + $1
				FROM ledger_accounts a WHERE a.id = b.account_id AND a.code = $2 AND a.network = $3 AND a.asset = $4`,
				delta, ledger.WalletAccount(r.chain.Agent.Address), r.asset.Network, r.asset.Token.Bytes())
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	tamper(5)
	t.Cleanup(func() { tamper(-5) })
	rep := r.reconcile(t, recon.Window{})
	requireKinds(t, rep, recon.KindLedgerProjectionDrift)
	d := rep.Discrepancies[0].Details
	if d["account"] != ledger.WalletAccount(r.chain.Agent.Address) || d["ledger"] != fmt.Sprint(testchain.DefaultAgentFunds) ||
		d["projected"] != fmt.Sprint(testchain.DefaultAgentFunds+5) {
		t.Fatalf("details = %v", d)
	}
}
