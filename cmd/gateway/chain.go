package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/indexer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recon"
)

// headSource is where the finalized head comes from: the "finalized" tag,
// or latest - FINALITY_DEPTH on development chains without it.
func headSource(cfg config.Config, eth finality.HeaderReader, log *slog.Logger) finality.Head {
	if cfg.FinalityDepth > 0 {
		log.Warn("finality: using latest - depth instead of the finalized tag (development only)", "depth", cfg.FinalityDepth)
		return finality.LatestMinus{Client: eth, Depth: cfg.FinalityDepth}
	}
	return finality.FinalizedTag{Client: eth}
}

// dialRPC connects to an RPC and checks it serves the configured chain.
func dialRPC(ctx context.Context, cfg config.Config, rawURL string) (*rpcClient, error) {
	c, err := ethclient.DialContext(ctx, rawURL)
	if err != nil {
		return nil, fmt.Errorf("rpc: %w", redactURL(err, rawURL))
	}
	r := &rpcClient{c: c, url: rawURL}
	if err := checkChainID(ctx, r, cfg); err != nil {
		c.Close()
		return nil, err
	}
	return r, nil
}

func tokens(cfg config.Config) []common.Address {
	var out []common.Address
	for _, a := range cfg.Allowlist() {
		out = append(out, common.HexToAddress(a.Address))
	}
	return out
}

// newIndexer builds the indexer of the configured network over eth, with
// RPC_URL_QUORUM as the second source when set. The returned func closes
// the quorum connection.
func newIndexer(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, eth *rpcClient, log *slog.Logger) (*indexer.Indexer, func(), error) {
	silent := slog.New(slog.DiscardHandler)
	ix := &indexer.Indexer{
		DB:             pool,
		Primary:        indexer.Source{Name: "primary", Head: headSource(cfg, eth, silent), Chain: eth},
		Network:        string(cfg.Network),
		Tokens:         tokens(cfg),
		StartBlock:     cfg.Indexer.StartBlock,
		MaxRange:       cfg.Indexer.MaxRange,
		RecordDeposits: cfg.Indexer.RecordDeposits,
		// Also for `indexer run` with batch settlement off: channels opened
		// before keep being booked.
		BatchSettlement: true,
		Staging:         cfg.Indexer.Staging,
		StagingDepth:    cfg.Indexer.StagingDepth,
		StallAfter:      cfg.Indexer.StallAfter,
		Interval:        cfg.Indexer.Interval,
		Log:             log,
	}
	closeFn := func() {}
	if cfg.QuorumRPCURL != "" {
		q, err := dialRPC(ctx, cfg, cfg.QuorumRPCURL)
		if err != nil {
			return nil, nil, fmt.Errorf("quorum %w", err)
		}
		ix.Quorum = &indexer.Source{Name: "quorum", Head: headSource(cfg, q, silent), Chain: q}
		closeFn = q.c.Close
	}
	return ix, closeFn, nil
}

