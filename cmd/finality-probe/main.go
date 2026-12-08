// Command finality-probe samples an EVM RPC's latest and finalized heads and
// appends one CSV row per sample. Read-only; it collects data on Polygon PoS
// finality lag (milestones) for the write-up.
//
//	go run ./cmd/finality-probe -interval 10s -out finality.csv
//
// The RPC's eth_chainId must equal -chain-id (default 137); every row carries
// the chain id. finality*.csv is gitignored.
package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

// header is the CSV header row. lag_seconds is latest_ts - finalized_ts (block
// timestamps), not the wall-clock time a block takes to become finalized.
var header = []string{"ts", "chain_id", "latest_number", "latest_ts", "finalized_number", "finalized_ts", "lag_blocks", "lag_seconds"}

// Head is a block number and its timestamp (unix seconds).
type Head struct {
	Number uint64
	Time   uint64
}

// HeadSource returns the current latest and finalized heads.
type HeadSource interface {
	Latest(ctx context.Context) (Head, error)
	Finalized(ctx context.Context) (Head, error)
}

// Sample is one observation.
type Sample struct {
	At        time.Time
	ChainID   uint64
	Latest    Head
	Finalized Head
}

// Record renders the sample as a CSV row. Lags are signed: a load-balanced
// RPC can briefly serve a finalized head newer than the latest it reported.
func (s Sample) Record() []string {
	return []string{
		s.At.UTC().Format(time.RFC3339),
		strconv.FormatUint(s.ChainID, 10),
		strconv.FormatUint(s.Latest.Number, 10),
		strconv.FormatUint(s.Latest.Time, 10),
		strconv.FormatUint(s.Finalized.Number, 10),
		strconv.FormatUint(s.Finalized.Time, 10),
		strconv.FormatInt(int64(s.Latest.Number)-int64(s.Finalized.Number), 10), //nolint:gosec // block numbers fit in int64
		strconv.FormatInt(int64(s.Latest.Time)-int64(s.Finalized.Time), 10),     //nolint:gosec // unix seconds fit in int64
	}
}

// take reads finalized first, then latest, so latest is normally >= finalized.
func take(ctx context.Context, src HeadSource, chainID uint64, now time.Time) (Sample, error) {
	fin, err := src.Finalized(ctx)
	if err != nil {
		return Sample{}, fmt.Errorf("finalized: %w", err)
	}
	latest, err := src.Latest(ctx)
	if err != nil {
		return Sample{}, fmt.Errorf("latest: %w", err)
	}
	return Sample{At: now, ChainID: chainID, Latest: latest, Finalized: fin}, nil
}

// probe writes header (if writeHeader) and then one row per tick until ctx is
// done or count rows were written (count <= 0 means no limit). A failed
// sample is reported to errw and skipped.
func probe(ctx context.Context, src HeadSource, chainID uint64, out io.Writer, errw io.Writer, writeHeader bool, interval time.Duration, count int) error {
	w := csv.NewWriter(out)
	if writeHeader {
		if err := w.Write(header); err != nil {
			return err
		}
		w.Flush()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for written := 0; ; {
		s, err := take(ctx, src, chainID, time.Now())
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			_, _ = fmt.Fprintln(errw, "finality-probe:", err)
		} else {
			if err := w.Write(s.Record()); err != nil {
				return err
			}
			w.Flush()
			if err := w.Error(); err != nil {
				return err
			}
			written++
			if count > 0 && written >= count {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

type rpcSource struct{ c *ethclient.Client }

func (r rpcSource) Latest(ctx context.Context) (Head, error) { return r.head(ctx, nil) }

func (r rpcSource) Finalized(ctx context.Context) (Head, error) {
	return r.head(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
}

func (r rpcSource) head(ctx context.Context, n *big.Int) (Head, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	h, err := r.c.HeaderByNumber(ctx, n)
	if err != nil {
		return Head{}, err
	}
	return Head{Number: h.Number.Uint64(), Time: h.Time}, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "finality-probe:", err)
		os.Exit(1)
	}
}

func run() error {
	rpcURL := flag.String("rpc", "https://polygon-bor-rpc.publicnode.com", "JSON-RPC endpoint (Polygon PoS mainnet by default)")
	wantChain := flag.Uint64("chain-id", 137, "chain id the RPC must serve (137 = Polygon PoS mainnet, 80002 = Amoy)")
	interval := flag.Duration("interval", 10*time.Second, "sampling interval")
	outPath := flag.String("out", "finality.csv", "CSV file to append to ('-' for stdout)")
	count := flag.Int("count", 0, "stop after N rows (0 = run until interrupted)")
	flag.Parse()
	if *interval <= 0 {
		return errors.New("interval must be positive")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client, err := ethclient.DialContext(ctx, *rpcURL)
	if err != nil {
		return err
	}
	defer client.Close()

	id, err := client.ChainID(ctx)
	if err != nil {
		return fmt.Errorf("eth_chainId: %w", err)
	}
	if err := checkChainID(id, *wantChain); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "finality-probe: chain id %d, rpc %s\n", *wantChain, *rpcURL)

	out, writeHeader := io.Writer(os.Stdout), true
	if *outPath != "-" {
		f, err := os.OpenFile(*outPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if st.Size() > 0 {
			if err := checkHeader(*outPath); err != nil {
				return err
			}
		}
		out, writeHeader = f, st.Size() == 0
	}
	return probe(ctx, rpcSource{client}, *wantChain, out, os.Stderr, writeHeader, *interval, *count)
}

// checkChainID fails unless the RPC serves the expected chain, so a wrong
// -rpc cannot produce data that looks like another network's.
func checkChainID(got *big.Int, want uint64) error {
	if got == nil || !got.IsUint64() || got.Uint64() != want {
		return fmt.Errorf("rpc serves chain id %v, want %d (see -chain-id)", got, want)
	}
	return nil
}

// checkHeader refuses to append to a CSV written with a different header.
func checkHeader(path string) error {
	f, err := os.Open(path) //nolint:gosec // path is the operator's own -out flag
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	got, err := csv.NewReader(f).Read()
	if err != nil {
		return fmt.Errorf("%s: read header: %w", path, err)
	}
	if !slices.Equal(got, header) {
		return fmt.Errorf("%s: header %v does not match %v; use a new -out file", path, got, header)
	}
	return nil
}
