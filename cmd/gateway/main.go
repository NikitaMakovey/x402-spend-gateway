// Command gateway runs the x402 spend gateway (spendgate).
//
//	spendgate [serve] [-migrate]       agent API, admin API, finality poller, recovery job, indexer
//	spendgate migrate                  apply the database migrations and exit
//	spendgate admin-key-create -name N create an admin API key; prints it once
//	spendgate admin-key-list           list admin keys (names, ids, created, revoked)
//	spendgate admin-key-revoke -name N revoke the unrevoked admin key named N
//	spendgate budgets-reconcile        compare the budget and balance projections with the ledger; exit 1 on drift
//	spendgate agent-create -name N     register an agent paying from the signer wallet; prints its API key once
//	spendgate fund -amount A -ref R    record a deposit into the signer wallet in the ledger
//	spendgate indexer run [-once]      index the finalized chain (also part of serve, INDEXER_ENABLED)
//	spendgate recon run [-from X] [-to Y]   reconcile the ledger with the indexed chain; JSON report, exit 1 on discrepancies
//	spendgate recon resolve -id N      mark a discrepancy resolved
//
// The agent API (HTTP_ADDR) and the admin API (ADMIN_ADDR, used by
// cmd/spendctl) are separate listeners. Prometheus metrics are served at
// GET /metrics on the admin listener, or on a listener of their own when
// METRICS_ADDR is set, never on the agent listener; traces are exported
// over OTLP when the standard OTEL_* variables configure an endpoint.
//
// Configuration comes from the environment (see .env.example and
// internal/config).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/admin"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/indexer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recovery"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(os.Args[1:], os.Stdout, log); err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer, log *slog.Logger) error {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		migrate := fs.Bool("migrate", cfg.MigrateOnStart, "apply database migrations before serving (MIGRATE_ON_START)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		cfg.MigrateOnStart = *migrate
		return serve(ctx, cfg, log)
	case "migrate":
		pool, err := openDB(ctx, cfg)
		if err != nil {
			return err
		}
		defer pool.Close()
		if err := store.Migrate(ctx, pool); err != nil {
			return err
		}
		log.Info("migrations applied")
		return nil
	case "admin-key-create":
		fs := flag.NewFlagSet("admin-key-create", flag.ContinueOnError)
		name := fs.String("name", "", "operator name, recorded as decided_by / created_by")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return adminKeyCreate(ctx, cfg, *name, stdout)
	case "admin-key-list":
		return withDB(ctx, cfg, func(pool *pgxpool.Pool) error { return adminKeyList(ctx, pool, stdout) })
	case "admin-key-revoke":
		fs := flag.NewFlagSet("admin-key-revoke", flag.ContinueOnError)
		name := fs.String("name", "", "name of the admin key to revoke")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *name == "" {
			return errors.New("admin-key-revoke: -name is required")
		}
		return withDB(ctx, cfg, func(pool *pgxpool.Pool) error { return adminKeyRevoke(ctx, pool, *name, stdout, log) })
	case "budgets-reconcile":
		return withDB(ctx, cfg, func(pool *pgxpool.Pool) error { return budgetsReconcile(ctx, pool, stdout) })
	case "agent-create":
		fs := flag.NewFlagSet("agent-create", flag.ContinueOnError)
		name := fs.String("name", "", "agent name")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return agentCreate(ctx, cfg, *name, stdout)
	case "fund":
		fs := flag.NewFlagSet("fund", flag.ContinueOnError)
		amount := fs.String("amount", "", "deposit in atomic units (e.g. 1000000 = 1 USDC)")
		ref := fs.String("ref", "", "unique reference of the deposit, e.g. its transaction hash")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return fund(ctx, cfg, *amount, *ref, log)
	case "indexer":
		return indexerCommand(ctx, cfg, args, log)
	case "recon":
		return reconCommand(ctx, cfg, args, stdout)
	default:
		return fmt.Errorf("unknown command %q (serve, migrate, admin-key-create, admin-key-list, admin-key-revoke, "+
			"budgets-reconcile, agent-create, fund, indexer, recon)", cmd)
	}
}

