package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/examples/seller"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recon"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Batch scenario amounts (the R2 DoD): 1000 vouchers of 0.01 USDC fit one
// 20 USDC deposit.
const (
	batchFunds   = 100_000_000
	batchDeposit = 20_000_000
)

func budgetsReconcile(ctx context.Context, q store.DBTX) ([]budgets.Drift, error) {
	return budgets.Reconcile(ctx, q, uuid.Nil)
}

// --- 1. Budget under a burst -------------------------------------------------

func (s *stack) scenarioBurst(ctx context.Context) error {
	const n, allowed = 100, 5
	a := s.agents["budget"]
	s.u.section(1, 4, fmt.Sprintf("Budget under a burst: %d concurrent paid requests, budget for %d", n, allowed),
		"Invariant I2: spent + held <= limit for every budget, also under concurrency.",
		"Each payment reserves (hold) under the agent's budget row lock before anything is signed.")
	target := s.fastSeller + seller.PaidPath
	before, err := s.usdc.BalanceOf(&bind.CallOpts{Context: ctx}, sellerPayTo)
	if err != nil {
		return err
	}
	s.u.step("agent %q: daily_max %s, per payment %s; firing %d requests at once at %s",
		a.name, usdc(5*price), usdc(price), n, target)

	// An observer reads the budget row while the burst runs.
	var (
		maxSeen  atomic.Int64
		observed atomic.Int64
		stop     = make(chan struct{})
		obsDone  = make(chan struct{})
	)
	go func() {
		defer close(obsDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			sp, he, _, err := s.budget(ctx, a)
			if err == nil {
				observed.Add(1)
				for v := sp + he; ; {
					m := maxSeen.Load()
					if v <= m || maxSeen.CompareAndSwap(m, v) {
						break
					}
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	run := newRun()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		status = map[string]int{}
		go1    = make(chan struct{})
	)
	t0 := time.Now()
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-go1
			r := s.fetch(ctx, a, fmt.Sprintf("burst-%s-%d", run, i), target)
			key := fmt.Sprint(r.status)
			switch {
			case r.err != nil:
				key = "transport error"
			case r.status == http.StatusForbidden:
				var b struct {
					Reason string `json:"reason"`
				}
				_ = json.Unmarshal(r.body, &b)
				key += " " + r.code + " (" + b.Reason + ")"
			case r.status != http.StatusOK:
				key += " " + r.code
			}
			mu.Lock()
			status[key]++
			mu.Unlock()
		}()
	}
	close(go1)
	wg.Wait()
	took := time.Since(t0)
	keys := make([]string, 0, len(status))
	for k := range status {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d x %s", status[k], k))
	}
	s.u.step("%d responses in %s: %s", n, took.Round(time.Millisecond), strings.Join(parts, ", "))
	if status["200"] != allowed || status["403 policy_denied (daily_limit)"] != n-allowed {
		s.u.fail("want %d paid and %d denied by the daily limit", allowed, n-allowed)
	}

	s.u.step("waiting for the %d transfers to be final onchain and posted (finality poller, finalized tag)", allowed)
	if err := waitFor(ctx, 90*time.Second, "the burst's payments to settle", func() (bool, string, error) {
		st, err := s.intentStates(ctx, a)
		return err == nil && st["settled"] == allowed && len(st) == 1, fmt.Sprint(st), err
	}); err != nil {
		return err
	}
	close(stop)
	<-obsDone
	spent, held, limit, err := s.budget(ctx, a)
	if err != nil {
		return err
	}
	after, err := s.usdc.BalanceOf(&bind.CallOpts{Context: ctx}, sellerPayTo)
	if err != nil {
		return err
	}
	if m := maxSeen.Load(); m > limit || spent+held > limit || spent != allowed*price || held != 0 {
		s.u.fail("overspend: max(spent+held) %d, now spent %d + held %d, limit %d", m, spent, held, limit)
	}
	// The budget row itself can never read above its limit (a CHECK
	// constraint refuses it); the proof is the split and the chain below.
	s.u.pass("0 overspend: exactly %d of %d paid, %d denied by the daily limit; spent %s = limit %s, held 0 (%d reads of the budget row during the burst)",
		allowed, n, n-allowed, usdc(spent), usdc(limit), observed.Load())
	expense, err := ledger.Balance(ctx, s.pool, ledger.ExpenseAccount(s.fastSeller), s.asset())
	if err != nil {
		return err
	}
	delta := new(big.Int).Sub(after, before)
	if delta.Int64() != allowed*price || expense.Cmp(delta) != 0 {
		s.u.fail("seller received %s onchain, ledger expense %s", delta, expense)
	}
	s.u.pass("ledger == chain: the seller received %s onchain = expense:{origin} in the ledger", usdc(delta.Int64()))
	books, err := s.booksBalanced(ctx)
	if err != nil {
		s.u.fail("books: %v", err)
	}
	s.u.pass("books balanced: %s", books)
	return nil
}

// --- 2. kill -9 mid-flight ---------------------------------------------------

// crashKillAfter is how many of the scenario's payments must be signed (and
// so in flight to the slow seller) when the gateway is killed; the others
// are still unsigned, which exercises the recovery job too.
const crashKillAfter = 8

func (s *stack) scenarioCrash(ctx context.Context) error {
	const n = 20
	a := s.agents["crash"]
	s.u.section(2, 4, "kill -9 the gateway with payments in flight, restart, retry",
		"Invariants I3/I4/I12: nonce and hold are committed before the signature; a retry with the same",
		"Idempotency-Key resends the same signature; one hold and one post or void per intent; only an",
		"unsigned hold, or a signed one past validBefore and unused onchain, is ever voided.")
	target := s.slowSeller + seller.PaidPath
	run := newRun()
	keyOf := func(i int) string { return fmt.Sprintf("crash-%s-%d", run, i) }

	// The void watcher reads the chain's clock whenever an intent with a
	// signature becomes voided: a void before validBefore leaves a payment
	// any seller holding it could still settle.
	w := s.watchVoids(ctx, a)
	defer w.stop()

	s.u.step("agent %q: %d concurrent paid requests to the slow seller (2 s per paid request)", a.name, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.fetch(ctx, a, keyOf(i), target) // interrupted by the kill
		}()
	}
	var signed int
	if err := waitFor(ctx, 30*time.Second, "payments to be signed and in flight", func() (bool, string, error) {
		err := s.pool.QueryRow(ctx, `
			SELECT count(*) FROM authorizations au JOIN payment_intents i ON i.id = au.intent_id
			WHERE i.agent_id = $1 AND au.signature IS NOT NULL`, a.agent.ID).Scan(&signed)
		return err == nil && signed >= crashKillAfter, fmt.Sprintf("%d signed", signed), err
	}); err != nil {
		return err
	}
	states, err := s.intentStates(ctx, a)
	if err != nil {
		return err
	}
	oldPID := s.gw.pid()
	s.gw.kill()
	s.u.step("kill -9 gateway (pid %d) mid-flight: intents %s; %d signed and waiting on the seller", oldPID, fmtStates(states), signed)
	wg.Wait()
	if err := s.startGatewayProc(ctx); err != nil {
		return err
	}
	s.u.step("gateway restarted (pid %d); the agent retries every request with its Idempotency-Key", s.gw.pid())

	// Retry until each key has a final answer: anything but "still in
	// progress", a transport error or a 5xx.
	final := map[int]fetchResult{}
	deadline := time.Now().Add(2 * time.Minute)
	for len(final) < n && time.Now().Before(deadline) {
		var rwg sync.WaitGroup
		var rmu sync.Mutex
		for i := range n {
			if _, done := final[i]; done {
				continue
			}
			rwg.Add(1)
			go func() {
				defer rwg.Done()
				r := s.fetch(ctx, a, keyOf(i), target)
				if r.err != nil || r.status >= 500 || r.code == gateway.CodeInProgress || r.code == gateway.CodePaymentPending {
					return
				}
				rmu.Lock()
				final[i] = r
				rmu.Unlock()
			}()
		}
		rwg.Wait()
		if len(final) < n {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	answers := map[string]int{}
	for _, r := range final {
		answers[answerKey(r)]++
	}
	s.u.step("final answers for %d/%d keys: %s", len(final), n, fmtCounts(answers))
	if len(final) != n {
		s.u.fail("%d of %d keys still had no final answer after 2 minutes of retries", n-len(final), n)
	}
	s.u.info("a retry resends the stored signature (same nonce); a seller that sees it too close to validBefore")
	s.u.info("answers 402, and the poller voids that intent once a finalized block is past validBefore, unused")

	s.u.step("waiting until every intent is settled or voided (finality poller, recovery job)")
	if err := waitFor(ctx, 2*time.Minute, "every intent to be resolved", func() (bool, string, error) {
		st, err := s.intentStates(ctx, a)
		return err == nil && openStates(st) == 0, fmt.Sprint(st), err
	}); err != nil {
		return err
	}
	if states, err = s.intentStates(ctx, a); err != nil {
		return err
	}

	// One intent per key, one hold and one resolution per intent, one
	// authorization (nonce) per intent.
	var intentsN, keysWithIntent, distinctIntents, holds, auths, distinctNonces, sigs, badIntents int
	q := func(sql string, dst *int) {
		if err == nil {
			err = s.pool.QueryRow(ctx, sql, a.agent.ID).Scan(dst)
		}
	}
	q(`SELECT count(*) FROM payment_intents WHERE agent_id = $1`, &intentsN)
	q(`SELECT count(*) FROM idempotency_keys WHERE agent_id = $1 AND intent_id IS NOT NULL`, &keysWithIntent)
	q(`SELECT count(DISTINCT intent_id) FROM idempotency_keys WHERE agent_id = $1`, &distinctIntents)
	q(`SELECT count(*) FROM ledger_transactions t JOIN payment_intents i ON i.id = t.intent_id WHERE i.agent_id = $1 AND t.kind = 'hold'`, &holds)
	q(`SELECT count(*) FROM authorizations au JOIN payment_intents i ON i.id = au.intent_id WHERE i.agent_id = $1`, &auths)
	q(`SELECT count(DISTINCT (au.from_addr, au.nonce)) FROM authorizations au JOIN payment_intents i ON i.id = au.intent_id WHERE i.agent_id = $1`, &distinctNonces)
	q(`SELECT count(*) FROM authorizations au JOIN payment_intents i ON i.id = au.intent_id WHERE i.agent_id = $1 AND au.signature IS NOT NULL`, &sigs)
	// Per intent: exactly one hold, exactly one resolution, and it matches
	// the state (settled <=> post, voided <=> void); no other end state.
	q(`SELECT count(*) FROM payment_intents i
		WHERE i.agent_id = $1 AND (
		      i.state NOT IN ('settled', 'voided')
		   OR (SELECT count(*) FROM ledger_transactions t WHERE t.intent_id = i.id AND t.kind = 'hold') <> 1
		   OR (SELECT count(*) FROM ledger_transactions t WHERE t.intent_id = i.id AND t.kind IN ('post', 'void')) <> 1
		   OR (i.state = 'settled') <> EXISTS (SELECT 1 FROM ledger_transactions t WHERE t.intent_id = i.id AND t.kind = 'post'))`, &badIntents)
	if err != nil {
		return err
	}
	if intentsN != n || keysWithIntent != n || distinctIntents != n || holds != n || auths != n || distinctNonces != n || badIntents != 0 {
		s.u.fail("keys %d: intents %d, keys with an intent %d (distinct %d), holds %d, authorizations %d (distinct nonces %d), intents without exactly one hold and one matching post or void %d",
			n, intentsN, keysWithIntent, distinctIntents, holds, auths, distinctNonces, badIntents)
	}
	s.u.pass("no duplicates: %d keys -> %d intents -> %d holds -> %d nonces (%d signed); each intent has exactly one post or void (%s)",
		n, intentsN, holds, distinctNonces, sigs, fmtStates(states))

	// Each key's answer agrees with its intent, and every void is one the
	// invariants allow.
	byKey, err := s.crashOutcomes(ctx, a)
	if err != nil {
		return err
	}
	w.stop()
	if err := w.poll(ctx); err != nil { // voids after the last tick
		return err
	}
	matched := map[string]int{}
	for i := range n {
		r, o := final[i], byKey[keyOf(i)]
		var kind string
		switch {
		case r.status == http.StatusOK && o.state == "settled":
			kind = "200 settled"
		case r.status == http.StatusPaymentRequired && r.code == "" && o.state == "voided" && o.signed:
			kind = "402 voided (signed, unused)"
		case r.status == http.StatusConflict && r.code == gateway.CodeIntentResolved && o.state == "voided" && !o.signed:
			kind = "409 intent_resolved voided (unsigned at the kill)"
		case r.status == http.StatusConflict && r.code == gateway.CodeIntentResolved && o.state == "voided":
			// A retry that arrived after the poller voided it (past
			// validBefore, checked below).
			kind = "409 intent_resolved voided (signed, unused)"
		default:
			s.u.fail("key %s: answer %s, intent %s (signed %v)", keyOf(i), answerKey(r), o.state, o.signed)
		}
		if o.state == "voided" && o.signed {
			seen, ok := w.seen(o.id)
			if !ok || seen.chainTime < o.validBefore {
				s.u.fail("intent %s voided while its signed authorization was still valid: chain time %d at the void, validBefore %d (seen %v)",
					o.id, seen.chainTime, o.validBefore, ok)
			}
		}
		matched[kind]++
	}
	s.u.pass("every key answered and its answer matches its intent: %s; every signed void came after validBefore on the chain",
		fmtCounts(matched))

	// The late seller: every stored signed authorization is replayed with
	// transferWithAuthorization. Settled ones must revert as used, voided
	// ones as expired: a voided intent whose payment still lands is money
	// the books say was never spent.
	replayed, landed, err := s.replaySigned(ctx, a)
	if err != nil {
		return err
	}
	if len(landed) > 0 {
		s.u.fail("a late seller settled %d of %d stored signed authorizations: %v", len(landed), replayed, landed)
	}
	// The chain: one AuthorizationUsed per settled intent, never two per nonce.
	it, err := s.usdc.FilterAuthorizationUsed(&bind.FilterOpts{Start: 0, Context: ctx}, []common.Address{a.wallet}, nil)
	if err != nil {
		return err
	}
	used := map[[32]byte]int{}
	for it.Next() {
		used[it.Event.Nonce]++
	}
	if err := it.Error(); err != nil {
		return err
	}
	spent, held, _, err := s.budget(ctx, a)
	if err != nil {
		return err
	}
	if len(used) != states["settled"] || held != 0 || spent != int64(states["settled"])*price {
		s.u.fail("onchain authorizations %d, settled intents %d, budget spent %d held %d", len(used), states["settled"], spent, held)
	}
	s.u.pass("late seller: all %d stored signatures replayed onchain, all reverted; onchain %d transfers = %d settled intents; spent %s, held 0",
		replayed, len(used), states["settled"], usdc(spent))
	books, err := s.booksBalanced(ctx)
	if err != nil {
		s.u.fail("books: %v", err)
	}
	s.u.pass("books balanced: %s", books)
	return nil
}

// answerKey renders an answer as "status code".
func answerKey(r fetchResult) string {
	if r.err != nil {
		return "transport error"
	}
	k := fmt.Sprint(r.status)
	if r.code != "" {
		k += " " + r.code
	}
	return k
}

// fmtCounts renders counts as "3 x a, 1 x b", sorted by key.
func fmtCounts(m map[string]int) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, fmt.Sprintf("%d x %s", m[k], k))
	}
	return strings.Join(parts, ", ")
}

