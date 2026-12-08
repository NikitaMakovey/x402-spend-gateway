package intents_test

import (
	"context"
	"errors"
	"math/big"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

func newIntent(t *testing.T, pool *pgxpool.Pool) intents.Intent {
	t.Helper()
	agent := pgtest.NewAgent(t, pool)
	in, err := intents.Create(context.Background(), pool, intents.New{
		AgentID:     agent.ID,
		ResourceURL: "https://seller.example/paid",
		Origin:      "https://seller.example",
		Scheme:      "exact",
		Network:     "eip155:80002",
		Asset:       common.HexToAddress("0x41e94eb019c0762f9bfcf9fb1e58725bfb0e7582"),
		PayTo:       pgtest.RandomAddress(),
		Amount:      big.NewInt(10000),
	})
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// pathTo returns a shortest sequence of allowed edges from created to s.
func pathTo(s intents.State) []intents.Edge {
	prev := map[intents.State]intents.Edge{}
	seen := map[intents.State]bool{intents.StateCreated: true}
	queue := []intents.State{intents.StateCreated}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range intents.Edges() {
			if e.From == cur && !seen[e.To] {
				seen[e.To] = true
				prev[e.To] = e
				queue = append(queue, e.To)
			}
		}
	}
	var path []intents.Edge
	for cur := s; cur != intents.StateCreated; cur = prev[cur].From {
		path = append([]intents.Edge{prev[cur]}, path...)
	}
	return path
}

func driveTo(t *testing.T, q store.DBTX, id uuid.UUID, s intents.State) {
	t.Helper()
	for _, e := range pathTo(s) {
		if err := intents.Transition(context.Background(), q, id, e.From, e.To); err != nil {
			t.Fatalf("%s -> %s: %v", e.From, e.To, err)
		}
	}
}

func TestCreateAndGet(t *testing.T) {
	pool := pgtest.Pool(t)
	in := newIntent(t, pool)
	if in.State != intents.StateCreated || in.Amount.Cmp(big.NewInt(10000)) != 0 || in.TxHash != nil {
		t.Fatalf("created intent = %+v", in)
	}
	got, err := intents.Get(context.Background(), pool, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PayTo != in.PayTo || got.Asset != in.Asset || got.Amount.Cmp(in.Amount) != 0 || got.AgentID != in.AgentID {
		t.Fatalf("Get = %+v, want %+v", got, in)
	}
	if _, err := intents.Get(context.Background(), pool, uuid.New()); !errors.Is(err, intents.ErrNotFound) {
		t.Fatalf("Get(unknown) err = %v", err)
	}
}

// TestTransitionTableMatchesDatabase: the Go table and the one the trigger
// uses are the same.
func TestTransitionTableMatchesDatabase(t *testing.T) {
	pool := pgtest.Pool(t)
	rows, err := pool.Query(context.Background(),
		`SELECT from_state, to_state FROM payment_intent_transitions ORDER BY from_state, to_state`)
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (intents.Edge, error) {
		var e intents.Edge
		err := r.Scan(&e.From, &e.To)
		return e, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(db, intents.Edges()) {
		t.Fatalf("database transitions =\n%v\nGo transitions =\n%v", db, intents.Edges())
	}
}

// TestDatabaseEnforcesStateMachine bypasses the Go API and updates the state
// column directly for every (from, to) pair: the trigger must accept exactly
// the allowed transitions.
func TestDatabaseEnforcesStateMachine(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	for _, from := range intents.States {
		for _, to := range intents.States {
			if from == to {
				continue
			}
			in := newIntent(t, pool)
			driveTo(t, pool, in.ID, from)
			_, err := pool.Exec(ctx, `UPDATE payment_intents SET state = $2 WHERE id = $1`, in.ID, to)
			allowed := intents.CanTransition(from, to)
			if from == intents.StateApprovalRequired && to == intents.StateAuthorized {
				// Allowed by the state machine, but only through an approved
				// mandate used in the same transaction (00005).
				if !store.IsConstraint(err, store.CodeCheckViolation, "payment_intents_mandate") {
					t.Errorf("%s -> %s without a mandate: err = %v, want payment_intents_mandate", from, to, err)
				}
				continue
			}
			if allowed && err != nil {
				t.Errorf("%s -> %s rejected: %v", from, to, err)
			}
			if !allowed && !store.IsConstraint(err, store.CodeCheckViolation, "payment_intents_transition") {
				t.Errorf("%s -> %s: err = %v, want transition violation", from, to, err)
			}
		}
	}
}

func TestTransitionCompareAndSet(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	in := newIntent(t, pool)

	if err := intents.Transition(ctx, pool, in.ID, intents.StateCreated, intents.StateSettled); !errors.Is(err, intents.ErrInvalidTransition) {
		t.Fatalf("created -> settled err = %v, want ErrInvalidTransition", err)
	}
	if err := intents.Transition(ctx, pool, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
		t.Fatal(err)
	}
	// Stale expectation: someone else already moved it.
	err := intents.Transition(ctx, pool, in.ID, intents.StateCreated, intents.StateAuthorized)
	var conflict *intents.StateConflictError
	if !errors.As(err, &conflict) || !errors.Is(err, intents.ErrStateConflict) {
		t.Fatalf("stale transition err = %v, want *StateConflictError", err)
	}
	if conflict.Actual != intents.StateAuthorized || conflict.Expected != intents.StateCreated {
		t.Fatalf("conflict = %+v", conflict)
	}
	if err := intents.Transition(ctx, pool, uuid.New(), intents.StateCreated, intents.StateAuthorized); !errors.Is(err, intents.ErrNotFound) {
		t.Fatalf("unknown intent err = %v, want ErrNotFound", err)
	}

	hash := common.HexToHash("0xabc")
	if err := intents.Transition(ctx, pool, in.ID, intents.StateAuthorized, intents.StateSubmitted); err != nil {
		t.Fatal(err)
	}
	if err := intents.Transition(ctx, pool, in.ID, intents.StateSubmitted, intents.StateSettled, intents.WithTxHash(hash)); err != nil {
		t.Fatal(err)
	}
	got, err := intents.Get(ctx, pool, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != intents.StateSettled || got.TxHash == nil || *got.TxHash != hash || got.UpdatedAt.Before(got.CreatedAt) {
		t.Fatalf("settled intent = %+v", got)
	}
}

// TestConcurrentTransition: of many workers racing the same transition,
// exactly one wins (I7).
func TestConcurrentTransition(t *testing.T) {
	pool := pgtest.Pool(t)
	in := newIntent(t, pool)
	driveTo(t, pool, in.ID, intents.StateSubmitted)

	const workers = 16
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		wins      int
		conflicts int
	)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			to := intents.StateSettled
			if i%2 == 1 {
				to = intents.StateVoided
			}
			err := intents.Transition(context.Background(), pool, in.ID, intents.StateSubmitted, to)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, intents.ErrStateConflict):
				conflicts++
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if wins != 1 || conflicts != workers-1 {
		t.Fatalf("wins = %d, conflicts = %d", wins, conflicts)
	}
}

func TestIntentGuards(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	in := newIntent(t, pool)

	for name, sql := range map[string]string{
		"amount":  `UPDATE payment_intents SET amount = amount + 1 WHERE id = $1`,
		"pay_to":  `UPDATE payment_intents SET pay_to = '\x0000000000000000000000000000000000000001' WHERE id = $1`,
		"network": `UPDATE payment_intents SET network = 'eip155:137' WHERE id = $1`,
		"delete":  `DELETE FROM payment_intents WHERE id = $1`,
	} {
		if _, err := pool.Exec(ctx, sql, in.ID); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
			t.Errorf("%s: err = %v, want insufficient_privilege", name, err)
		}
	}

	h1, h2 := common.HexToHash("0x01"), common.HexToHash("0x02")
	if _, err := pool.Exec(ctx, `UPDATE payment_intents SET tx_hash = $2 WHERE id = $1`, in.ID, h1.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payment_intents SET tx_hash = $2 WHERE id = $1`, in.ID, h2.Bytes()); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
		t.Errorf("overwrite tx_hash: err = %v", err)
	}

	// Intents start in created.
	_, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (agent_id, resource_url, origin, scheme, network, asset, pay_to, amount, state)
		SELECT agent_id, resource_url, origin, scheme, network, asset, pay_to, amount, 'authorized'
		FROM payment_intents WHERE id = $1`, in.ID)
	if !store.IsConstraint(err, store.CodeCheckViolation, "payment_intents_transition") {
		t.Errorf("insert authorized: err = %v", err)
	}
}

func authFor(in intents.Intent, from common.Address, nonce [32]byte) intents.Authorization {
	now := time.Now().Unix()
	return intents.Authorization{IntentID: in.ID, From: from, Nonce: nonce, ValidAfter: now - 600, ValidBefore: now + 120}
}

func recordAuth(ctx context.Context, pool *pgxpool.Pool, a intents.Authorization) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return intents.RecordAuthorization(ctx, tx, a) })
}