func serve(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if cfg.RPCURL == "" {
		return errors.New("RPC_URL is required")
	}
	shutdownTracing, tracing, err := telemetry.SetupTracing(ctx, "spendgate", buildVersion())
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(sctx); err != nil {
			log.Warn("tracing shutdown", "err", err)
		}
	}()
	if tracing {
		log.Info("tracing: exporting spans over OTLP (OTEL_* environment)")
	}
	pool, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if cfg.MigrateOnStart {
		if err := store.Migrate(ctx, pool); err != nil {
			return err
		}
		log.Info("migrations applied")
	}
	key, err := loadKey(cfg)
	if err != nil {
		return err
	}
	ethc, err := ethclient.DialContext(ctx, cfg.RPCURL)
	if err != nil {
		return fmt.Errorf("rpc: %w", redactURL(err, cfg.RPCURL))
	}
	defer ethc.Close()
	eth := &rpcClient{c: ethc, url: cfg.RPCURL}
	if err := checkChainID(ctx, eth, cfg); err != nil {
		return err
	}

	allow := cfg.Allowlist()
	idem := &idempotency.Store{DB: pool}
	signers := &signer.Service{
		DB:        pool,
		Keys:      signer.NewKeyring(key),
		Allowlist: allow,
		MaxWindow: cfg.MaxTimeout,
	}
	batch, err := batchEnabled(ctx, cfg, eth, log)
	if err != nil {
		return err
	}
	gw, err := gateway.New(gateway.Config{
		DB:          pool,
		Egress:      egress.New(egress.Options{Ports: cfg.EgressPorts}),
		Policy:      requirements.Policy{Allowlist: allow, MaxTimeout: cfg.MaxTimeout, BatchSettlement: batch},
		Signer:      signers,
		Idempotency: idem,
		MandateTTL:  cfg.MandateTTL,
		Log:         log,
		Batch: gateway.BatchConfig{
			LeaseTimeout: cfg.Batch.LeaseTimeout, LeaseWait: cfg.Batch.LeaseWait, Reader: latestReader{eth},
		},
	})
	if err != nil {
		return err
	}
	adm, err := admin.New(admin.Config{DB: pool, Log: log, DefaultWallet: key.Address(), CanSign: signers.Has})
	if err != nil {
		return err
	}

	metrics := []prometheus.Collector{&telemetry.DBCollector{DB: pool, Log: log}}
	head := headSource(cfg, eth, log)
	// Deposits always: deposit authorizations signed while batch settlement
	// was on keep expiring after it is turned off (or its code check
	// fails), and must be voided back to the wallet (a no-op without
	// channel deposits).
	poller := &finality.Poller{DB: pool, Head: head, Chain: eth, Network: string(cfg.Network), Interval: cfg.PollInterval, Log: log,
		Deposits: true}
	rec := &recovery.Job{DB: pool, After: cfg.RecoveryAfter, Idempotency: idem, Log: log}
	if cfg.Indexer.Enabled {
		idx, closeQuorum, err := newIndexer(ctx, cfg, pool, eth, log)
		if err != nil {
			return err
		}
		defer closeQuorum()
		// I8: the poller settles and voids only on finalized blocks the
		// indexer has verified (the cursor block: same hash on every RPC,
		// quorum included), so nothing moves after a restart before the
		// first check, and nothing while the indexer is halted (the node's
		// finalized chain differs from the stored one, or the RPC quorum
		// disagrees).
		poller.Head = idx
		poller.Halted = idx.Halted
		metrics = append(metrics, &telemetry.ChainCollector{Network: string(cfg.Network), Status: chainStatus(idx)})
		go func() {
			if err := idx.Run(ctx); err != nil && ctx.Err() == nil {
				log.Error("ALERT indexer stopped; settlement is paused until it is investigated and restarted", "err", err)
			}
		}()
	} else {
		log.Warn("indexer disabled (INDEXER_ENABLED=false): no reconciliation data, deposits must be recorded with `spendgate fund`")
	}
	go func() { _ = poller.Run(ctx) }()
	go func() { _ = rec.Run(ctx) }()

	reg, err := telemetry.NewRegistry(metrics...)
	if err != nil {
		return err
	}
	servers := listeners(cfg, gw.Handler(), adm.Handler(), reg)
	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func() { errc <- srv.ListenAndServe() }()
	}
	if !config.IsLoopback(cfg.AdminAddr) {
		log.Warn("ADMIN_ADDR is not a loopback address: the admin API is plain HTTP; put a TLS-terminating proxy in front and restrict who can reach it",
			"admin_addr", cfg.AdminAddr)
	}
	if cfg.MetricsAddr != "" && !config.IsLoopback(cfg.MetricsAddr) {
		log.Warn("METRICS_ADDR is not a loopback address: /metrics is unauthenticated; restrict who can reach it",
			"metrics_addr", cfg.MetricsAddr)
	}
	log.Info("listening", "agent_addr", cfg.HTTPAddr, "admin_addr", cfg.AdminAddr, "metrics_addr", cfg.MetricsAddr,
		"network", cfg.Network, "wallet", key.Address())
	var serveErr error
	select {
	case serveErr = <-errc:
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil && serveErr == nil {
			serveErr = err
		}
	}
	return serveErr
}

