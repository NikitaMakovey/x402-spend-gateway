package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/egress"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/indexer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recovery"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Gateway child process timings. The recovery job voids a hold left
// unsigned by a crash after recoveryAfter; a request whose process died
// keeps its idempotency lock for lockTimeout, then a retry takes it over.
const (
	recoveryAfter = 3 * time.Second
	lockTimeout   = 6 * time.Second
	tickInterval  = 250 * time.Millisecond
)

// demoAsset is MockUSDC3009 on the local anvil (deploy/e2e-batch/deploy.sh).
var demoAsset = config.Asset{Network: network, Address: strings.ToLower(tokenAddr.Hex()), Decimals: 6,
	Domain: config.EIP712Domain{Name: "USDC", Version: "2"}}

// runGateway is `demo gateway`: the spend gateway as `spendgate serve` wires
// it (agent API, indexer, finality poller on the indexer's verified
// cursor, recovery job), in its own process so the narrator can kill -9 it.
// Differences from serve, all demo-only: plain-HTTP egress to loopback
// sellers on any port, the anvil token in the allowlist, short recovery and
// lock timeouts, and the agent keys from DEMO_KEYS_FILE.
func runGateway() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dbURL, rpcURL, addr, keysFile := os.Getenv("DEMO_GATEWAY_DATABASE_URL"), os.Getenv("DEMO_RPC_URL"),
		os.Getenv("DEMO_GATEWAY_ADDR"), os.Getenv("DEMO_KEYS_FILE")
	if dbURL == "" || rpcURL == "" || addr == "" || keysFile == "" {
		return errors.New("gateway: DEMO_GATEWAY_DATABASE_URL, DEMO_RPC_URL, DEMO_GATEWAY_ADDR and DEMO_KEYS_FILE are required")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	keys, err := loadKeys(keysFile)
	if err != nil {
		return err
	}
	pool, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	eth, err := ethclient.DialContext(ctx, rpcURL)
	if err != nil {
		return err
	}
	defer eth.Close()

	allow := config.Allowlist{demoAsset}
	idem := &idempotency.Store{DB: pool, LockTimeout: lockTimeout}
	gw, err := gateway.New(gateway.Config{
		DB: pool,
		Egress: egress.New(egress.Options{AllowHTTP: true, AllowAnyPort: true,
			AllowPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}),
		Policy:      requirements.Policy{Allowlist: allow, BatchSettlement: true},
		Signer:      &signer.Service{DB: pool, Keys: signer.NewKeyring(keys...), Allowlist: allow},
		Idempotency: idem,
		Log:         log,
		Batch:       gateway.BatchConfig{Reader: eth},
	})
	if err != nil {
		return err
	}
	start := uint64(0)
	ix := &indexer.Indexer{
		DB: pool, Primary: indexer.Source{Name: "primary", Head: finality.FinalizedTag{Client: eth}, Chain: eth},
		Network: network, Tokens: []common.Address{tokenAddr}, StartBlock: &start,
		RecordDeposits: true, BatchSettlement: true, Interval: tickInterval, Log: log,
	}
	poller := &finality.Poller{DB: pool, Head: ix, Halted: ix.Halted, Chain: eth, Network: network,
		Interval: tickInterval, Deposits: true, Log: log}
	rec := &recovery.Job{DB: pool, After: recoveryAfter, Interval: time.Second, Idempotency: idem, Log: log}
	for name, run := range map[string]func(context.Context) error{"indexer": ix.Run, "poller": poller.Run, "recovery": rec.Run} {
		go func() {
			if err := run(ctx); err != nil && ctx.Err() == nil {
				log.Error("background job stopped", "job", name, "err", err)
			}
		}()
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	// Every answer names this process, so the narrator knows the gateway it
	// started is the one answering (not a stale one on the same port).
	pid, h := strconv.Itoa(os.Getpid()), gw.Handler()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(headerPID, pid)
		h.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("demo gateway listening", "addr", addr, "pid", os.Getpid(), "wallets", len(keys))
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// loadKeys reads one hex private key per line.
func loadKeys(path string) ([]signer.Key, error) {
	f, err := os.Open(path) // #nosec G304 G703 -- the demo writes this file itself (DEMO_KEYS_FILE)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var keys []signer.Key
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		k, err := signer.ParsePrivateKey(line)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, sc.Err()
}

// gatewayProc is the gateway child process, as seen by the narrator.
type gatewayProc struct {
	cmd  *exec.Cmd
	url  string
	done chan struct{}
}

// headerPID carries the demo gateway's process id on every answer.
const headerPID = "Demo-Gateway-Pid"

// startGateway starts `demo gateway` and waits until it answers /healthz
// itself (its pid in headerPID).
func startGateway(ctx context.Context, env []string, addr, logPath string) (*gatewayProc, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Fail fast, and say why, when something already listens there (an
	// orphaned gateway of an earlier run, say).
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("gateway address %s is taken (another demo gateway? set DEMO_GATEWAY_ADDR): %w", addr, err)
	}
	_ = ln.Close()
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- under DEMO_OUT
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, self, "gateway") // #nosec G204 -- this binary
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return nil, err
	}
	p := &gatewayProc{cmd: cmd, url: "http://" + addr, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		_ = logf.Close()
		close(p.done)
	}()
	deadline := time.Now().Add(30 * time.Second)
	want := strconv.Itoa(cmd.Process.Pid)
	for {
		select {
		case <-p.done:
			return nil, fmt.Errorf("gateway exited at start (see %s)", logPath)
		default:
		}
		resp, err := http.Get(p.url + "/healthz") // #nosec G107 -- loopback demo URL
		if err == nil {
			_ = resp.Body.Close()
			if got := resp.Header.Get(headerPID); got != want {
				p.kill()
				return nil, fmt.Errorf("%s/healthz answered by pid %q, not the gateway just started (pid %s)", p.url, got, want)
			}
			if resp.StatusCode == http.StatusOK {
				return p, nil
			}
		}
		if time.Now().After(deadline) {
			p.kill()
			return nil, fmt.Errorf("gateway not healthy after 30s (see %s)", logPath)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (p *gatewayProc) pid() int { return p.cmd.Process.Pid }

// kill is kill -9: no shutdown, no deferred cleanup, open transactions abort.
func (p *gatewayProc) kill() {
	_ = p.cmd.Process.Kill()
	<-p.done
}

// stop is a graceful shutdown (SIGTERM), falling back to kill.
func (p *gatewayProc) stop() {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		p.kill()
	}
}
