// Command gateway runs the x402 spend gateway (spendgate).
//
//	spendgate [serve] [-migrate]   agent API, finality poller, recovery job
//	spendgate migrate              apply the database migrations and exit
//	spendgate agent-create -name N register an agent paying from the signer wallet; prints its API key once
//	spendgate fund -amount A -ref R record a deposit into the signer wallet in the ledger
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
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recovery"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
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
	default:
		return fmt.Errorf("unknown command %q (serve, migrate, agent-create, fund)", cmd)
	}
}

func serve(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if cfg.RPCURL == "" {
		return errors.New("RPC_URL is required")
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
	gw, err := gateway.New(gateway.Config{
		DB:          pool,
		Egress:      egress.New(egress.Options{Ports: cfg.EgressPorts}),
		Policy:      requirements.Policy{Allowlist: allow, MaxTimeout: cfg.MaxTimeout},
		Signer:      signers,
		Idempotency: idem,
		Log:         log,
	})
	if err != nil {
		return err
	}

	var head finality.Head = finality.FinalizedTag{Client: eth}
	if cfg.FinalityDepth > 0 {
		log.Warn("finality: using latest - depth instead of the finalized tag (development only)", "depth", cfg.FinalityDepth)
		head = finality.LatestMinus{Client: eth, Depth: cfg.FinalityDepth}
	}
	poller := &finality.Poller{DB: pool, Head: head, Chain: eth, Network: string(cfg.Network), Interval: cfg.PollInterval, Log: log}
	rec := &recovery.Job{DB: pool, After: cfg.RecoveryAfter, Idempotency: idem, Log: log}
	go func() { _ = poller.Run(ctx) }()
	go func() { _ = rec.Run(ctx) }()

	// The agent API: plain HTTP, on loopback unless HTTP_ADDR says otherwise
	// (terminate TLS in front of it). The admin API (I3) gets its own
	// http.Server on a separate address, so agent keys can never reach it.
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           gw.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.HTTPAddr, "network", cfg.Network, "wallet", key.Address())
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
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