// chainStatus adapts the indexer's health for the metrics collector.
func chainStatus(idx *indexer.Indexer) func() telemetry.ChainStatus {
	return func() telemetry.ChainStatus {
		st := idx.Status()
		return telemetry.ChainStatus{
			FinalizedNumber: st.HeadNumber, FinalizedTime: st.HeadTime, LastAdvance: st.LastAdvance,
			Cursor: st.Cursor, CursorLag: st.Lag, Halted: st.Halted != nil, Stalled: st.Stalled, Behind: st.Behind,
		}
	}
}

// buildVersion is the main module's version (a tag when built from one,
// "(devel)" otherwise), for the service.version resource attribute.
func buildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

// listeners builds the gateway's HTTP servers. Two listeners at least: the
// agent API and the admin API never share a port, so an agent key cannot
// even reach an admin route (I9). Both are plain HTTP on loopback by
// default; terminate TLS in front to expose them. Prometheus metrics are
// served on the admin listener, or on METRICS_ADDR alone when it is set;
// never on the agent listener.
func listeners(cfg config.Config, agentAPI, adminAPI http.Handler, reg *prometheus.Registry) []*http.Server {
	if cfg.MetricsAddr == "" {
		return []*http.Server{
			newServer(cfg.HTTPAddr, telemetry.AgentHandler(agentAPI)),
			newServer(cfg.AdminAddr, telemetry.AdminHandler(adminAPI, reg)),
		}
	}
	return []*http.Server{
		newServer(cfg.HTTPAddr, telemetry.AgentHandler(agentAPI)),
		newServer(cfg.AdminAddr, telemetry.AdminHandler(adminAPI, nil)),
		newServer(cfg.MetricsAddr, telemetry.MetricsHandler(reg)),
	}
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
}

func adminKeyCreate(ctx context.Context, cfg config.Config, name string, stdout io.Writer) error {
	if name == "" {
		return errors.New("admin-key-create: -name is required")
	}
	pool, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	k, secret, err := admin.CreateKey(ctx, pool, name)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "admin key %s (%s)\nadmin key (shown once): %s\n", k.Name, k.ID, secret)
	return err
}

func withDB(ctx context.Context, cfg config.Config, fn func(*pgxpool.Pool) error) error {
	pool, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	return fn(pool)
}

func adminKeyList(ctx context.Context, db store.DBTX, stdout io.Writer) error {
	keys, err := admin.ListKeys(ctx, db)
	if err != nil {
		return err
	}
	for _, k := range keys {
		revoked := "active"
		if k.RevokedAt != nil {
			revoked = "revoked " + k.RevokedAt.UTC().Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(stdout, "%s\t%s\tcreated %s\t%s\n", k.Name, k.ID, k.CreatedAt.UTC().Format(time.RFC3339), revoked); err != nil {
			return err
		}
	}
	return nil
}

func adminKeyRevoke(ctx context.Context, db store.DBTX, name string, stdout io.Writer, log *slog.Logger) error {
	if err := admin.RevokeKey(ctx, db, name); err != nil {
		if errors.Is(err, admin.ErrKeyNotFound) {
			return fmt.Errorf("admin-key-revoke: no unrevoked admin key named %q", name)
		}
		return err
	}
	log.Info("admin key revoked", "name", name)
	_, err := fmt.Fprintf(stdout, "admin key %s revoked\n", name)
	return err
}

// errDrift: budgets-reconcile found a difference (exit status 1).
var errDrift = errors.New("budgets-reconcile: a projection (budgets or account balances) differs from the ledger")

// It also checks the account balance projection (migration 00008) against
// the entries.
func budgetsReconcile(ctx context.Context, db store.DBTX, stdout io.Writer) error {
	drift, err := budgets.Reconcile(ctx, db, uuid.Nil)
	if err != nil {
		return err
	}
	for _, d := range drift {
		if _, err := fmt.Fprintln(stdout, d); err != nil {
			return err
		}
	}
	proj, err := ledger.CheckProjection(ctx, db, "")
	if err != nil {
		return err
	}
	for _, d := range proj {
		if _, err := fmt.Fprintln(stdout, d); err != nil {
			return err
		}
	}
	if len(drift)+len(proj) > 0 {
		return fmt.Errorf("%w (%d budget rows, %d balance rows)", errDrift, len(drift), len(proj))
	}
	_, err = fmt.Fprintln(stdout, "budgets and account balances match the ledger")
	return err
}

func openDB(ctx context.Context, cfg config.Config) (*pgxpool.Pool, error) {
	if cfg.DatabaseURL == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	return store.Open(ctx, cfg.DatabaseURL)
}

func loadKey(cfg config.Config) (*signer.PrivateKey, error) {
	switch {
	case cfg.SignerKeyFile != "":
		return signer.LoadKeyFile(cfg.SignerKeyFile)
	case cfg.SignerKeystoreFile != "":
		return signer.LoadKeystore(cfg.SignerKeystoreFile, cfg.SignerKeystorePasswordFile)
	default:
		return nil, errors.New("SIGNER_KEY_FILE or SIGNER_KEYSTORE_FILE is required")
	}
}

// rpcClient is the part of an ethclient the gateway uses. Every error has
// the RPC URL replaced by its scheme and host: provider URLs often carry an
// API key in the path or query, and net/http quotes the URL in its errors,
// which the poller logs on every failed tick.
type rpcClient struct {
	c   *ethclient.Client
	url string
}

func (r *rpcClient) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	h, err := r.c.HeaderByNumber(ctx, n)
	return h, redactURL(err, r.url)
}

