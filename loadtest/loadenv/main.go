// Command loadenv runs the gateway for load tests, with no chain at all.
//
// It starts, in one process:
//
//   - the spend gateway's agent API (LOAD_GATEWAY_ADDR) and admin API with
//     /metrics (LOAD_ADMIN_ADDR), wired as in `spendgate serve`: Postgres
//     (DATABASE_URL), policy, ledger holds, idempotency, the signer, the
//     egress client, tracing (OTEL_* environment) and metrics;
//   - a demo seller (examples/seller, the SDK middleware) charging -price for
//     GET /paid;
//   - a mock facilitator (internal/mockfacilitator): the SDK `exact`
//     facilitator with real signature checks and an in-memory "chain".
//
// It registers -agents agents, each with its own wallet key, funded in the
// ledger and with an open policy for the seller, and writes the gateway URL,
// the seller URL and the agent API keys to -out (JSON, mode 0600) for k6.
// Wallets start with one deposit; -history N adds N earlier deposits to each
// (loadtest/history), to measure long-lived wallets (a hold reads the
// balance projection, so history should not slow it down).
// The finality poller, the indexer and the recovery job do not run: intents
// stay submitted and their holds stay held (nothing settles without a
// chain), which the unlimited policy and funding absorb.
//
// Test-only egress options are used (plain http, loopback seller, any port).
// Never point anything real at it: the keys are generated per run and the
// facilitator settles nothing.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	_ "net/http/pprof" // #nosec G108 -- only with -pprof, on the address given
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	x402http "github.com/x402-foundation/x402/go/v2/http"

	"github.com/NikitaMakovey/x402-spend-gateway/examples/seller"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/admin"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mockfacilitator"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
	"github.com/NikitaMakovey/x402-spend-gateway/loadtest/history"
)

// The load-test asset: a local chain id, no RPC behind it.
var asset = config.Asset{
	Network: "eip155:31337",
	Address: "0x00000000000000000000000000000000000a55e7",
	Domain:  config.EIP712Domain{Name: "USD Coin", Version: "2"},
}

var payTo = common.HexToAddress("0x000000000000000000000000000000000000beef")

var ledgerAsset = ledger.Asset{Network: string(asset.Network), Token: common.HexToAddress(asset.Address)}