// TestNonceUnique: (from, nonce) is never recorded twice (I4).
func TestNonceUnique(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	from := pgtest.RandomAddress()
	nonce, err := intents.NewNonce()
	if err != nil {
		t.Fatal(err)
	}

	first := newIntent(t, pool)
	if err := recordAuth(ctx, pool, authFor(first, from, nonce)); err != nil {
		t.Fatal(err)
	}
	if err := recordAuth(ctx, pool, authFor(newIntent(t, pool), from, nonce)); !errors.Is(err, intents.ErrNonceReused) {
		t.Fatalf("same (from, nonce) err = %v, want ErrNonceReused", err)
	}
	if err := recordAuth(ctx, pool, authFor(newIntent(t, pool), pgtest.RandomAddress(), nonce)); err != nil {
		t.Fatalf("same nonce, other payer: %v", err)
	}
	other, _ := intents.NewNonce()
	if err := recordAuth(ctx, pool, authFor(first, from, other)); !errors.Is(err, intents.ErrAuthorizationExists) {
		t.Fatalf("second authorization for an intent err = %v, want ErrAuthorizationExists", err)
	}

	bad := authFor(newIntent(t, pool), from, other)
	bad.ValidBefore = bad.ValidAfter
	if err := recordAuth(ctx, pool, bad); !store.IsConstraint(err, store.CodeCheckViolation, "authorizations_window") {
		t.Fatalf("empty window err = %v", err)
	}

	got, err := intents.GetAuthorization(ctx, pool, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.From != from || got.Nonce != nonce || got.Signature != nil || got.SignedAt != nil {
		t.Fatalf("authorization = %+v", got)
	}
}

// reserved is what payments.Reserve leaves: an authorized intent with a
// ledger hold and an unsigned authorization.
func reserved(t *testing.T, pool *pgxpool.Pool) intents.Intent {
	t.Helper()
	ctx := context.Background()
	in := newIntent(t, pool)
	agent, err := agents.Get(ctx, pool, in.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	asset := ledger.Asset{Network: in.Network, Token: in.Asset}
	nonce, _ := intents.NewNonce()
	err = store.InTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := ledger.Fund(ctx, tx, ledger.FundRequest{
			Wallet: agent.Wallet, Asset: asset, Amount: in.Amount, ExternalRef: "fund:" + uuid.NewString(),
		}); err != nil {
			return err
		}
		if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
			return err
		}
		if _, err := ledger.Hold(ctx, tx, ledger.HoldRequest{
			IntentID: in.ID, AgentID: agent.ID, Wallet: agent.Wallet, Asset: asset, Amount: in.Amount,
		}); err != nil {
			return err
		}
		return intents.RecordAuthorization(ctx, tx, authFor(in, agent.Wallet, nonce))
	})
	if err != nil {
		t.Fatal(err)
	}
	in.State = intents.StateAuthorized
	return in
}