func (r *rpcClient) CallContractAtHash(ctx context.Context, msg ethereum.CallMsg, hash common.Hash) ([]byte, error) {
	out, err := r.c.CallContractAtHash(ctx, msg, hash)
	return out, redactURL(err, r.url)
}

func (r *rpcClient) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	logs, err := r.c.FilterLogs(ctx, q)
	return logs, redactURL(err, r.url)
}

func (r *rpcClient) CallContract(ctx context.Context, msg ethereum.CallMsg, n *big.Int) ([]byte, error) {
	out, err := r.c.CallContract(ctx, msg, n)
	return out, redactURL(err, r.url)
}

func (r *rpcClient) CodeAt(ctx context.Context, a common.Address, n *big.Int) ([]byte, error) {
	out, err := r.c.CodeAt(ctx, a, n)
	return out, redactURL(err, r.url)
}

func (r *rpcClient) ChainID(ctx context.Context) (*big.Int, error) {
	id, err := r.c.ChainID(ctx)
	return id, redactURL(err, r.url)
}

// redactedError keeps the cause for errors.Is/As but prints the redacted text.
type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

// redactURL replaces every spelling of rawURL in err's text by
// scheme://host/<redacted>.
func redactURL(err error, rawURL string) error {
	if err == nil || rawURL == "" {
		return err
	}
	msg := err.Error()
	public := "<rpc>"
	spellings := []string{rawURL}
	if u, perr := url.Parse(rawURL); perr == nil {
		public = u.Scheme + "://" + u.Host + "/<redacted>"
		spellings = append(spellings, u.String(), u.Redacted())
		if u.RawQuery != "" {
			spellings = append(spellings, u.RawQuery)
		}
		if p := strings.Trim(u.EscapedPath(), "/"); p != "" {
			spellings = append(spellings, p)
		}
	}
	for _, s := range spellings {
		msg = strings.ReplaceAll(msg, s, public)
	}
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, cause: err}
}

func checkChainID(ctx context.Context, eth interface {
	ChainID(ctx context.Context) (*big.Int, error)
}, cfg config.Config,
) error {
	want, err := evm.GetEvmChainId(string(cfg.Network))
	if err != nil {
		return err
	}
	got, err := eth.ChainID(ctx)
	if err != nil {
		return fmt.Errorf("rpc: eth_chainId: %w", err)
	}
	if got.Cmp(want) != 0 {
		return fmt.Errorf("rpc: chain id %s, but NETWORK is %s", got, cfg.Network)
	}
	return nil
}

func agentCreate(ctx context.Context, cfg config.Config, name string, stdout io.Writer) error {
	if name == "" {
		return errors.New("agent-create: -name is required")
	}
	key, err := loadKey(cfg)
	if err != nil {
		return err
	}
	pool, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	apiKey, hash, err := agents.NewAPIKey()
	if err != nil {
		return err
	}
	a, err := agents.Create(ctx, pool, name, hash, key.Address())
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "agent %s (%s), wallet %s\nAPI key (shown once): %s\n", a.Name, a.ID, a.Wallet, apiKey)
	return err
}

func fund(ctx context.Context, cfg config.Config, amount, ref string, log *slog.Logger) error {
	v, ok := new(big.Int).SetString(amount, 10)
	if !ok || v.Sign() <= 0 {
		return errors.New("fund: -amount must be a positive integer")
	}
	if ref == "" {
		return errors.New("fund: -ref is required")
	}
	key, err := loadKey(cfg)
	if err != nil {
		return err
	}
	allow := cfg.Allowlist()
	if len(allow) != 1 {
		return fmt.Errorf("fund: %d assets on %s; expected one", len(allow), cfg.Network)
	}
	pool, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	asset := ledger.Asset{Network: string(cfg.Network), Token: common.HexToAddress(allow[0].Address)}
	err = store.InTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := ledger.Fund(ctx, tx, ledger.FundRequest{Wallet: key.Address(), Asset: asset, Amount: v, ExternalRef: "deposit:" + ref})
		return err
	})
	if err != nil {
		return err
	}
	log.Info("deposit recorded", "wallet", key.Address(), "amount", v, "ref", ref)
	return nil
}