// crashOutcome is a key's intent at the end of the crash scenario.
type crashOutcome struct {
	id          uuid.UUID
	state       string
	signed      bool
	validBefore uint64
}

func (s *stack) crashOutcomes(ctx context.Context, a *demoAgent) (map[string]crashOutcome, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT k.key, i.id, i.state, au.signature IS NOT NULL, au.valid_before
		FROM idempotency_keys k
		JOIN payment_intents i ON i.id = k.intent_id
		JOIN authorizations au ON au.intent_id = i.id
		WHERE k.agent_id = $1`, a.agent.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]crashOutcome{}
	for rows.Next() {
		var (
			key string
			o   crashOutcome
			vb  int64
		)
		if err := rows.Scan(&key, &o.id, &o.state, &o.signed, &vb); err != nil {
			return nil, err
		}
		o.validBefore = uint64(vb) // #nosec G115 -- validBefore is a positive unix time
		out[key] = o
	}
	return out, rows.Err()
}

// voidWatch records, for each of an agent's intents that becomes voided
// with a signed authorization, the chain's latest block time when the
// narrator first saw the void. The latest block is at or after the
// finalized block a correct void is based on, so a correct void always has
// chainTime >= validBefore.
type voidWatch struct {
	s     *stack
	a     *demoAgent
	mu    sync.Mutex
	at    map[uuid.UUID]voidSeen
	done  chan struct{}
	ended chan struct{}
	once  sync.Once
}

type voidSeen struct{ chainTime uint64 }

func (s *stack) watchVoids(ctx context.Context, a *demoAgent) *voidWatch {
	w := &voidWatch{s: s, a: a, at: map[uuid.UUID]voidSeen{}, done: make(chan struct{}), ended: make(chan struct{})}
	go func() {
		defer close(w.ended)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-w.done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				_ = w.poll(ctx) // a failed tick is retried; the final poll reports errors
			}
		}
	}()
	return w
}

func (w *voidWatch) stop() {
	w.once.Do(func() { close(w.done) })
	<-w.ended
}

func (w *voidWatch) seen(id uuid.UUID) (voidSeen, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	v, ok := w.at[id]
	return v, ok
}

func (w *voidWatch) poll(ctx context.Context) error {
	rows, err := w.s.pool.Query(ctx, `
		SELECT i.id FROM payment_intents i JOIN authorizations au ON au.intent_id = i.id
		WHERE i.agent_id = $1 AND i.state = 'voided' AND au.signature IS NOT NULL`, w.a.agent.ID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	var fresh []uuid.UUID
	w.mu.Lock()
	for _, id := range ids {
		if _, ok := w.at[id]; !ok {
			fresh = append(fresh, id)
		}
	}
	w.mu.Unlock()
	if len(fresh) == 0 {
		return nil
	}
	head, err := w.s.eth.HeaderByNumber(ctx, nil)
	if err != nil {
		return err
	}
	w.mu.Lock()
	for _, id := range fresh {
		w.at[id] = voidSeen{chainTime: head.Time}
	}
	w.mu.Unlock()
	return nil
}

// replaySigned is a late seller: it submits every stored signed
// authorization of the agent with transferWithAuthorization (from anvil #0).
// Each is simulated first; one that would succeed is sent, and returned in
// landed.
func (s *stack) replaySigned(ctx context.Context, a *demoAgent) (replayed int, landed []string, err error) {
	rows, err := s.pool.Query(ctx, `
		SELECT i.id, i.state, i.pay_to, i.amount::text, au.valid_after, au.valid_before, au.nonce, au.signature
		FROM authorizations au JOIN payment_intents i ON i.id = au.intent_id
		WHERE i.agent_id = $1 AND au.signature IS NOT NULL
		ORDER BY au.created_at`, a.agent.ID)
	if err != nil {
		return 0, nil, err
	}
	type auth struct {
		id                      uuid.UUID
		state                   string
		payTo, nonce, signature []byte
		amount                  string
		validAfter, validBefore int64
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (auth, error) {
		var x auth
		err := r.Scan(&x.id, &x.state, &x.payTo, &x.amount, &x.validAfter, &x.validBefore, &x.nonce, &x.signature)
		return x, err
	})
	if err != nil {
		return 0, nil, err
	}
	k, err := crypto.HexToECDSA(deployerKey)
	if err != nil {
		return 0, nil, err
	}
	for _, x := range list {
		opts, err := s.transactor(ctx, k)
		if err != nil {
			return replayed, landed, err
		}
		opts.NoSend = true // estimateGas simulates it: a revert is an error here
		value, _ := new(big.Int).SetString(x.amount, 10)
		tx, err := s.usdc.TransferWithAuthorization(opts, a.wallet, common.BytesToAddress(x.payTo), value,
			big.NewInt(x.validAfter), big.NewInt(x.validBefore), [32]byte(x.nonce), x.signature)
		replayed++
		if err != nil {
			if !strings.Contains(err.Error(), "revert") {
				return replayed, landed, fmt.Errorf("replay of intent %s: %w", x.id, err)
			}
			continue
		}
		if err := s.eth.SendTransaction(ctx, tx); err != nil {
			return replayed, landed, err
		}
		if _, err := bind.WaitMined(ctx, s.eth, tx); err != nil {
			return replayed, landed, err
		}
		landed = append(landed, fmt.Sprintf("intent %s (%s): tx %s", x.id, x.state, tx.Hash().Hex()))
	}
	return replayed, landed, nil
}

// --- 3. 1000 vouchers, one claim --------------------------------------------

func (s *stack) scenarioBatch(ctx context.Context, n int) error {
	a := s.agents["batch"]
	s.u.section(3, 4, fmt.Sprintf("batch-settlement: %d paid requests -> %d vouchers -> 1 claim transaction (Rust hub)", n, n),
		"Invariant I13: the gateway holds each voucher's ceiling increase before signing it; the hub (seller +",
		"facilitator, x402-batch-settlement-rs) claims once; the gateway books exactly what the chain claimed.")
	total := int64(n) * price
	run := newRun()
	t0 := time.Now()
	for i := 1; i <= n; i++ {
		r := s.fetch(ctx, a, fmt.Sprintf("batch-%s-%d", run, i), fmt.Sprintf("%s/paid/item/%d", s.hubURL, i))
		if r.err != nil || r.status != http.StatusOK || !bytes.Contains(r.body, []byte(`"ok":true`)) {
			s.u.fail("request %d: status %d %s, %v: %s", i, r.status, r.code, r.err, r.body)
		}
		if i%250 == 0 || i == n {
			s.u.info("%4d/%d paid (%.0f req/s)", i, n, float64(i)/time.Since(t0).Seconds())
		}
	}
	s.u.step("%d paid requests in %s through one channel", n, time.Since(t0).Round(time.Millisecond))

	list, err := channels.List(ctx, s.pool, a.agent.ID)
	if err != nil {
		return err
	}
	if len(list) != 1 {
		s.u.fail("channels = %d, want 1", len(list))
	}
	ch := list[0]
	if err := waitFor(ctx, time.Minute, "the deposit to be final", func() (bool, string, error) {
		var state string
		err := s.pool.QueryRow(ctx, `SELECT coalesce(max(state),'') FROM channel_deposits WHERE channel_id = $1`, ch.ID[:]).Scan(&state)
		return err == nil && state == "deposited", state, err
	}); err != nil {
		return err
	}
	before, err := s.bs.Channels(&bind.CallOpts{Context: ctx}, ch.ID)
	if err != nil {
		return err
	}
	held, err := ledger.Balance(ctx, s.pool, ledger.EscrowHeldAccount(ch.ID), s.asset())
	if err != nil {
		return err
	}
	s.u.step("channel %s: deposit %s onchain, signed ceiling %s held in escrow_held; nothing claimed yet",
		ch.IDHex()[:18]+"...", usdc(before.Balance.Int64()), usdc(held.Int64()))

	var report struct {
		Claims []struct {
			TxHash string `json:"txHash"`
			Status string `json:"status"`
			Rows   []struct {
				TotalClaimed string `json:"totalClaimed"`
			} `json:"rows"`
		} `json:"claims"`
	}
	if err := s.hubAdmin(ctx, http.MethodPost, "/admin/claim", map[string]any{"channelIds": []string{ch.IDHex()}, "wait": true}, &report); err != nil {
		return err
	}
	if len(report.Claims) != 1 || report.Claims[0].Status != "mined" {
		s.u.fail("hub claim report: %+v", report)
	}
	claimTx := report.Claims[0].TxHash
	s.u.step("hub claimed once: tx %s", claimTx)
	if err := waitFor(ctx, time.Minute, "the claim to be final and booked", func() (bool, string, error) {
		l, err := channels.List(ctx, s.pool, a.agent.ID)
		if err != nil || len(l) != 1 {
			return false, "", err
		}
		return l[0].Claimed.Int64() == total, "claimed " + l[0].Claimed.String(), nil
	}); err != nil {
		return err
	}
	it, err := s.bs.FilterClaimed(&bind.FilterOpts{Start: 0, Context: ctx}, [][32]byte{ch.ID}, nil)
	if err != nil {
		return err
	}
	var claimTxs []common.Hash
	for it.Next() {
		claimTxs = append(claimTxs, it.Event.Raw.TxHash)
	}
	if err := it.Error(); err != nil {
		return err
	}
	var vouchers int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM channel_vouchers WHERE channel_id = $1 AND signature IS NOT NULL`, ch.ID[:]).Scan(&vouchers); err != nil {
		return err
	}
	if len(claimTxs) != 1 || claimTxs[0] != common.HexToHash(claimTx) || vouchers < n {
		s.u.fail("Claimed events %v, signed vouchers %d", claimTxs, vouchers)
	}
	s.u.pass("%d vouchers signed, exactly 1 claim transaction onchain (%s)", vouchers, claimTx[:18]+"...")
	after, err := s.bs.Channels(&bind.CallOpts{Context: ctx}, ch.ID)
	if err != nil {
		return err
	}
	l, err := channels.List(ctx, s.pool, a.agent.ID)
	if err != nil {
		return err
	}
	ch = l[0]
	expense, err := ledger.Balance(ctx, s.pool, ledger.ExpenseAccount(s.hubURL), s.asset())
	if err != nil {
		return err
	}
	delta := new(big.Int).Sub(after.TotalClaimed, before.TotalClaimed)
	if delta.Int64() != total || expense.Cmp(delta) != 0 || ch.Claimed.Cmp(ch.SignedCeiling) > 0 {
		s.u.fail("onchain claimed %s, ledger expense %s, channel claimed %s ceiling %s", delta, expense, ch.Claimed, ch.SignedCeiling)
	}
	s.u.pass("books == chain: expense %s = onchain totalClaimed delta %s; claimed %s <= signed ceiling %s",
		usdc(expense.Int64()), usdc(delta.Int64()), usdc(ch.Claimed.Int64()), usdc(ch.SignedCeiling.Int64()))
	books, err := s.booksBalanced(ctx)
	if err != nil {
		s.u.fail("books: %v", err)
	}
	s.u.pass("books balanced: %s", books)
	return nil
}