func TestAttachSignature(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	in := reserved(t, pool)
	sig := []byte{1, 2, 3}
	if err := intents.AttachSignature(ctx, pool, in.ID, sig); err != nil {
		t.Fatal(err)
	}
	if err := intents.AttachSignature(ctx, pool, in.ID, sig); err != nil {
		t.Fatalf("same signature again: %v", err)
	}
	if err := intents.AttachSignature(ctx, pool, in.ID, []byte{9}); !errors.Is(err, intents.ErrAlreadySigned) {
		t.Fatalf("different signature err = %v, want ErrAlreadySigned", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE authorizations SET nonce = $2 WHERE intent_id = $1`, in.ID, make([]byte, 32)); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
		t.Fatalf("change nonce err = %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM authorizations WHERE intent_id = $1`, in.ID); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
		t.Fatalf("delete err = %v", err)
	}
	got, err := intents.GetAuthorization(ctx, pool, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Signature) != string(sig) || got.SignedAt == nil {
		t.Fatalf("authorization = %+v", got)
	}
	if err := intents.AttachSignature(ctx, pool, uuid.New(), sig); !errors.Is(err, intents.ErrNotFound) {
		t.Fatalf("unknown intent err = %v", err)
	}
}

// TestSignatureNeedsAuthorizedHold: I3 in the database. A signature can only
// be attached to an authorized intent that has a ledger hold, whether through
// AttachSignature or raw SQL, and an authorization cannot be inserted signed.
func TestSignatureNeedsAuthorizedHold(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	sig := []byte{9}
	signable := func(err error) bool {
		return store.IsConstraint(err, store.CodeCheckViolation, "authorizations_signable")
	}

	// Authorized, nonce recorded, but no hold.
	noHold := newIntent(t, pool)
	driveTo(t, pool, noHold.ID, intents.StateAuthorized)
	nonce, _ := intents.NewNonce()
	if err := recordAuth(ctx, pool, authFor(noHold, pgtest.RandomAddress(), nonce)); err != nil {
		t.Fatal(err)
	}
	if err := intents.AttachSignature(ctx, pool, noHold.ID, sig); !errors.Is(err, intents.ErrNotSignable) {
		t.Fatalf("attach without a hold: %v, want ErrNotSignable", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE authorizations SET signature = $2, signed_at = now() WHERE intent_id = $1`,
		noHold.ID, sig); !signable(err) {
		t.Fatalf("raw sign without a hold: %v", err)
	}

	// A hold, but the intent was voided (the hold returned to the wallet).
	voided := reserved(t, pool)
	if err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := ledger.Void(ctx, tx, voided.ID, ""); err != nil {
			return err
		}
		return intents.Transition(ctx, tx, voided.ID, intents.StateAuthorized, intents.StateVoided)
	}); err != nil {
		t.Fatal(err)
	}
	if err := intents.AttachSignature(ctx, pool, voided.ID, sig); !errors.Is(err, intents.ErrNotSignable) {
		t.Fatalf("attach to a voided intent: %v, want ErrNotSignable", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE authorizations SET signature = $2, signed_at = now() WHERE intent_id = $1`,
		voided.ID, sig); !signable(err) {
		t.Fatalf("raw sign of a voided intent: %v", err)
	}

	// Inserted already signed, bypassing the reservation.
	bare := newIntent(t, pool)
	n2, _ := intents.NewNonce()
	if _, err := pool.Exec(ctx, `
		INSERT INTO authorizations (intent_id, from_addr, nonce, valid_after, valid_before, signature, signed_at)
		VALUES ($1, $2, $3, 0, 2000000000, $4, now())`, bare.ID, pgtest.RandomAddress().Bytes(), n2[:], sig); !signable(err) {
		t.Fatalf("insert signed: %v", err)
	}
	for _, id := range []uuid.UUID{noHold.ID, voided.ID} {
		if a, err := intents.GetAuthorization(ctx, pool, id); err != nil || a.Signature != nil {
			t.Fatalf("authorization of %s = %+v, %v; want unsigned", id, a, err)
		}
	}
}

// TestTransitionTableFrozen: the trigger on payment_intents trusts
// payment_intent_transitions, so nobody may add, change or remove a pair.
// Otherwise voided -> authorized would revive an intent whose hold is gone.
func TestTransitionTableFrozen(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	for _, sql := range []string{
		`INSERT INTO payment_intent_transitions VALUES ('voided', 'authorized')`,
		`UPDATE payment_intent_transitions SET to_state = 'authorized' WHERE from_state = 'cancelling'`,
		`DELETE FROM payment_intent_transitions`,
		`TRUNCATE payment_intent_transitions`,
	} {
		if _, err := pool.Exec(ctx, sql); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
			t.Errorf("%s: err = %v, want insufficient_privilege", sql, err)
		}
	}
}

// TestNoTruncate: truncating authorizations would forget used nonces (I4),
// and the intents and requirements are the history of every payment.
func TestNoTruncate(t *testing.T) {
	pool := pgtest.Pool(t)
	reserved(t, pool)
	for _, sql := range []string{
		`TRUNCATE authorizations`,
		`TRUNCATE intent_requirements`,
		`TRUNCATE payment_intents CASCADE`,
		`TRUNCATE agents CASCADE`,
	} {
		if _, err := pool.Exec(context.Background(), sql); !store.IsConstraint(err, store.CodeInsufficientPrivilege, "") {
			t.Errorf("%s: err = %v, want insufficient_privilege", sql, err)
		}
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM authorizations`).Scan(&n); err != nil || n == 0 {
		t.Fatalf("authorizations left: %d, %v", n, err)
	}
}
