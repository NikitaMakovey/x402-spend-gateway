package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	exactfacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/facilitator"

	"github.com/NikitaMakovey/x402-spend-gateway/examples/seller"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mockfacilitator"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recon"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain/mockusdc"
)

// The local chain (deploy/e2e-batch): anvil, MockUSDC3009 as account #0's
// first deployment, the batch-settlement contracts at their CREATE2
// addresses. All keys below are anvil's public development keys.
const (
	network = "eip155:31337"
	chainID = 31337
	price   = 10_000 // 0.01 USDC per request, exact and batch alike
	// deployerKey (anvil #0) deployed the token and mints.
	deployerKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	// facilitatorKey (anvil #4) sends the exact facilitator's
	// transferWithAuthorization transactions.
	facilitatorKey = "47e179ec197488593b187f80a00eb0da91f1b9d0b13f8733639f19c30a34926a"
)

var (
	tokenAddr = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
	// hubReceiver is the hub's payTo (anvil #3); sellerPayTo the exact sellers' (anvil #5).
	hubReceiver = common.HexToAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	sellerPayTo = common.HexToAddress("0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	// outsider receives the transfer recon must catch (anvil #6).
	outsider = common.HexToAddress("0x976EA74026E726554dB657fA54763abd0C3a0aa9")
)

// stack is everything the narrator talks to.
type stack struct {
	u                                  *ui
	rpcURL, hubURL, hubAdminURL, token string
	out                                string
	eth                                *ethclient.Client
	usdc                               *mockusdc.MockUSDC3009
	bs                                 *bscontract.BatchSettlement
	pool                               *pgxpool.Pool
	dbURL                              string
	gwAddr                             string
	gw                                 *gatewayProc
	gwEnv                              []string
	http                               *http.Client
	fastSeller, slowSeller             string // origins
	rc                                 *recon.Reconciler
	closers                            []func()
	agents                             map[string]*demoAgent
	mineStop                           chan struct{}
	mineDone                           chan struct{}
}

type demoAgent struct {
	name   string
	key    *ecdsa.PrivateKey
	wallet common.Address
	agent  agents.Agent
	apiKey string
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func (s *stack) close() {
	for i := len(s.closers) - 1; i >= 0; i-- {
		s.closers[i]()
	}
}

// setup connects to the stack (chain, Postgres, hub), creates a fresh
// gateway database, registers the agents, starts the exact sellers with
// their facilitator and a block miner, then the gateway process.
func (s *stack) setup(ctx context.Context) error {
	s.rpcURL = envOr("DEMO_RPC_URL", "http://127.0.0.1:8555")
	s.hubURL = strings.TrimSuffix(envOr("DEMO_HUB_URL", "http://127.0.0.1:8412"), "/")
	s.hubAdminURL = strings.TrimSuffix(envOr("DEMO_HUB_ADMIN_URL", "http://127.0.0.1:8413"), "/")
	s.token = envOr("DEMO_HUB_ADMIN_TOKEN", "e2e-admin-token")
	s.gwAddr = envOr("DEMO_GATEWAY_ADDR", "127.0.0.1:18480")
	s.out = envOr("DEMO_OUT", "demo/out")
	s.http = &http.Client{Timeout: 2 * time.Minute}
	if err := os.MkdirAll(s.out, 0o750); err != nil {
		return err
	}
	// The gateway log is appended to across the kill -9 restart; start each
	// run with a fresh one.
	if err := os.Remove(filepath.Join(s.out, "gateway.log")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var err error
	if s.eth, err = ethclient.DialContext(ctx, s.rpcURL); err != nil {
		return err
	}
	s.closers = append(s.closers, s.eth.Close)
	if id, err := s.eth.ChainID(ctx); err != nil || id.Int64() != chainID {
		return fmt.Errorf("chain at %s: id %v, %w", s.rpcURL, id, err)
	}
	settlement, collector, err := bscontract.Runtimes()
	if err != nil {
		return err
	}
	for addr, rt := range map[common.Address]bscontract.Runtime{channels.ContractAddress: settlement, channels.CollectorAddress: collector} {
		code, err := s.eth.CodeAt(ctx, addr, nil)
		if err != nil {
			return err
		}
		if err := rt.Matches(code, big.NewInt(chainID)); err != nil {
			return fmt.Errorf("code at %s: %w", addr, err)
		}
	}
	if s.bs, err = bscontract.NewBatchSettlement(channels.ContractAddress, s.eth); err != nil {
		return err
	}
	if s.usdc, err = mockusdc.NewMockUSDC3009(tokenAddr, s.eth); err != nil {
		return err
	}
	s.u.step("anvil %s (chain %d): MockUSDC3009 %s, x402BatchSettlement %s (pinned runtime)",
		s.rpcURL, chainID, tokenAddr.Hex(), channels.ContractAddress.Hex())
	if err := s.waitHub(ctx); err != nil {
		return err
	}
	s.u.step("Rust hub (x402-batch-settlement-hub, seller + facilitator for batch-settlement) ready at %s", s.hubURL)

	if err := s.freshDatabase(ctx); err != nil {
		return err
	}
	s.startMiner()
	if err := s.startSellers(ctx); err != nil {
		return err
	}
	if err := s.registerAgents(ctx); err != nil {
		return err
	}
	s.rc = &recon.Reconciler{DB: s.pool, Network: network, Tokens: []common.Address{tokenAddr}, Chain: s.eth,
		StuckMargin: time.Minute, PostGrace: time.Nanosecond}
	return s.startGatewayProc(ctx)
}

func (s *stack) waitHub(ctx context.Context) error {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.hubURL+"/readyz", nil)
		resp, err := s.http.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("/readyz answered %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("hub at %s not ready: %w", s.hubURL, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// freshDatabase creates and migrates this run's gateway database on the
// stack's Postgres (the chain and the hub keep their state; the gateway
// starts empty).
func (s *stack) freshDatabase(ctx context.Context) error {
	base := envOr("DEMO_DATABASE_URL", "postgres://spendgate:spendgate@127.0.0.1:55450/spendgate?sslmode=disable")
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer func() { _ = admin.Close(ctx) }()
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	name := "spendgate_demo_" + hex.EncodeToString(suffix[:])
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		return err
	}
	u, err := url.Parse(base)
	if err != nil {
		return err
	}
	u.Path = "/" + name
	s.dbURL = u.String()
	if s.pool, err = store.Open(ctx, s.dbURL); err != nil {
		return err
	}
	s.closers = append(s.closers, s.pool.Close)
	if err := store.Migrate(ctx, s.pool); err != nil {
		return err
	}
	s.u.step("Postgres: fresh gateway database %s, migrations applied (00001..00008)", name)
	return nil
}

// startMiner mines one block a second: anvil mines only on transactions,
// and with --slots-in-an-epoch 1 the finalized tag trails latest by 2, so
// the gateway's finality poller needs blocks to settle anything. One a
// second keeps block time close to wall-clock time (validBefore).
func (s *stack) startMiner() {
	s.mineStop, s.mineDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(s.mineDone)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.mineStop:
				return
			case <-t.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = s.eth.Client().CallContext(ctx, nil, "anvil_mine", "0x1")
				cancel()
			}
		}
	}()
	s.closers = append(s.closers, func() { close(s.mineStop); <-s.mineDone })
}

