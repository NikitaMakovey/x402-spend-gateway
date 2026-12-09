package telemetry_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// slowDB answers every metrics query with no rows, the first one after
// delay (or when ctx ends), and counts the queries.
type slowDB struct {
	delay   time.Duration
	queries atomic.Int32
}

func (d *slowDB) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	delay := time.Duration(0)
	if d.queries.Add(1) == 1 {
		delay = d.delay
	}
	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return emptyRows{}, nil
}

// emptyRows is a result with no rows (the methods the collector does not
// call come from the nil embedded interface).
type emptyRows struct{ pgx.Rows }

func (emptyRows) Close()     {}
func (emptyRows) Err() error { return nil }
func (emptyRows) Next() bool { return false }

// A slow database neither blocks scrapes beyond MaxWait nor makes
// concurrent scrapes run the queries more than once.
func TestDBCollectorDoesNotBlockScrapes(t *testing.T) {
	db := &slowDB{delay: time.Second}
	c := &telemetry.DBCollector{DB: db, MinInterval: time.Hour, MaxWait: 20 * time.Millisecond}
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)

	start := time.Now()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := reg.Gather(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("8 concurrent scrapes took %s with a slow database, want about MaxWait", d)
	}
	// One refresh runs its queries one after another: only the first has
	// started yet, whatever the number of scrapes.
	if n := db.queries.Load(); n != 1 {
		t.Errorf("%d queries started by 8 concurrent scrapes, want 1", n)
	}
	// The refresh finishes in the background; the cache is then fresh for
	// MinInterval and scrapes start no more queries.
	deadline := time.Now().Add(5 * time.Second)
	for testutil.CollectAndCount(c, "spendgate_metrics_db_errors_total") != 1 || db.queries.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("refresh did not finish: %d queries", db.queries.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}
	before := db.queries.Load()
	if _, err := reg.Gather(); err != nil {
		t.Fatal(err)
	}
	if n := db.queries.Load(); n != before {
		t.Errorf("a scrape within MinInterval started %d queries", n-before)
	}
}

// A fast database is read on the scrape itself (MaxWait covers it): the
// value is fresh, not one interval old.
func TestDBCollectorFreshWhenFast(t *testing.T) {
	db := &slowDB{}
	c := &telemetry.DBCollector{DB: db, MinInterval: time.Nanosecond}
	for i := 1; i <= 3; i++ {
		testutil.CollectAndCount(c)
		if n := db.queries.Load(); n != int32(5*i) {
			t.Fatalf("after scrape %d: %d queries, want %d", i, n, 5*i)
		}
	}
}

func TestBatchSettlementState(t *testing.T) {
	telemetry.SetBatchSettlementState(telemetry.BatchCodeMismatch)
	for _, st := range []string{telemetry.BatchOff, telemetry.BatchOn, telemetry.BatchUnverified, telemetry.BatchCodeUnreadable, telemetry.BatchCodeMismatch} {
		want := 0.0
		if st == telemetry.BatchCodeMismatch {
			want = 1
		}
		if got := testutil.ToFloat64(telemetry.BatchSettlement.WithLabelValues(st)); got != want {
			t.Errorf("state %s = %v, want %v", st, got, want)
		}
	}
}
