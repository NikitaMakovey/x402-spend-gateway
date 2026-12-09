// Command ledgerbench measures the ledger's write throughput against
// Postgres (DATABASE_URL), through the same Go API and database triggers as
// the gateway: balanced double-entry transactions, the deferred balance
// check per (network, asset), append-only guards, hold-to-intent binding at
// COMMIT, and the wallet advisory lock that serializes holds per wallet.
//
// Modes:
//
//	cycle  each worker repeats: create an authorized intent (one transaction,
//	       not a posting), hold (posting 1), post + intent settled (posting
//	       2), as a payment does from reservation to finality;
//	fund   each worker records external deposits (one posting each), the
//	       indexer's path for inbound transfers. A deposit takes no wallet
//	       lock and reads no balance, so this is the ledger's raw write
//	       rate, not the hold path that limits payments.
//
// A posting is one ledger transaction (two entries). Workers spread over
// -wallets agents (worker i uses wallet i mod wallets); -wallets 1 makes every
// hold queue on one wallet lock. It prints postings per second (and, for
// cycle, payments per second: one hold and one post each) and the latency
// of each posting transaction.
//
// Wallets start empty unless -prefill N gives each N earlier one-unit
// deposits (loadtest/history), to check that a long-lived wallet holds as
// fast as a fresh one (the hold reads the balance projection, not the sum
// of the wallet's history).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/loadtest/history"
)

const origin = "https://bench.example"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ledgerbench:", err)
		os.Exit(1)
	}
}

type wallet struct {
	agent agents.Agent
	asset ledger.Asset
}

type result struct {
	postings int
	payments int
	lat      []time.Duration
	err      error
}

func run() error {
	mode := flag.String("mode", "cycle", "cycle (intent, hold, post) or fund (deposits)")
	workers := flag.Int("workers", 16, "concurrent workers (one connection each)")
	nWallets := flag.Int("wallets", 16, "agents/wallets the workers spread over")
	duration := flag.Duration("duration", 20*time.Second, "measured duration")
	warmup := flag.Duration("warmup", 3*time.Second, "unmeasured warm-up")
	prefill := flag.Int("prefill", 0, "earlier deposits (ledger history) per wallet before measuring")
	flag.Parse()
	if *mode != "cycle" && *mode != "fund" {
		return fmt.Errorf("-mode %q: cycle or fund", *mode)
	}
	if *workers < 1 || *nWallets < 1 || *prefill < 0 {
		return errors.New("-workers and -wallets must be at least 1, -prefill at least 0")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool, err := store.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		return err
	}

	// A fresh token per run: balances and accounts start empty (then
	// -prefill adds history).
	run := uuid.NewString()[:8]
	asset := ledger.Asset{Network: "eip155:31337", Token: common.BytesToAddress(crypto.Keccak256([]byte("ledgerbench " + run))[12:])}
	funds, _ := new(big.Int).SetString("1"+strings.Repeat("0", 30), 10)
	wallets := make([]wallet, *nWallets)
	for i := range wallets {
		_, hash, err := agents.NewAPIKey()
		if err != nil {
			return err
		}
		addr := common.BytesToAddress(crypto.Keccak256([]byte(fmt.Sprintf("%s-%d", run, i)))[12:])
		a, err := agents.Create(ctx, pool, fmt.Sprintf("ledgerbench-%s-%d", run, i), hash, addr)
		if err != nil {
			return err
		}
		wallets[i] = wallet{agent: a, asset: asset}
		if err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
			_, err := ledger.Fund(ctx, tx, ledger.FundRequest{Wallet: addr, Asset: asset, Amount: funds, ExternalRef: "bench:" + uuid.NewString()})
			return err
		}); err != nil {
			return err
		}
		if err := history.Prefill(ctx, pool, addr, asset, *prefill, fmt.Sprintf("bench-%s-%d", run, i)); err != nil {
			return err
		}
	}

	// Workers run through the warm-up; only postings that start while
	// measuring is set are counted.
	var (
		measuring atomic.Bool
		stopping  atomic.Bool
		done      sync.WaitGroup
	)
	results := make([]result, *workers)
	for w := range *workers {
		done.Go(func() {
			wl := wallets[w%len(wallets)]
			for !stopping.Load() && ctx.Err() == nil {
				counted := measuring.Load()
				n, lat, err := step(ctx, pool, *mode, wl)
				if err != nil {
					results[w].err = err
					return
				}
				if counted {
					results[w].postings += n
					if *mode == "cycle" && n == 2 {
						results[w].payments++
					}
					results[w].lat = append(results[w].lat, lat...)
				}
			}
		})
	}
	sleep(ctx, *warmup)
	measuring.Store(true)
	t0 := time.Now()
	sleep(ctx, *duration)
	measuring.Store(false)
	elapsed := time.Since(t0)
	stopping.Store(true)
	done.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}

	var total, payments int
	var lat []time.Duration
	for _, r := range results {
		if r.err != nil {
			return r.err
		}
		total += r.postings
		payments += r.payments
		lat = append(lat, r.lat...)
	}
	slices.Sort(lat)
	pct := func(p float64) time.Duration {
		if len(lat) == 0 {
			return 0
		}
		return lat[min(len(lat)-1, int(p*float64(len(lat))))]
	}
	fmt.Printf("ledgerbench mode=%s workers=%d wallets=%d prefill=%d duration=%s\n", *mode, *workers, *nWallets, *prefill,
		elapsed.Round(time.Millisecond))
	fmt.Printf("  postings: %d  (%.0f postings/s; 2 entries each)\n", total, float64(total)/elapsed.Seconds())
	if *mode == "cycle" {
		fmt.Printf("  payments: %d  (%.0f payments/s: intent, hold, post)\n", payments, float64(payments)/elapsed.Seconds())
	}
	fmt.Printf("  posting transaction latency: p50 %s  p95 %s  p99 %s  max %s\n",
		ms(pct(.50)), ms(pct(.95)), ms(pct(.99)), ms(pct(1)))
	return nil
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func ms(d time.Duration) string { return fmt.Sprintf("%.2fms", float64(d.Microseconds())/1000) }