// startSellers runs two exact sellers (the SDK middleware of
// examples/seller) and the SDK exact facilitator settling on anvil from
// account #4. The slow seller waits before handling a paid request, so a
// payment is in flight long enough to kill the gateway in the middle.
func (s *stack) startSellers(ctx context.Context) error {
	facKey, err := crypto.HexToECDSA(facilitatorKey)
	if err != nil {
		return err
	}
	if err := s.setBalance(ctx, crypto.PubkeyToAddress(facKey.PublicKey)); err != nil {
		return err
	}
	fsigner := testchain.NewFacilitatorSigner(s.eth, facKey, big.NewInt(chainID))
	fac := x402.Newx402Facilitator().Register([]x402.Network{network}, exactfacilitator.NewExactEvmScheme(fsigner, nil))
	facURL, err := s.listen(mockfacilitator.Handler(fac))
	if err != nil {
		return err
	}
	sh, err := seller.NewHandler(ctx, seller.Config{Asset: demoAsset, PayTo: sellerPayTo.Hex(), Amount: strconv.Itoa(price),
		Facilitator: x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: facURL})})
	if err != nil {
		return err
	}
	if s.fastSeller, err = s.listen(sh); err != nil {
		return err
	}
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(gateway.HeaderPaymentSignature) != "" {
			time.Sleep(2 * time.Second)
		}
		sh.ServeHTTP(w, r)
	})
	if s.slowSeller, err = s.listen(slow); err != nil {
		return err
	}
	s.u.step("exact sellers (x402 SDK middleware) at %s and %s (slow: 2 s per paid request), %s each",
		s.fastSeller, s.slowSeller, usdc(price))
	s.u.step("exact facilitator (x402 SDK, local signer) at %s: transferWithAuthorization on anvil", facURL)
	return nil
}

