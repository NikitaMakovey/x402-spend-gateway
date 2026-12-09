//go:build e2ebatch

// Package e2ebatch is the cross-repo batch-settlement e2e (R2 DoD): anvil
// with the official x402BatchSettlement and ERC3009DepositCollector at their
// canonical addresses and MockUSDC3009, the Rust hub (x402-batch-settlement-rs,
// seller + facilitator) in docker, and the gateway in this process, wired as
// `spendgate serve` wires it (gateway, indexer, finality poller, recovery job),
// against a fresh database on the compose Postgres.
//
// Run it with `make e2e-batch` (deploy/e2e-batch/compose.yaml); the variables
// below point it at the stack:
//
//	E2E_BATCH_RPC_URL          anvil JSON-RPC
//	E2E_BATCH_HUB_URL          hub seller API (HUB_PUBLIC_URL)
//	E2E_BATCH_HUB_ADMIN_URL    hub admin API
//	E2E_BATCH_HUB_ADMIN_TOKEN  hub admin Bearer token
//	E2E_BATCH_HUB_FACILITATOR_TOKEN  hub /verify and /settle Bearer token (HUB_FACILITATOR_TOKEN)
//	E2E_BATCH_DATABASE_URL     Postgres; the test creates its own database there
//	E2E_BATCH_RESTART_CMD      shell command that restarts the hub (optional)
//	E2E_BATCH_REQUESTS         paid requests (default 1000)
package e2ebatch

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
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
	"github.com/x402-foundation/x402/go/v2/http/nethttp"
	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"
	bsserver "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/server"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/indexer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recon"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recovery"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain/mockusdc"
)

// Constants of the stack (r2-contract §1, §3.2).
const (
	network  = "eip155:31337"
	chainID  = 31337
	price    = 10_000
	funds    = 100_000_000 // 100 USDC minted to the agent
	deposit  = 20_000_000  // policy deposit_amount
	escrow   = 50_000_000  // policy escrow_max
	dailyMax = 50_000_000
	// deployerKey is anvil account #0 (public development key): it deployed
	// the token and mints.
	deployerKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
)

var (
	token    = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
	receiver = common.HexToAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906") // anvil #3, the hub's payTo
)

type env struct {
	rpcURL, hubURL, adminURL, adminToken, facilitatorToken, dbURL, restartCmd string
	requests                                                                  int
}

func loadEnv(t *testing.T) env {
	t.Helper()
	e := env{
		rpcURL: os.Getenv("E2E_BATCH_RPC_URL"), hubURL: strings.TrimSuffix(os.Getenv("E2E_BATCH_HUB_URL"), "/"),
		adminURL: strings.TrimSuffix(os.Getenv("E2E_BATCH_HUB_ADMIN_URL"), "/"), adminToken: os.Getenv("E2E_BATCH_HUB_ADMIN_TOKEN"),
		facilitatorToken: os.Getenv("E2E_BATCH_HUB_FACILITATOR_TOKEN"),
		dbURL:            os.Getenv("E2E_BATCH_DATABASE_URL"), restartCmd: os.Getenv("E2E_BATCH_RESTART_CMD"), requests: 1000,
	}
	if e.rpcURL == "" || e.hubURL == "" || e.adminURL == "" || e.adminToken == "" || e.dbURL == "" {
		t.Fatal("E2E_BATCH_RPC_URL, E2E_BATCH_HUB_URL, E2E_BATCH_HUB_ADMIN_URL, E2E_BATCH_HUB_ADMIN_TOKEN and " +
			"E2E_BATCH_DATABASE_URL are required (run `make e2e-batch`)")
	}
	if raw := os.Getenv("E2E_BATCH_REQUESTS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 2 {
			t.Fatalf("E2E_BATCH_REQUESTS = %q", raw)
		}
		e.requests = n
	}
	return e
}

// freshDatabase creates a database for this run on the compose server (the
// chain and the hub keep their state across runs; the gateway starts empty)
// and migrates it. It is dropped when the test passes and kept for
// inspection when it fails.
func freshDatabase(t *testing.T, base string) *pgxpool.Pool {
	t.Helper()
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("postgres: %v", err)
	}
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	name := "spendgate_e2ebatch_" + hex.EncodeToString(suffix[:])
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if t.Failed() {
			t.Logf("kept database %s for inspection", name)
		} else {
			_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		}
		_ = admin.Close(ctx)
	})
	t.Logf("gateway database %s", name)
	return pool
}