// Env is what loadenv writes for the k6 scripts.
type Env struct {
	GatewayURL string   `json:"gateway_url"`
	AdminURL   string   `json:"admin_url"`
	SellerURL  string   `json:"seller_url"`
	Price      string   `json:"price"`
	AgentKeys  []string `json:"agent_keys"`
	RunID      string   `json:"run_id"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "loadenv:", err)
		os.Exit(1)
	}
}

func run() error {
	nAgents := flag.Int("agents", 100, "agents to register (each with its own wallet)")
	addr := flag.String("addr", env("LOAD_GATEWAY_ADDR", "127.0.0.1:18080"), "agent API listen address")
	adminAddr := flag.String("admin-addr", env("LOAD_ADMIN_ADDR", "127.0.0.1:18081"), "admin API (and /metrics) listen address")
	price := flag.String("price", "1000", "seller price in atomic units")
	out := flag.String("out", "loadtest/out/env.json", "where to write the k6 environment")
	logFile := flag.String("log", "loadtest/out/gateway.log", "gateway log (JSON, info level, as in serve)")
	pprofAddr := flag.String("pprof", "", "serve net/http/pprof on this loopback address (e.g. 127.0.0.1:6060)")
	hist := flag.Int("history", 0, "earlier deposits (ledger history) per agent wallet")
	flag.Parse()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	if *nAgents < 1 || *hist < 0 {
		return errors.New("-agents must be at least 1, -history at least 0")
	}

	if *pprofAddr != "" {
		_, closePprof, err := listen(*pprofAddr, http.DefaultServeMux) // net/http/pprof registers there
		if err != nil {
			return err
		}
		defer closePprof()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownTracing, tracing, err := telemetry.SetupTracing(ctx, "spendgate-loadenv", "(devel)")
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	if err := os.MkdirAll(filepath.Dir(*logFile), 0o750); err != nil {
		return err
	}
	lf, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- operator-chosen path
	if err != nil {
		return err
	}
	defer func() { _ = lf.Close() }()
	log := slog.New(slog.NewJSONHandler(lf, nil))

	pool, err := store.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		return err
	}

	// Mock facilitator and seller on loopback.
	fac, facSigner, err := mockfacilitator.New(asset.Network, common.HexToAddress(asset.Address))
	if err != nil {
		return err
	}
	facURL, closeFac, err := listen("127.0.0.1:0", mockfacilitator.Handler(fac))
	if err != nil {
		return err
	}
	defer closeFac()
	sh, err := seller.NewHandler(ctx, seller.Config{Asset: asset, PayTo: payTo.Hex(), Amount: *price,
		Facilitator: x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: facURL})})
	if err != nil {
		return err
	}
	sellerURL, closeSeller, err := listen("127.0.0.1:0", sh)
	if err != nil {
		return err
	}
	defer closeSeller()
	origin := strings.TrimSuffix(sellerURL, "/")

	// Agents, wallets, funding and policies.
	runID := uuid.NewString()[:8]
	start := time.Now()
	keys, apiKeys, err := registerAgents(ctx, pool, *nAgents, runID, origin)
	if err != nil {
		return err
	}
	fmt.Printf("loadenv: %d agents registered in %s (run %s)\n", *nAgents, time.Since(start).Round(time.Millisecond), runID)
	if *hist > 0 {
		start = time.Now()
		for i, k := range keys {
			if err := history.Prefill(ctx, pool, k.Address(), ledgerAsset, *hist, fmt.Sprintf("load-%s-%d", runID, i)); err != nil {
				return err
			}
		}
		fmt.Printf("loadenv: %d deposits of history per wallet added in %s\n", *hist, time.Since(start).Round(time.Millisecond))
	}

	allow := config.Allowlist{asset}
	signers := &signer.Service{DB: pool, Keys: signer.NewKeyring(keys...), Allowlist: allow}
	gw, err := gateway.New(gateway.Config{
		DB: pool,
		Egress: egress.New(egress.Options{AllowHTTP: true, AllowAnyPort: true,
			AllowPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}),
		Policy:      requirements.Policy{Allowlist: allow},
		Signer:      signers,
		Idempotency: &idempotency.Store{DB: pool},
		Log:         log,
	})
	if err != nil {
		return err
	}
	adm, err := admin.New(admin.Config{DB: pool, Log: log, DefaultWallet: keys[0].Address(), CanSign: signers.Has})
	if err != nil {
		return err
	}
	reg, err := telemetry.NewRegistry(&telemetry.DBCollector{DB: pool, Log: log})
	if err != nil {
		return err
	}
	gwURL, closeGW, err := listen(*addr, telemetry.AgentHandler(gw.Handler()))
	if err != nil {
		return err
	}
	defer closeGW()
	admURL, closeAdm, err := listen(*adminAddr, telemetry.AdminHandler(adm.Handler(), reg))
	if err != nil {
		return err
	}
	defer closeAdm()

	if err := writeEnv(*out, Env{GatewayURL: gwURL, AdminURL: admURL, SellerURL: sellerURL + seller.PaidPath, Price: *price,
		AgentKeys: apiKeys, RunID: runID}); err != nil {
		return err
	}
	fmt.Printf("loadenv: gateway %s, admin %s (/metrics), seller %s, mock facilitator %s, tracing %v\n",
		gwURL, admURL, sellerURL, facURL, tracing)
	fmt.Printf("loadenv: wrote %s; ready\n", *out)

	<-ctx.Done()
	fmt.Printf("loadenv: stopping; mock facilitator settled %d payments\n", facSigner.Settled.Load())
	return printIntents(pool, runID)
}

func registerAgents(ctx context.Context, pool *pgxpool.Pool, n int, runID, origin string) ([]signer.Key, []string, error) {
	unlimited := strings.Repeat("9", 30)
	raw, err := json.Marshal(map[string]any{
		"per_payment_max": unlimited, "daily_max": unlimited,
		"origins": []map[string]any{{"origin": origin, "pay_to": []string{payTo.Hex()}}},
	})
	if err != nil {
		return nil, nil, err
	}
	rules, err := policy.Parse(raw)
	if err != nil {
		return nil, nil, err
	}
	funds, _ := new(big.Int).SetString("1"+strings.Repeat("0", 24), 10)
	keys := make([]signer.Key, 0, n)
	apiKeys := make([]string, 0, n)
	for i := range n {
		k, err := newKey()
		if err != nil {
			return nil, nil, err
		}
		apiKey, hash, err := agents.NewAPIKey()
		if err != nil {
			return nil, nil, err
		}
		err = store.InTx(ctx, pool, func(tx pgx.Tx) error {
			a, err := agents.Create(ctx, tx, fmt.Sprintf("load-%s-%04d", runID, i), hash, k.Address())
			if err != nil {
				return err
			}
			if _, err := ledger.Fund(ctx, tx, ledger.FundRequest{
				Wallet: k.Address(), Asset: ledgerAsset,
				Amount: funds, ExternalRef: "loadtest:" + runID + ":" + a.ID.String(),
			}); err != nil {
				return err
			}
			_, err = policy.Put(ctx, tx, a.ID, rules, "loadenv")
			return err
		})
		if err != nil {
			return nil, nil, fmt.Errorf("agent %d: %w", i, err)
		}
		keys = append(keys, k)
		apiKeys = append(apiKeys, apiKey)
	}
	return keys, apiKeys, nil
}

func newKey() (*signer.PrivateKey, error) {
	k, err := crypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	return signer.ParsePrivateKey(hexutil.Encode(crypto.FromECDSA(k)))
}

// listen serves h on addr until the returned close is called and returns
// the base URL.
func listen(addr string, h http.Handler) (string, func(), error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}, nil
}

func writeEnv(path string, e Env) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path) // the Makefile waits for the file: write it whole
}

// printIntents summarizes this run's intents by state.
func printIntents(pool *pgxpool.Pool, runID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := pool.Query(ctx, `
		SELECT i.state, count(*) FROM payment_intents i JOIN agents a ON a.id = i.agent_id
		WHERE a.name LIKE $1 GROUP BY i.state ORDER BY i.state`, "load-"+runID+"-%")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int64
		if err := rows.Scan(&state, &n); err != nil {
			return err
		}
		fmt.Printf("loadenv: intents %s = %d\n", state, n)
	}
	return rows.Err()
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