func (s *stack) listen(h http.Handler) (string, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	s.closers = append(s.closers, func() { _ = srv.Close() })
	return "http://" + ln.Addr().String(), nil
}

// setBalance gives an address 100 ETH for gas (anvil cheat code).
func (s *stack) setBalance(ctx context.Context, addr common.Address) error {
	wei := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	return s.eth.Client().CallContext(ctx, nil, "anvil_setBalance", addr.Hex(), hexutil.EncodeBig(wei))
}

// agentSpec is one demo agent: its policy and the tokens minted to its wallet.
type agentSpec struct {
	name  string
	funds int64
	rules map[string]any
}

func (s *stack) registerAgents(ctx context.Context) error {
	specs := []agentSpec{
		{"budget", 1_000_000, map[string]any{
			"per_payment_max": strconv.Itoa(price), "daily_max": strconv.Itoa(5 * price),
			"origins": []map[string]any{{"origin": s.fastSeller, "pay_to": []string{sellerPayTo.Hex()}}},
		}},
		{"crash", 1_000_000, map[string]any{
			"per_payment_max": strconv.Itoa(price), "daily_max": strconv.Itoa(100 * price), "max_window_s": 30,
			"origins": []map[string]any{{"origin": s.slowSeller, "pay_to": []string{sellerPayTo.Hex()}}},
		}},
		{"batch", batchFunds, map[string]any{
			"per_payment_max": strconv.Itoa(price), "daily_max": strconv.Itoa(batchFunds),
			"origins": []map[string]any{{"origin": s.hubURL, "pay_to": []string{hubReceiver.Hex()}}},
			"batch_settlement": map[string]any{
				"enabled": true, "prefer": true, "deposit_amount": strconv.Itoa(batchDeposit),
				"escrow_max": strconv.Itoa(batchDeposit), "max_withdraw_delay_s": 3600,
			},
		}},
	}
	s.agents = map[string]*demoAgent{}
	var keyLines []string
	for _, spec := range specs {
		key, err := crypto.GenerateKey()
		if err != nil {
			return err
		}
		apiKey, hash, err := agents.NewAPIKey()
		if err != nil {
			return err
		}
		a := &demoAgent{name: spec.name, key: key, wallet: crypto.PubkeyToAddress(key.PublicKey), apiKey: apiKey}
		raw, err := json.Marshal(spec.rules)
		if err != nil {
			return err
		}
		rules, err := policy.Parse(raw)
		if err != nil {
			return fmt.Errorf("%s policy: %w", spec.name, err)
		}
		if err := store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
			if a.agent, err = agents.Create(ctx, tx, "demo-"+spec.name, hash, a.wallet); err != nil {
				return err
			}
			_, err := policy.Put(ctx, tx, a.agent.ID, rules, "demo")
			return err
		}); err != nil {
			return err
		}
		if err := s.mint(ctx, a.wallet, spec.funds); err != nil {
			return err
		}
		s.agents[spec.name] = a
		keyLines = append(keyLines, hexutil.Encode(crypto.FromECDSA(key)))
		s.u.step("agent %-6s wallet %s: %s minted onchain; policy %s", spec.name, a.wallet.Hex(), usdc(spec.funds), raw)
	}
	keysFile := filepath.Join(s.out, "agent-keys.txt")
	if err := os.WriteFile(keysFile, []byte(strings.Join(keyLines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	s.gwEnv = []string{"DEMO_GATEWAY_DATABASE_URL=" + s.dbURL, "DEMO_RPC_URL=" + s.rpcURL,
		"DEMO_GATEWAY_ADDR=" + s.gwAddr, "DEMO_KEYS_FILE=" + keysFile}
	return nil
}

func (s *stack) startGatewayProc(ctx context.Context) error {
	var err error
	s.gw, err = startGateway(ctx, s.gwEnv, s.gwAddr, filepath.Join(s.out, "gateway.log"))
	if err != nil {
		return err
	}
	s.closers = append(s.closers, func() { s.gw.stop() })
	return nil
}

func (s *stack) transactor(ctx context.Context, key *ecdsa.PrivateKey) (*bind.TransactOpts, error) {
	opts, err := bind.NewKeyedTransactorWithChainID(key, big.NewInt(chainID))
	if err != nil {
		return nil, err
	}
	opts.Context = ctx
	return opts, nil
}

func (s *stack) mint(ctx context.Context, to common.Address, amount int64) error {
	k, err := crypto.HexToECDSA(deployerKey)
	if err != nil {
		return err
	}
	opts, err := s.transactor(ctx, k)
	if err != nil {
		return err
	}
	tx, err := s.usdc.Mint(opts, to, big.NewInt(amount))
	if err != nil {
		return err
	}
	if r, err := bind.WaitMined(ctx, s.eth, tx); err != nil || r.Status != 1 {
		return fmt.Errorf("mint: %+v, %w", r, err)
	}
	return nil
}

// waitFor polls cond until it holds or timeout passes.
func waitFor(ctx context.Context, timeout time.Duration, what string, cond func() (bool, string, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		ok, state, err := cond()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for %s: %s", timeout, what, state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// waitFunded waits until the indexer has recorded every agent's mint as a
// deposit in the ledger.
func (s *stack) waitFunded(ctx context.Context) error {
	for _, name := range []string{"budget", "crash", "batch"} {
		a := s.agents[name]
		onchain, err := s.usdc.BalanceOf(&bind.CallOpts{Context: ctx}, a.wallet)
		if err != nil {
			return err
		}
		if err := waitFor(ctx, time.Minute, name+"'s mint to be indexed as a deposit", func() (bool, string, error) {
			v, err := ledger.Available(ctx, s.pool, a.wallet, s.asset())
			return err == nil && v.Cmp(onchain) == 0, fmt.Sprintf("available %v of %v", v, onchain), nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *stack) asset() ledger.Asset { return ledger.Asset{Network: network, Token: tokenAddr} }

type fetchResult struct {
	status int
	code   string // Spendgate-Error
	header http.Header
	body   []byte
	err    error // transport error (the gateway is down)
}

// fetch is the agent: POST /v1/fetch with its API key and an Idempotency-Key.
func (s *stack) fetch(ctx context.Context, a *demoAgent, idemKey, target string) fetchResult {
	body, _ := json.Marshal(gateway.FetchRequest{URL: target})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.gw.url+"/v1/fetch", bytes.NewReader(body))
	if err != nil {
		return fetchResult{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+a.apiKey)
	req.Header.Set(gateway.HeaderIdempotencyKey, idemKey)
	resp, err := s.http.Do(req)
	if err != nil {
		return fetchResult{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return fetchResult{status: resp.StatusCode, code: resp.Header.Get(gateway.HeaderError), header: resp.Header, body: b}
}

// intentStates counts an agent's intents by state.
func (s *stack) intentStates(ctx context.Context, a *demoAgent) (map[string]int, error) {
	rows, err := s.pool.Query(ctx, `SELECT state, count(*) FROM payment_intents WHERE agent_id = $1 GROUP BY state`, a.agent.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// fmtStates renders state counts in lifecycle order: "authorized 12, settled 8".
func fmtStates(m map[string]int) string {
	var parts []string
	for _, st := range []string{"created", "approval_required", "authorized", "submitted", "cancelling",
		"settled", "voided", "failed", "expired"} {
		if m[st] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", st, m[st]))
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

func openStates(m map[string]int) int {
	return m["created"] + m["approval_required"] + m["authorized"] + m["submitted"] + m["cancelling"]
}

// budget is the agent's budget row for today: spent, held, limit.
func (s *stack) budget(ctx context.Context, a *demoAgent) (spent, held, limit int64, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT coalesce(sum(spent),0)::bigint, coalesce(sum(held),0)::bigint, coalesce(max(limit_amount),0)::bigint
		FROM budgets WHERE agent_id = $1`, a.agent.ID).Scan(&spent, &held, &limit)
	return spent, held, limit, err
}

// booksBalanced checks the ledger's own invariants: trial balance zero,
// budget projection equal to the ledger, account balance projection equal
// to the entries.
func (s *stack) booksBalanced(ctx context.Context) (string, error) {
	tb, err := ledger.TrialBalance(ctx, s.pool, s.asset())
	if err != nil {
		return "", err
	}
	if tb.Sign() != 0 {
		return "", fmt.Errorf("trial balance %s", tb)
	}
	drift, err := budgetsReconcile(ctx, s.pool)
	if err != nil {
		return "", err
	}
	proj, err := ledger.CheckProjection(ctx, s.pool, network)
	if err != nil {
		return "", err
	}
	if len(drift)+len(proj) > 0 {
		return "", fmt.Errorf("budget drift %v, balance projection drift %v", drift, proj)
	}
	var n int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM ledger_transactions`).Scan(&n); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d ledger transactions, trial balance 0, budgets == ledger, account balances == SUM(entries)", n), nil
}

func (s *stack) reconcile(ctx context.Context) (recon.Report, error) {
	// Recon judges what the indexer has seen: let it reach the finalized head.
	head, err := s.eth.HeaderByNumber(ctx, nil)
	if err != nil {
		return recon.Report{}, err
	}
	if err := s.waitCursor(ctx, head.Number.Uint64()); err != nil {
		return recon.Report{}, err
	}
	return s.rc.Run(ctx, recon.Window{})
}

// waitCursor waits until the indexer's cursor reaches block n.
func (s *stack) waitCursor(ctx context.Context, n uint64) error {
	return waitFor(ctx, time.Minute, fmt.Sprintf("the indexer to pass block %d", n), func() (bool, string, error) {
		var c int64
		err := s.pool.QueryRow(ctx, `SELECT coalesce(max(last_finalized_number), 0) FROM indexer_cursor WHERE chain_id = $1`, chainID).Scan(&c)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, "", err
		}
		return uint64(c) >= n, fmt.Sprintf("cursor %d", c), nil // #nosec G115 -- block numbers are non-negative
	})
}

func newRun() string { return uuid.NewString()[:8] }

var errFailed = errors.New("demo check failed")

// kinds lists a report's discrepancy kinds.
func kinds(rep recon.Report) []string {
	var out []string
	for _, d := range rep.Discrepancies {
		out = append(out, string(d.Kind))
	}
	return out
}