func (s *stack) hubAdmin(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.hubAdminURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hub %s %s: %d %s", method, path, resp.StatusCode, b)
	}
	return json.Unmarshal(b, out)
}

// --- 4. Reconciliation catches what the gateway did not do ------------------

func (s *stack) scenarioRecon(ctx context.Context) error {
	a := s.agents["budget"]
	s.u.section(4, 4, "Reconciliation: the ledger checked against the finalized chain",
		"Recon reads the indexed finalized chain and token state at the cursor block and reports anything",
		"the ledger cannot explain; here, a transfer signed with the agent key outside the gateway.")
	rep, err := s.reconcile(ctx)
	if err != nil {
		return err
	}
	if !rep.Clean() || !rep.BalancesChecked {
		s.u.fail("recon before the injection: %s %v", rep.Status, kinds(rep))
	}
	s.u.pass("recon run %d clean after everything above: %d chain events, %d posts, %d wallet balances checked at finalized block %d",
		rep.RunID, rep.Checked.Events, rep.Checked.Posts, rep.Checked.Wallets, rep.Cursor.Number)

	// Injection: the agent key moves tokens directly (a leaked key, or a
	// payment made outside the gateway).
	if err := s.setBalance(ctx, a.wallet); err != nil {
		return err
	}
	opts, err := s.transactor(ctx, a.key)
	if err != nil {
		return err
	}
	const leaked = 12_345
	tx, err := s.usdc.Transfer(opts, outsider, big.NewInt(leaked))
	if err != nil {
		return err
	}
	rcpt, err := bind.WaitMined(ctx, s.eth, tx)
	if err != nil || rcpt.Status != 1 {
		return fmt.Errorf("injected transfer: %+v, %w", rcpt, err)
	}
	s.u.step("injected: agent %q's key sends %s straight to %s onchain (tx %s, block %d), no intent behind it",
		a.name, usdc(leaked), outsider.Hex()[:10]+"...", tx.Hash().Hex()[:18]+"...", rcpt.BlockNumber)
	rep, err = s.reconcile(ctx)
	if err != nil {
		return err
	}
	got := kinds(rep)
	slices.Sort(got)
	want := []string{string(recon.KindOnchainNoIntent), string(recon.KindWalletBalanceDrift)}
	if !slices.Equal(got, want) {
		s.u.fail("recon after the injection: %s %v, want %v", rep.Status, got, want)
	}
	var drift string
	for _, d := range rep.Discrepancies {
		if d.Kind == recon.KindWalletBalanceDrift {
			drift = fmt.Sprint(d.Details["drift"])
		}
	}
	s.u.pass("recon run %d caught it: %s (the transfer) and %s (balanceOf - ledger = %s)",
		rep.RunID, recon.KindOnchainNoIntent, recon.KindWalletBalanceDrift, drift)

	// Second injection, test-only path: tamper with the account balance
	// projection the hold path reads (only a superuser with the triggers
	// disabled can).
	wallet := ledger.WalletAccount(s.agents["crash"].wallet)
	if err := store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE ledger_account_balances b SET balance = balance + 1000000
			FROM ledger_accounts a WHERE a.id = b.account_id AND a.code = $1`, wallet)
		return err
	}); err != nil {
		return err
	}
	s.u.step("injected (test-only path, superuser, triggers off): +%s on %s's row of ledger_account_balances", usdc(1_000_000), wallet[:17]+"...")
	rep, err = s.rc.Run(ctx, recon.Window{})
	if err != nil {
		return err
	}
	if rep.Count(recon.KindLedgerProjectionDrift) != 1 {
		s.u.fail("recon after tampering: %v", kinds(rep))
	}
	s.u.pass("recon run %d caught it: %s (projection = SUM(entries) + %s)", rep.RunID, recon.KindLedgerProjectionDrift,
		usdc(1_000_000))
	return nil
}
