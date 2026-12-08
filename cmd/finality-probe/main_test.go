package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeSource struct {
	latest, finalized []Head
	err               error
}

func (f *fakeSource) Latest(context.Context) (Head, error) {
	h := f.latest[0]
	f.latest = f.latest[1:]
	return h, nil
}

func (f *fakeSource) Finalized(context.Context) (Head, error) {
	if f.err != nil {
		err := f.err
		f.err = nil
		return Head{}, err
	}
	h := f.finalized[0]
	f.finalized = f.finalized[1:]
	return h, nil
}

func TestSampleRecord(t *testing.T) {
	s := Sample{
		At:        time.Date(2026, 12, 9, 10, 0, 0, 0, time.FixedZone("CET", 3600)),
		ChainID:   137,
		Latest:    Head{Number: 1000, Time: 1_800_000_100},
		Finalized: Head{Number: 990, Time: 1_800_000_080},
	}
	want := []string{"2026-12-09T09:00:00Z", "137", "1000", "1800000100", "990", "1800000080", "10", "20"}
	if got := s.Record(); !slices.Equal(got, want) {
		t.Fatalf("record = %v, want %v", got, want)
	}

	// finalized ahead of latest (load-balanced RPC) yields a negative lag, not a wrap-around.
	s.Finalized = Head{Number: 1001, Time: 1_800_000_102}
	if got := s.Record(); got[6] != "-1" || got[7] != "-2" {
		t.Fatalf("lags = %s/%s, want -1/-2", got[6], got[7])
	}
}

func TestProbeWritesRowsAndSkipsErrors(t *testing.T) {
	src := &fakeSource{
		latest:    []Head{{100, 1000}, {102, 1004}},
		finalized: []Head{{90, 980}, {95, 990}},
		err:       errors.New("rpc down"),
	}
	var out, errs bytes.Buffer
	if err := probe(context.Background(), src, 80002, &out, &errs, true, time.Millisecond, 2); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&out).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || !slices.Equal(rows[0], header) {
		t.Fatalf("rows = %v", rows)
	}
	if rows[1][1] != "80002" || rows[1][6] != "10" || rows[2][7] != "14" {
		t.Fatalf("lags = %v / %v", rows[1], rows[2])
	}
	if errs.Len() == 0 {
		t.Fatal("sample error was not reported")
	}
}

func TestProbeAppendWithoutHeader(t *testing.T) {
	src := &fakeSource{latest: []Head{{5, 50}}, finalized: []Head{{5, 50}}}
	var out bytes.Buffer
	if err := probe(context.Background(), src, 137, &out, &bytes.Buffer{}, false, time.Millisecond, 1); err != nil {
		t.Fatal(err)
	}
	if rows, _ := csv.NewReader(&out).ReadAll(); len(rows) != 1 || rows[0][6] != "0" {
		t.Fatalf("rows = %v", rows)
	}
}

func TestCheckChainID(t *testing.T) {
	if err := checkChainID(big.NewInt(137), 137); err != nil {
		t.Fatal(err)
	}
	for _, got := range []*big.Int{big.NewInt(80002), nil, new(big.Int).Lsh(big.NewInt(1), 70)} {
		if err := checkChainID(got, 137); err == nil {
			t.Fatalf("chain id %v accepted for 137", got)
		}
	}
}

func TestCheckHeader(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := checkHeader(write("ok.csv", strings.Join(header, ",")+"\n")); err != nil {
		t.Fatal(err)
	}
	old := write("old.csv", "ts,latest_number,latest_ts,finalized_number,finalized_ts,lag_blocks,lag_seconds\n")
	if err := checkHeader(old); err == nil {
		t.Fatal("appending to a file with the old header was allowed")
	}
}