// step runs one unit of work and returns the postings it made with the
// latency of each posting transaction.
func step(ctx context.Context, pool *pgxpool.Pool, mode string, w wallet) (int, []time.Duration, error) {
	if mode == "fund" {
		t := time.Now()
		err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
			_, err := ledger.Fund(ctx, tx, ledger.FundRequest{Wallet: w.agent.Wallet, Asset: w.asset, Amount: big.NewInt(1),
				ExternalRef: "bench:" + uuid.NewString()})
			return err
		})
		return 1, []time.Duration{time.Since(t)}, err
	}
	var in intents.Intent
	err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
		var err error
		in, err = intents.Create(ctx, tx, intents.New{
			AgentID: w.agent.ID, ResourceURL: origin + "/paid", Origin: origin, Scheme: "exact",
			Network: w.asset.Network, Asset: w.asset.Token, PayTo: common.HexToAddress("0xbeef"), Amount: big.NewInt(1000),
		})
		if err != nil {
			return err
		}
		return intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateAuthorized)
	})
	if err != nil {
		return 0, nil, err
	}
	t := time.Now()
	if err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := ledger.Hold(ctx, tx, ledger.HoldRequest{IntentID: in.ID, AgentID: w.agent.ID, Wallet: w.agent.Wallet,
			Asset: w.asset, Amount: in.Amount})
		return err
	}); err != nil {
		return 0, nil, fmt.Errorf("hold: %w", err)
	}
	holdLat := time.Since(t)
	t = time.Now()
	if err := store.InTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := ledger.Post(ctx, tx, ledger.PostRequest{IntentID: in.ID, Origin: origin,
			ExternalRef: "bench:" + in.ID.String()}); err != nil {
			return err
		}
		return intents.Transition(ctx, tx, in.ID, intents.StateAuthorized, intents.StateSettled)
	}); err != nil {
		return 1, []time.Duration{holdLat}, fmt.Errorf("post: %w", err)
	}
	return 2, []time.Duration{holdLat, time.Since(t)}, nil
}