// stack is the gateway in this process plus clients for the chain and the hub.
type stack struct {
	env
	eth        *ethclient.Client
	pool       *pgxpool.Pool
	agent      agents.Agent
	apiKey     string
	wallet     common.Address
	asset      ledger.Asset
	gatewayURL string
	ix         *indexer.Indexer
	rc         *recon.Reconciler
	bs         *bscontract.BatchSettlement
	usdc       *mockusdc.MockUSDC3009
	http       *http.Client
}

func newStack(t *testing.T) *stack {
	t.Helper()
	ctx := t.Context()
	s := &stack{env: loadEnv(t), http: &http.Client{Timeout: 2 * time.Minute}}
	var err error
	if s.eth, err = ethclient.DialContext(ctx, s.rpcURL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.eth.Close)
	if id, err := s.eth.ChainID(ctx); err != nil || id.Int64() != chainID {
		t.Fatalf("chain id %v, %v", id, err)
	}
	// The gateway's startup check (cmd/gateway batchEnabled): the deployed
	// code is the pinned build.
	settlement, collector, err := bscontract.Runtimes()
	if err != nil {
		t.Fatal(err)
	}
	for addr, rt := range map[common.Address]bscontract.Runtime{channels.ContractAddress: settlement, channels.CollectorAddress: collector} {
		code, err := s.eth.CodeAt(ctx, addr, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Matches(code, big.NewInt(chainID)); err != nil {
			t.Fatalf("code at %s: %v", addr, err)
		}
	}
	if s.bs, err = bscontract.NewBatchSettlement(channels.ContractAddress, s.eth); err != nil {
		t.Fatal(err)
	}
	if s.usdc, err = mockusdc.NewMockUSDC3009(token, s.eth); err != nil {
		t.Fatal(err)
	}
	s.waitHubReady(t)

	s.pool = freshDatabase(t, s.dbURL)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s.wallet = crypto.PubkeyToAddress(key.PublicKey)
	agentKey, err := signer.ParsePrivateKey(hexutil.Encode(crypto.FromECDSA(key)))
	if err != nil {
		t.Fatal(err)
	}
	apiKey, hash, err := agents.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	s.apiKey = apiKey
	if s.agent, err = agents.Create(ctx, s.pool, "e2e-batch", hash, s.wallet); err != nil {
		t.Fatal(err)
	}
	s.asset = ledger.Asset{Network: network, Token: token}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	asset := config.Asset{Network: network, Address: strings.ToLower(token.Hex()), Decimals: 6,
		Domain: config.EIP712Domain{Name: "USDC", Version: "2"}}
	allow := config.Allowlist{asset}
	idem := &idempotency.Store{DB: s.pool}
	gw, err := gateway.New(gateway.Config{
		DB: s.pool,
		// The hub is on loopback over plain HTTP.
		Egress: egress.New(egress.Options{AllowHTTP: true, AllowAnyPort: true,
			AllowPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}),
		Policy:      requirements.Policy{Allowlist: allow, BatchSettlement: true},
		Signer:      &signer.Service{DB: s.pool, Keys: signer.NewKeyring(agentKey), Allowlist: allow},
		Idempotency: idem,
		Log:         log,
		Batch:       gateway.BatchConfig{Reader: s.eth},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: gw.Handler(), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s.gatewayURL = "http://" + ln.Addr().String()

	// As `spendgate serve` with INDEXER_ENABLED: the poller follows the
	// indexer's verified cursor.
	start := uint64(0)
	s.ix = &indexer.Indexer{
		DB: s.pool, Primary: indexer.Source{Name: "primary", Head: finality.FinalizedTag{Client: s.eth}, Chain: s.eth},
		Network: network, Tokens: []common.Address{token}, StartBlock: &start,
		RecordDeposits: true, BatchSettlement: true, Interval: 250 * time.Millisecond, Log: log,
	}
	poller := &finality.Poller{DB: s.pool, Head: s.ix, Halted: s.ix.Halted, Chain: s.eth, Network: network,
		Interval: 250 * time.Millisecond, Deposits: true, Log: log}
	rec := &recovery.Job{DB: s.pool, Idempotency: idem, Interval: time.Second, Log: log}
	bg, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 3)
	for _, run := range []func(context.Context) error{s.ix.Run, poller.Run, rec.Run} {
		go func() {
			if err := run(bg); err != nil && bg.Err() == nil {
				t.Errorf("background job stopped: %v", err)
			}
			done <- struct{}{}
		}()
	}
	t.Cleanup(func() {
		cancel()
		for range 3 {
			<-done
		}
	})
	s.rc = &recon.Reconciler{DB: s.pool, Network: network, Tokens: []common.Address{token}, Chain: s.eth,
		StuckMargin: time.Minute, PostGrace: time.Nanosecond}
	return s
}

func (s *stack) waitHubReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		resp, err := s.http.Get(s.hubURL + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("hub not ready: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// mine advances anvil by n blocks (finality = latest - 2 on the pinned anvil).
func (s *stack) mine(t *testing.T, n uint64) {
	t.Helper()
	if err := s.eth.Client().CallContext(t.Context(), nil, "anvil_mine", hexutil.EncodeUint64(n)); err != nil {
		t.Fatalf("anvil_mine: %v", err)
	}
}

// eventually polls cond until it holds; it mines a few blocks between
// attempts so the finalized head moves.
func (s *stack) eventually(t *testing.T, what string, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		ok, state := cond()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %s", what, state)
		}
		s.mine(t, 3)
		time.Sleep(300 * time.Millisecond)
	}
}

func (s *stack) mint(t *testing.T, amount int64) {
	t.Helper()
	k, err := crypto.HexToECDSA(deployerKey)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := bind.NewKeyedTransactorWithChainID(k, big.NewInt(chainID))
	if err != nil {
		t.Fatal(err)
	}
	opts.Context = t.Context()
	tx, err := s.usdc.Mint(opts, s.wallet, big.NewInt(amount))
	if err != nil {
		t.Fatal(err)
	}
	if r, err := bind.WaitMined(t.Context(), s.eth, tx); err != nil || r.Status != 1 {
		t.Fatalf("mint: %+v, %v", r, err)
	}
}

func (s *stack) putPolicy(t *testing.T, origin string, payTo common.Address) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"per_payment_max": strconv.Itoa(price), "daily_max": strconv.Itoa(dailyMax),
		"origins": []map[string]any{{"origin": origin, "pay_to": []string{payTo.Hex()}}},
		"batch_settlement": map[string]any{
			"enabled": true, "prefer": true, "deposit_amount": strconv.Itoa(deposit), "escrow_max": strconv.Itoa(escrow),
			"max_withdraw_delay_s": 3600,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rules, err := policy.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InTx(t.Context(), s.pool, func(tx pgx.Tx) error {
		_, err := policy.Put(t.Context(), tx, s.agent.ID, rules, "e2e-batch")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type fetchResult struct {
	status int
	header http.Header
	body   []byte
}

// fetch is the agent: POST /v1/fetch with its API key.
func (s *stack) fetch(t *testing.T, idemKey, target string) fetchResult {
	t.Helper()
	body, _ := json.Marshal(gateway.FetchRequest{URL: target})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.gatewayURL+"/v1/fetch", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.apiKey)
	req.Header.Set(gateway.HeaderIdempotencyKey, idemKey)
	resp, err := s.http.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", idemKey, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return fetchResult{status: resp.StatusCode, header: resp.Header, body: b}
}

func (s *stack) hubAdmin(t *testing.T, method, path string, body any, out any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, s.adminURL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.adminToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("hub %s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("hub %s %s: %v: %s", method, path, err, b)
	}
}

type hubChannel struct {
	ChannelID           string  `json:"channelId"`
	Ceiling             string  `json:"ceiling"`
	Charged             string  `json:"charged"`
	ClaimTarget         string  `json:"claimTarget"`
	OnchainBalance      *string `json:"onchainBalance"`
	OnchainTotalClaimed string  `json:"onchainTotalClaimed"`
	Sequence            int64   `json:"sequence"`
}

func (s *stack) hubChannel(t *testing.T, id string) hubChannel {
	t.Helper()
	var list []hubChannel
	s.hubAdmin(t, http.MethodGet, "/admin/channels", nil, &list)
	for _, c := range list {
		if strings.EqualFold(c.ChannelID, id) {
			return c
		}
	}
	t.Fatalf("hub has no channel %s", id)
	return hubChannel{}
}

type claimRow struct {
	ChannelID    string `json:"channelId"`
	TotalClaimed string `json:"totalClaimed"`
	MaxClaimable string `json:"maxClaimable"`
}

type hubTx struct {
	ID     int64      `json:"id"`
	Status string     `json:"status"`
	Hash   string     `json:"hash"`
	Rows   []claimRow `json:"rows"`
}

// claimTxsFor is the hub's claim transactions that include channel id.
func (s *stack) claimTxsFor(t *testing.T, id string) []hubTx {
	t.Helper()
	var txs []hubTx
	s.hubAdmin(t, http.MethodGet, "/admin/txs?kind=claim", nil, &txs)
	var out []hubTx
	for _, tx := range txs {
		for _, r := range tx.Rows {
			if strings.EqualFold(r.ChannelID, id) {
				out = append(out, tx)
				break
			}
		}
	}
	return out
}

func (s *stack) balance(t *testing.T, code string) *big.Int {
	t.Helper()
	v, err := ledger.Balance(t.Context(), s.pool, code, s.asset)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (s *stack) onlyChannel(t *testing.T) channels.Channel {
	t.Helper()
	list, err := channels.List(t.Context(), s.pool, s.agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("gateway channels = %d, want 1", len(list))
	}
	return list[0]
}

// budget sums the agent's budget rows over all periods.
func (s *stack) budget(t *testing.T) (spent, held *big.Int) {
	t.Helper()
	var sp, hd string
	if err := s.pool.QueryRow(t.Context(), `SELECT coalesce(sum(spent),0)::text, coalesce(sum(held),0)::text FROM budgets WHERE agent_id = $1`,
		s.agent.ID).Scan(&sp, &hd); err != nil {
		t.Fatal(err)
	}
	spent, _ = new(big.Int).SetString(sp, 10)
	held, _ = new(big.Int).SetString(hd, 10)
	return spent, held
}

func requireInt(t *testing.T, what string, got *big.Int, want int64) {
	t.Helper()
	if got == nil || got.Cmp(big.NewInt(want)) != 0 {
		t.Fatalf("%s = %v, want %d", what, got, want)
	}
}

func requireDec(t *testing.T, what, got string, want int64) {
	t.Helper()
	if got != strconv.FormatInt(want, 10) {
		t.Fatalf("%s = %s, want %d", what, got, want)
	}
}

// fundAndPolicy mints funds to the agent's fresh wallet, waits for the
// indexer to record the inflow, and stores the DoD policy for origin
// (default: the hub) paying payTo (default: the hub's receiver).
func (s *stack) fundAndPolicy(t *testing.T) { s.fundAndPolicyFor(t, s.hubURL, receiver) }

func (s *stack) fundAndPolicyFor(t *testing.T, origin string, payTo common.Address) {
	t.Helper()
	s.mint(t, funds)
	s.eventually(t, "the mint to be indexed as a deposit", func() (bool, string) {
		v, err := ledger.Available(t.Context(), s.pool, s.wallet, s.asset)
		return err == nil && v.Int64() == funds, fmt.Sprintf("available %v, %v", v, err)
	})
	s.putPolicy(t, origin, payTo)
}

// pay makes one paid request through the gateway and requires a 200 from
// the hub with its PAYMENT-RESPONSE.
func (s *stack) pay(t *testing.T, key string, i int) {
	t.Helper()
	res := s.fetch(t, key, fmt.Sprintf("%s/paid/item/%d", s.hubURL, i))
	if res.status != http.StatusOK || !bytes.Contains(res.body, []byte(`"ok":true`)) {
		t.Fatalf("request %d: status %d (%s), body %s", i, res.status, res.header.Get(gateway.HeaderError), res.body)
	}
	if res.header.Get(gateway.HeaderPaymentResponse) == "" {
		t.Fatalf("request %d: no PAYMENT-RESPONSE", i)
	}
}

// claimAndVerify checks the state before the claim (one final deposit; hub
// and gateway agree on the ceiling; vouchers held against the budget),
// claims once through the hub's admin API, lets the gateway book the
// finalized claim, and checks books == hub == chain and a clean recon.
// n is the number of paid intents, total what the hub charged.
func (s *stack) claimAndVerify(t *testing.T, n int, total int64) {
	t.Helper()
	ctx := t.Context()
	origin := s.hubURL
	ch := s.onlyChannel(t)
	id := ch.IDHex()
	t.Logf("channel %s", id)
	s.eventually(t, "the deposit to be final and indexed", func() (bool, string) {
		var nDeposits int
		var state string
		err := s.pool.QueryRow(ctx, `SELECT count(*), coalesce(max(state),'') FROM channel_deposits WHERE channel_id = $1`,
			ch.ID[:]).Scan(&nDeposits, &state)
		return err == nil && nDeposits == 1 && state == "deposited", fmt.Sprintf("%d deposits, state %q, %v", nDeposits, state, err)
	})
	ch = s.onlyChannel(t)
	requireInt(t, "deposit_final", ch.DepositFinal, deposit)
	requireInt(t, "signed_ceiling", ch.SignedCeiling, total)
	requireInt(t, "claimed (before)", ch.Claimed, 0)
	hc := s.hubChannel(t, id)
	requireDec(t, "hub ceiling", hc.Ceiling, total)
	requireDec(t, "hub charged", hc.Charged, total)
	requireInt(t, "escrow_held", s.balance(t, ledger.EscrowHeldAccount(ch.ID)), total)
	requireInt(t, "escrow", s.balance(t, ledger.EscrowAccount(ch.ID)), deposit-total)
	if spent, held := s.budget(t); spent.Sign() != 0 || held.Int64() != total {
		t.Fatalf("budget before claim: spent %s, held %s", spent, held)
	}
	before, err := s.bs.Channels(&bind.CallOpts{Context: ctx}, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	requireInt(t, "onchain balance (before)", before.Balance, deposit)
	if n := len(s.claimTxsFor(t, id)); n != 0 {
		t.Fatalf("claim transactions before the claim: %d", n)
	}

	// One claim through the hub's admin API.
	claimStart := time.Now()
	var report struct {
		Claims []struct {
			TxID   int64      `json:"txId"`
			TxHash string     `json:"txHash"`
			Status string     `json:"status"`
			Rows   []claimRow `json:"rows"`
		} `json:"claims"`
	}
	s.hubAdmin(t, http.MethodPost, "/admin/claim", map[string]any{"channelIds": []string{id}, "wait": true}, &report)
	if len(report.Claims) != 1 || report.Claims[0].Status != "mined" || len(report.Claims[0].Rows) != 1 {
		t.Fatalf("claim report: %+v", report)
	}
	claim := report.Claims[0]
	requireDec(t, "claim row totalClaimed", claim.Rows[0].TotalClaimed, total)
	t.Logf("claim tx %s (hub tx %d) mined in %s", claim.TxHash, claim.TxID, time.Since(claimStart).Round(time.Millisecond))
	rcpt, err := s.eth.TransactionReceipt(ctx, common.HexToHash(claim.TxHash))
	if err != nil || rcpt.Status != 1 {
		t.Fatalf("claim receipt: %+v, %v", rcpt, err)
	}
	it, err := s.bs.FilterClaimed(&bind.FilterOpts{Start: 0, Context: ctx}, [][32]byte{ch.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var claimed []*bscontract.BatchSettlementClaimed
	for it.Next() {
		claimed = append(claimed, it.Event)
	}
	if err := it.Error(); err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].Raw.TxHash != rcpt.TxHash {
		t.Fatalf("Claimed logs for the channel = %d, want exactly 1 (in %s)", len(claimed), claim.TxHash)
	}
	requireInt(t, "Claimed.newTotalClaimed", claimed[0].NewTotalClaimed, total)
	requireInt(t, "Claimed.claimAmount", claimed[0].ClaimAmount, total)
	// The hub's finality monitor moves a mined claim to "finalized" once its block
	// is at or below the finalized block.
	if txs := s.claimTxsFor(t, id); len(txs) != 1 || (txs[0].Status != "mined" && txs[0].Status != "finalized") {
		t.Fatalf("hub claim txs for the channel: %+v", txs)
	}

	// Final and indexed.
	s.eventually(t, "the claim to be final and booked", func() (bool, string) {
		c := s.onlyChannel(t)
		return c.Claimed.Int64() == total, fmt.Sprintf("claimed %s", c.Claimed)
	})

	// Books == chain == hub.
	after, err := s.bs.Channels(&bind.CallOpts{Context: ctx}, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	requireInt(t, "onchain balance", after.Balance, deposit)
	requireInt(t, "onchain totalClaimed", after.TotalClaimed, total)
	delta := new(big.Int).Sub(after.TotalClaimed, before.TotalClaimed)
	ch = s.onlyChannel(t)
	if ch.Claimed.Cmp(ch.SignedCeiling) > 0 {
		t.Fatalf("claimed %s > signed_ceiling %s", ch.Claimed, ch.SignedCeiling)
	}
	requireInt(t, "channels.claimed", ch.Claimed, total)
	requireInt(t, "channels.signed_ceiling", ch.SignedCeiling, total)
	expense := s.balance(t, ledger.ExpenseAccount(origin))
	hc = s.hubChannel(t, id)
	if expense.Cmp(delta) != 0 || hc.OnchainTotalClaimed != delta.String() || hc.ClaimTarget != delta.String() {
		t.Fatalf("gateway expense %s, hub claimed %s (target %s), onchain delta %s", expense, hc.OnchainTotalClaimed, hc.ClaimTarget, delta)
	}
	requireInt(t, "escrow", s.balance(t, ledger.EscrowAccount(ch.ID)), deposit-total)
	requireInt(t, "escrow_held", s.balance(t, ledger.EscrowHeldAccount(ch.ID)), 0)
	walletOnchain, err := s.usdc.BalanceOf(&bind.CallOpts{Context: ctx}, s.wallet)
	if err != nil {
		t.Fatal(err)
	}
	requireInt(t, "wallet balanceOf", walletOnchain, funds-deposit)
	requireInt(t, "ledger wallet", s.balance(t, ledger.WalletAccount(s.wallet)), funds-deposit)
	if tb, err := ledger.TrialBalance(ctx, s.pool, s.asset); err != nil || tb.Sign() != 0 {
		t.Fatalf("trial balance = %s, %v", tb, err)
	}
	if spent, held := s.budget(t); spent.Int64() != total || held.Sign() != 0 {
		t.Fatalf("budget after claim: spent %s, held %s", spent, held)
	}
	var nIntents, nSettled int
	if err := s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE state = 'settled') FROM payment_intents WHERE agent_id = $1`,
		s.agent.ID).Scan(&nIntents, &nSettled); err != nil {
		t.Fatal(err)
	}
	if nIntents != n || nSettled != n {
		t.Fatalf("intents %d, settled %d, want %d", nIntents, nSettled, n)
	}
	rep, err := s.rc.Run(ctx, recon.Window{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != "clean" || len(rep.Discrepancies) != 0 || !rep.BalancesChecked {
		t.Fatalf("recon: status %q, balances %v, %+v", rep.Status, rep.BalancesChecked, rep.Discrepancies)
	}
	if drift, err := budgets.Reconcile(ctx, s.pool, s.agent.ID); err != nil || len(drift) != 0 {
		t.Fatalf("budget drift: %v, %v", drift, err)
	}
	t.Logf("DoD: %d paid intents, 1 deposit, 1 claim tx %s; claimed %s = expense %s = hub %s = onchain delta %s; "+
		"wallet %s; escrow %s; recon run %d clean (cursor block %d)",
		n, claim.TxHash, ch.Claimed, expense, hc.OnchainTotalClaimed, delta, walletOnchain,
		s.balance(t, ledger.EscrowAccount(ch.ID)), rep.RunID, rep.Cursor.Number)
}

// TestBatch1000VouchersOneClaim is the R2 DoD: 1000 paid requests through
// the gateway to the hub's batch-settlement resource (one deposit, then
// vouchers), a hub restart in the middle, then exactly one claim
// transaction onchain; the gateway books exactly what was claimed, its
// ledger balances and matches the chain, and recon is clean.
func TestBatch1000VouchersOneClaim(t *testing.T) {
	s := newStack(t)
	n := s.requests
	total := int64(n) * price
	if total > deposit {
		t.Fatalf("E2E_BATCH_REQUESTS = %d does not fit one deposit", n)
	}
	s.fundAndPolicy(t)

	run := uuid.NewString()[:8]
	start := time.Now()
	var restartTook time.Duration
	for i := 1; i <= n; i++ {
		s.pay(t, fmt.Sprintf("e2e-batch-%s-%d", run, i), i)
		if i == n/2 && s.restartCmd != "" {
			// Accepted vouchers, nothing claimed yet: the hub restarts.
			t0 := time.Now()
			out, err := exec.CommandContext(t.Context(), "sh", "-c", s.restartCmd).CombinedOutput() // #nosec G204 -- test harness command from the Makefile
			if err != nil {
				t.Fatalf("restart hub: %v\n%s", err, out)
			}
			s.waitHubReady(t)
			restartTook = time.Since(t0)
			t.Logf("hub restarted after request %d (%s)", i, restartTook.Round(time.Millisecond))
		}
		if i%100 == 0 {
			t.Logf("%d/%d paid, %s", i, n, time.Since(start).Round(time.Millisecond))
		}
	}
	payTook := time.Since(start) - restartTook
	t.Logf("%d paid requests in %s (%.1f req/s without the restart)", n, payTook.Round(time.Millisecond), float64(n)/payTook.Seconds())
	s.claimAndVerify(t, n, total)
}

// TestBatchCorrective402 drives the corrective 402 against the real hub: the
// gateway loses the SDK client's channel cache (channels.sdk_state), so the
// client rebuilds its baseline from the chain (totalClaimed 0) and signs a
// voucher below what the hub has charged; the hub answers 402
// cumulative_amount_mismatch with its channel and voucher state, and the
// gateway re-signs once from it within the same request. The stale voucher
// raises no exposure (its ceiling is below the signed ceiling), and the
// books still match the claim.
func TestBatchCorrective402(t *testing.T) {
	s := newStack(t)
	s.fundAndPolicy(t)
	run := uuid.NewString()[:8]
	const before = 5
	for i := 1; i <= before; i++ {
		s.pay(t, fmt.Sprintf("corrective-%s-%d", run, i), i)
	}
	ch := s.onlyChannel(t)
	if _, err := s.pool.Exec(t.Context(), `UPDATE channels SET sdk_state = NULL WHERE id = $1`, ch.ID[:]); err != nil {
		t.Fatal(err)
	}
	s.pay(t, fmt.Sprintf("corrective-%s-%d", run, before+1), before+1)

	// Exactly one intent needed a second attempt. Attempt 1: the stale
	// voucher (onchain baseline + price); attempt 2: the hub's charged
	// amount + price.
	rows, err := s.pool.Query(t.Context(), `
		SELECT attempt, ceiling::text, increment::text FROM channel_vouchers
		WHERE intent_id IN (SELECT intent_id FROM channel_vouchers WHERE channel_id = $1 AND attempt = 2)
		ORDER BY attempt`, ch.ID[:])
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var attempt int
		var ceiling, increment string
		if err := rows.Scan(&attempt, &ceiling, &increment); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d:%s:%s", attempt, ceiling, increment))
	}
	rows.Close()
	want := []string{fmt.Sprintf("1:%d:0", price), fmt.Sprintf("2:%d:%d", (before+1)*price, price)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("vouchers of the corrected intent = %v, want %v", got, want)
	}
	s.claimAndVerify(t, before+1, (before+1)*price)
}

// TestHubAsFacilitatorForGoServer: the hub as the facilitator of an x402
// Go SDK resource server (batch-settlement server scheme with its own
// receiver authorizer, HTTPFacilitatorClient -> hub /verify, /settle),
// paid through the gateway. The seller's channel manager claims through the
// hub's /settle (claim with claimAuthorizerSignature) and sweeps with
// /settle (settle); the gateway books the claim from the chain.
func TestHubAsFacilitatorForGoServer(t *testing.T) {
	s := newStack(t)
	ctx := t.Context()
	authKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	auth := &testchain.Authorizer{Key: authKey, Addr: crypto.PubkeyToAddress(authKey.PublicKey)}
	payTo := freshAddress(t) // a fresh receiver: its token balance is the swept amount
	if s.facilitatorToken == "" {
		t.Fatal("E2E_BATCH_HUB_FACILITATOR_TOKEN is required: the hub serves /verify and /settle only with HUB_FACILITATOR_TOKEN")
	}
	fac := x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: s.hubURL, AuthProvider: bearer(s.facilitatorToken)})
	scheme := bsserver.NewBatchSettlementEvmScheme(payTo.Hex(), &bsserver.BatchSettlementEvmSchemeServerConfig{
		ReceiverAuthorizerSigner: auth, WithdrawDelay: 900,
	})
	routes := x402http.RoutesConfig{"GET /paid/*": {
		Accepts: x402http.PaymentOptions{{
			Scheme: batchsettlement.SchemeBatched, Network: network, PayTo: payTo.Hex(),
			Price: map[string]any{"amount": strconv.Itoa(price), "asset": strings.ToLower(token.Hex()),
				"extra": map[string]any{"name": "USDC", "version": "2"}},
			MaxTimeoutSeconds: 120,
		}},
		Description: "Go SDK seller, hub facilitator", MimeType: "application/json",
	}}
	resource := x402.Newx402ResourceServer(x402.WithFacilitatorClient(fac)).Register(network, scheme)
	server := x402http.Wrappedx402HTTPResourceServer(routes, resource)
	if err := server.Initialize(ctx); err != nil {
		t.Fatalf("seller initialize (hub /supported): %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /paid/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: nethttp.PaymentMiddlewareFromHTTPServer(server)(mux), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	origin := "http://" + ln.Addr().String()

	s.fundAndPolicyFor(t, origin, payTo)
	const n = 5
	run := uuid.NewString()[:8]
	for i := 1; i <= n; i++ {
		res := s.fetch(t, fmt.Sprintf("go-seller-%s-%d", run, i), fmt.Sprintf("%s/paid/item/%d", origin, i))
		if res.status != http.StatusOK {
			t.Fatalf("request %d: status %d (%s), body %s", i, res.status, res.header.Get(gateway.HeaderError), res.body)
		}
	}
	ch := s.onlyChannel(t)
	requireInt(t, "signed_ceiling", ch.SignedCeiling, n*price)

	manager := bsserver.NewBatchSettlementChannelManager(bsserver.ChannelManagerConfig{
		Scheme: scheme, Facilitator: fac, Receiver: payTo.Hex(), Token: token.Hex(), Network: network,
	})
	claims, err := manager.Claim(ctx, &bsserver.ClaimOptions{})
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim through the hub: %+v, %v", claims, err)
	}
	t.Logf("claim through hub /settle: %+v", claims[0])
	settled, err := manager.Settle(ctx)
	if err != nil {
		t.Fatalf("settle through the hub: %v", err)
	}
	t.Logf("settle through hub /settle: %+v", settled)
	st, err := s.bs.Channels(&bind.CallOpts{Context: ctx}, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	requireInt(t, "onchain totalClaimed", st.TotalClaimed, n*price)
	swept, err := s.usdc.BalanceOf(&bind.CallOpts{Context: ctx}, payTo)
	if err != nil {
		t.Fatal(err)
	}
	requireInt(t, "receiver balance after settle", swept, n*price)

	s.eventually(t, "the claim to be final and booked", func() (bool, string) {
		c := s.onlyChannel(t)
		return c.Claimed.Int64() == n*price, fmt.Sprintf("claimed %s", c.Claimed)
	})
	requireInt(t, "expense", s.balance(t, ledger.ExpenseAccount(origin)), n*price)
	requireInt(t, "escrow_held", s.balance(t, ledger.EscrowHeldAccount(ch.ID)), 0)
	if tb, err := ledger.TrialBalance(ctx, s.pool, s.asset); err != nil || tb.Sign() != 0 {
		t.Fatalf("trial balance = %s, %v", tb, err)
	}
	rep, err := s.rc.Run(ctx, recon.Window{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != "clean" || len(rep.Discrepancies) != 0 {
		t.Fatalf("recon: %q %+v", rep.Status, rep.Discrepancies)
	}
}

func freshAddress(t *testing.T) common.Address {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return crypto.PubkeyToAddress(k.PublicKey)
}

// bearer authenticates the SDK facilitator client to the hub's /verify and
// /settle (HUB_FACILITATOR_TOKEN).
type bearer string

func (b bearer) GetAuthHeaders(context.Context) (x402http.AuthHeaders, error) {
	h := map[string]string{"Authorization": "Bearer " + string(b)}
	return x402http.AuthHeaders{Verify: h, Settle: h, Supported: h}, nil
}