func indexerCommand(ctx context.Context, cfg config.Config, args []string, log *slog.Logger) error {
	if len(args) == 0 || args[0] != "run" {
		return errors.New("usage: spendgate indexer run [-once]")
	}
	fs := flag.NewFlagSet("indexer run", flag.ContinueOnError)
	once := fs.Bool("once", false, "index up to the current finalized head and exit")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if cfg.RPCURL == "" {
		return errors.New("RPC_URL is required")
	}
	return withDB(ctx, cfg, func(pool *pgxpool.Pool) error {
		eth, err := dialRPC(ctx, cfg, cfg.RPCURL)
		if err != nil {
			return err
		}
		defer eth.c.Close()
		ix, closeQuorum, err := newIndexer(ctx, cfg, pool, eth, log)
		if err != nil {
			return err
		}
		defer closeQuorum()
		if !*once {
			err := ix.Run(ctx)
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		st, err := ix.Tick(ctx)
		if err != nil {
			return err
		}
		log.Info("indexed", "network", cfg.Network, "finalized", st.Finalized, "cursor", st.Cursor,
			"events", st.Events, "deposits", st.Deposits, "staged", st.Staged, "staging_dropped", st.StagingDropped)
		return nil
	})
}

// errDiscrepancies: recon run found something (exit status 1, for cron).
var errDiscrepancies = errors.New("recon: discrepancies found")

// errStale: the indexer cursor was too old for the run to vouch for recent
// activity (exit status 1, for cron).
var errStale = errors.New("recon: stale: the indexer cursor block is older than RECON_MAX_CURSOR_LAG")

func reconCommand(ctx context.Context, cfg config.Config, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: spendgate recon run [-from X] [-to Y] | spendgate recon resolve -id N")
	}
	switch args[0] {
	case "run":
		fs := flag.NewFlagSet("recon run", flag.ContinueOnError)
		from := fs.String("from", "", "first block (number) or start time (RFC 3339, inclusive)")
		to := fs.String("to", "", "last block (number, inclusive) or end time (RFC 3339, exclusive); default: the indexer cursor")
		offline := fs.Bool("no-rpc", false, "skip the checks that read the chain (wallet balances, authorizationState)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		w, err := parseWindow(*from, *to)
		if err != nil {
			return err
		}
		return withDB(ctx, cfg, func(pool *pgxpool.Pool) error {
			r := &recon.Reconciler{DB: pool, Network: string(cfg.Network), Tokens: tokens(cfg),
				StuckMargin: cfg.ReconStuckMargin, PostGrace: cfg.ReconPostGrace, MaxCursorLag: cfg.ReconMaxCursorLag}
			if !*offline {
				if cfg.RPCURL == "" {
					return errors.New("RPC_URL is required (or -no-rpc)")
				}
				eth, err := dialRPC(ctx, cfg, cfg.RPCURL)
				if err != nil {
					return err
				}
				defer eth.c.Close()
				r.Chain = eth
			}
			return reconRun(ctx, r, w, stdout)
		})
	case "resolve":
		fs := flag.NewFlagSet("recon resolve", flag.ContinueOnError)
		id := fs.Int64("id", 0, "discrepancy id")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *id <= 0 {
			return errors.New("recon resolve: -id is required")
		}
		return withDB(ctx, cfg, func(pool *pgxpool.Pool) error {
			if err := recon.Resolve(ctx, pool, *id); err != nil {
				return err
			}
			_, err := fmt.Fprintf(stdout, "discrepancy %d resolved\n", *id)
			return err
		})
	default:
		return fmt.Errorf("unknown recon command %q (run, resolve)", args[0])
	}
}

// reconRun runs the reconciler and prints the JSON report; it fails with
// errDiscrepancies or errStale when the report is not clean.
func reconRun(ctx context.Context, r *recon.Reconciler, w recon.Window, stdout io.Writer) error {
	rep, err := r.Run(ctx, w)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		return err
	}
	if len(rep.Discrepancies) > 0 {
		return fmt.Errorf("%w: %d (run %d)", errDiscrepancies, len(rep.Discrepancies), rep.RunID)
	}
	if rep.Stale {
		return fmt.Errorf("%w: cursor block %d is %ds old (run %d)", errStale, rep.Cursor.Number, rep.CursorLag, rep.RunID)
	}
	return nil
}

// parseWindow reads -from / -to: both block numbers or both RFC 3339 times
// (either may be empty).
func parseWindow(from, to string) (recon.Window, error) {
	var w recon.Window
	blocks, times := false, false
	for _, b := range []struct {
		raw   string
		block **uint64
		time  **time.Time
	}{{from, &w.FromBlock, &w.FromTime}, {to, &w.ToBlock, &w.ToTime}} {
		raw := strings.TrimSpace(b.raw)
		if raw == "" {
			continue
		}
		if n, err := strconv.ParseUint(raw, 10, 64); err == nil {
			*b.block, blocks = &n, true
			continue
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return recon.Window{}, fmt.Errorf("recon: %q is neither a block number nor an RFC 3339 time", raw)
		}
		*b.time, times = &t, true
	}
	if blocks && times {
		return recon.Window{}, errors.New("recon: -from and -to must both be blocks or both be times")
	}
	if w.FromBlock != nil && w.ToBlock != nil && *w.FromBlock > *w.ToBlock {
		return recon.Window{}, errors.New("recon: -from is after -to")
	}
	if w.FromTime != nil && w.ToTime != nil && !w.FromTime.Before(*w.ToTime) {
		return recon.Window{}, errors.New("recon: -from is not before -to")
	}
	return w, nil
}
