package telemetry

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metric names and labels. Every label value comes from a closed set in the
// code (states, reasons, schemes, error codes, route patterns, kinds) or from
// configuration (network); nothing per agent, origin, URL or address.
var (
	// HTTPDuration: listener (agent, admin, metrics), route (ServeMux
	// pattern, e.g. "POST /v1/fetch", or "unmatched"), code (an HTTP status
	// net/http knows, or "other": /v1/fetch passes the seller's through).
	HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "spendgate_http_request_duration_seconds",
		Help:    "Duration of HTTP requests served by the gateway, by listener, route pattern and status code.",
		Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"listener", "route", "code"})

	// PolicyDenials: reason is a policy.Reason (closed set).
	PolicyDenials = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "spendgate_policy_denials_total",
		Help: "Payments refused by the spend policy, by reason.",
	}, []string{"reason"})

	// Payments: scheme (exact, batch-settlement); result: submitted (the
	// seller answered the paid request) or not_delivered (the send failed;
	// the signed payment may still settle).
	Payments = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "spendgate_payments_total",
		Help: "Signed payments sent to sellers, by scheme and result.",
	}, []string{"scheme", "result"})

	// FetchOutcomes: outcome is the Spendgate-Error code of the answer, or
	// "ok" for a seller answer passed through (paid or free).
	FetchOutcomes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "spendgate_fetch_outcomes_total",
		Help: "POST /v1/fetch answers, by gateway error code (ok = seller answer passed through).",
	}, []string{"outcome"})

	// FinalityResolutions: result is settled or voided (intents, and
	// expired unused channel deposits).
	FinalityResolutions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "spendgate_finality_resolutions_total",
		Help: "Intents and deposits resolved by the finality poller on finalized blocks.",
	}, []string{"result"})

	// ReconRuns: status is the recon run status (clean, discrepancies, stale, failed).
	ReconRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "spendgate_recon_runs_total",
		Help: "Reconciliation runs finished by this process, by status.",
	}, []string{"status"})

	// BatchSettlement: 1 for the state the startup check left
	// batch-settlement payments in (see SetBatchSettlementState), 0 for the
	// others.
	BatchSettlement = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "spendgate_batch_settlement_state",
		Help: "Batch-settlement channel payments: 1 for the current state (off, on, unverified, code_unreadable, code_mismatch).",
	}, []string{"state"})

	// BatchCorrectiveFailures: a seller's corrective 402 that was not paid;
	// reason overcharge (the seller reported the voucher it was just sent
	// as already charged: paying would pay the request twice, an ALERT) or
	// failed.
	BatchCorrectiveFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "spendgate_batch_corrective_failures_total",
		Help: "Corrective 402s of batch-settlement sellers that were not paid, by reason (overcharge, failed).",
	}, []string{"reason"})
)

// Batch-settlement states (spendgate_batch_settlement_state).
const (
	BatchOff            = "off"             // BATCH_SETTLEMENT_ENABLED=false
	BatchOn             = "on"              // contract code verified
	BatchUnverified     = "unverified"      // on, BATCH_SETTLEMENT_VERIFY_CODE=false
	BatchCodeUnreadable = "code_unreadable" // ALERT: disabled, eth_getCode failed
	BatchCodeMismatch   = "code_mismatch"   // ALERT: disabled, not the pinned build
)

// SetBatchSettlementState sets spendgate_batch_settlement_state to 1 for
// state and 0 for the other states.
func SetBatchSettlementState(state string) {
	for _, st := range []string{BatchOff, BatchOn, BatchUnverified, BatchCodeUnreadable, BatchCodeMismatch} {
		v := 0.0
		if st == state {
			v = 1
		}
		BatchSettlement.WithLabelValues(st).Set(v)
	}
}

// NewRegistry returns a registry with the process and Go runtime
// collectors, the package's counters and histograms, and extra.
func NewRegistry(extra ...prometheus.Collector) (*prometheus.Registry, error) {
	reg := prometheus.NewRegistry()
	cs := []prometheus.Collector{
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		HTTPDuration, PolicyDenials, Payments, FetchOutcomes, FinalityResolutions, ReconRuns,
		BatchSettlement, BatchCorrectiveFailures,
	}
	for _, c := range append(cs, extra...) {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// WithMetrics serves GET /metrics from reg in front of h (the admin API).
func WithMetrics(h http.Handler, reg *prometheus.Registry) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg, Timeout: 10 * time.Second}))
	mux.Handle("/", h)
	return mux
}

// Querier is the read surface of a pgx pool.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// DBCollector exports gauges aggregated from the database.
//
// The queries run in one background refresh at a time, at most once per
// MinInterval, each under QueryTimeout. A scrape that finds the cache stale
// starts a refresh (unless one is running) and waits for it up to MaxWait;
// if it is not done by then the scrape is answered from the previous
// result. So a slow database never makes scrapes queue on a mutex or run
// into the scrape timeout, and concurrent scrapes never run the queries
// twice. A failed query is logged, counted in
// spendgate_metrics_db_errors_total and its series are left out until the
// next refresh.
//
// Cost: each query is a GROUP BY over its whole table (payment_intents,
// ledger_transactions, unresolved recon_discrepancies, channels), run one
// after another on one pool connection. That is milliseconds up to a few
// hundred thousand rows; for larger ledgers raise MinInterval (and see the
// README's gaps: counters or a summary table would make it constant).
type DBCollector struct {
	DB           Querier
	MinInterval  time.Duration // default 10 s
	QueryTimeout time.Duration // default 5 s
	MaxWait      time.Duration // default 2 s
	Log          *slog.Logger

	mu         sync.Mutex
	last       time.Time
	cached     []prometheus.Metric
	refreshing chan struct{} // closed when the running refresh is done
	errs       prometheus.Counter
	once       sync.Once
}

var (
	descIntents = prometheus.NewDesc("spendgate_intents",
		"Payment intents by state (from the database).", []string{"state"}, nil)
	descLedger = prometheus.NewDesc("spendgate_ledger_transactions_total",
		"Ledger transactions (postings, two or more balanced entries each) by kind, from the append-only ledger.", []string{"kind"}, nil)
	descRecon = prometheus.NewDesc("spendgate_recon_open_discrepancies",
		"Unresolved reconciliation discrepancies by kind.", []string{"kind"}, nil)
	descChannels = prometheus.NewDesc("spendgate_channels",
		"Batch-settlement channels by network and status.", []string{"network", "status"}, nil)
	descChannelHeld = prometheus.NewDesc("spendgate_channel_held_units",
		"Channel holds: signed, unclaimed voucher ceilings covered by escrow (atomic token units, summed over tokens).", []string{"network"}, nil)
	descChannelEscrow = prometheus.NewDesc("spendgate_channel_escrow_units",
		"Channel escrow not promised to a seller (atomic token units, summed over tokens).", []string{"network"}, nil)
	descChannelClaimed = prometheus.NewDesc("spendgate_channel_claimed_units",
		"Finalized channel claims booked as expense (atomic token units, summed over tokens).", []string{"network"}, nil)
)

// dbQueries: one query per metric family; each row is (label..., value).
var dbQueries = []struct {
	desc  *prometheus.Desc
	typ   prometheus.ValueType
	sql   string
	nlab  int
	multi []*prometheus.Desc // extra value columns, for one query feeding several gauges
}{
	{desc: descIntents, typ: prometheus.GaugeValue, nlab: 1,
		sql: `SELECT state, count(*)::float8 FROM payment_intents GROUP BY state`},
	{desc: descLedger, typ: prometheus.CounterValue, nlab: 1,
		sql: `SELECT kind, count(*)::float8 FROM ledger_transactions GROUP BY kind`},
	{desc: descRecon, typ: prometheus.GaugeValue, nlab: 1,
		sql: `SELECT kind, count(*)::float8 FROM recon_discrepancies WHERE resolved_at IS NULL GROUP BY kind`},
	{desc: descChannels, typ: prometheus.GaugeValue, nlab: 2,
		sql: `SELECT network, status, count(*)::float8 FROM channels GROUP BY network, status`},
	{desc: descChannelHeld, typ: prometheus.GaugeValue, nlab: 1, multi: []*prometheus.Desc{descChannelEscrow, descChannelClaimed},
		sql: `SELECT network, coalesce(sum(held), 0)::float8, coalesce(sum(committed - claimed - held), 0)::float8,
		             coalesce(sum(claimed), 0)::float8
		      FROM (SELECT network, claimed, deposit_reserved - deposit_voided - refunded AS committed,
		                   greatest(0, least(signed_ceiling, deposit_reserved - deposit_voided - refunded) - claimed) AS held
		            FROM channels) c
		      GROUP BY network`},
}

// Describe implements prometheus.Collector.
func (c *DBCollector) Describe(ch chan<- *prometheus.Desc) {
	c.init()
	for _, q := range dbQueries {
		ch <- q.desc
		for _, d := range q.multi {
			ch <- d
		}
	}
	c.errs.Describe(ch)
}

func (c *DBCollector) init() {
	c.once.Do(func() {
		c.errs = prometheus.NewCounter(prometheus.CounterOpts{
			Name: "spendgate_metrics_db_errors_total",
			Help: "Failed database queries of the metrics collector.",
		})
	})
}

// Collect implements prometheus.Collector.
func (c *DBCollector) Collect(ch chan<- prometheus.Metric) {
	c.init()
	minInterval, maxWait := c.MinInterval, c.MaxWait
	if minInterval <= 0 {
		minInterval = 10 * time.Second
	}
	if maxWait <= 0 {
		maxWait = 2 * time.Second
	}
	c.mu.Lock()
	if c.refreshing == nil && (c.cached == nil || time.Since(c.last) >= minInterval) {
		done := make(chan struct{})
		c.refreshing = done
		go func() {
			ms := c.query()
			c.mu.Lock()
			c.cached, c.last, c.refreshing = ms, time.Now(), nil
			c.mu.Unlock()
			close(done)
		}()
	}
	wait := c.refreshing
	c.mu.Unlock()
	if wait != nil {
		t := time.NewTimer(maxWait)
		select {
		case <-wait:
		case <-t.C:
		}
		t.Stop()
	}
	c.mu.Lock()
	ms := c.cached
	c.mu.Unlock()
	for _, m := range ms {
		ch <- m
	}
	ch <- c.errs
}

func (c *DBCollector) query() []prometheus.Metric {
	timeout := c.QueryTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	out := []prometheus.Metric{}
	for _, q := range dbQueries {
		ms, err := c.queryOne(timeout, q.desc, q.typ, q.sql, q.nlab, q.multi)
		if err != nil {
			c.errs.Inc()
			if c.Log != nil {
				c.Log.Warn("metrics query failed", "metric", q.desc.String(), "err", err)
			}
			continue
		}
		out = append(out, ms...)
	}
	return out
}

func (c *DBCollector) queryOne(timeout time.Duration, desc *prometheus.Desc, typ prometheus.ValueType, sql string,
	nlab int, multi []*prometheus.Desc,
) ([]prometheus.Metric, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rows, err := c.DB.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []prometheus.Metric
	for rows.Next() {
		labels := make([]string, nlab)
		values := make([]float64, 1+len(multi))
		dest := make([]any, 0, nlab+len(values))
		for i := range labels {
			dest = append(dest, &labels[i])
		}
		for i := range values {
			dest = append(dest, &values[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for i, d := range append([]*prometheus.Desc{desc}, multi...) {
			m, err := prometheus.NewConstMetric(d, typ, values[i], labels...)
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

// ChainStatus is what the chain collector reads from the indexer.
type ChainStatus struct {
	FinalizedNumber uint64
	FinalizedTime   uint64 // block timestamp, Unix seconds; 0 if unknown
	LastAdvance     time.Time
	Cursor          uint64
	CursorLag       uint64 // blocks between the cursor and the finalized head
	Halted          bool
	Stalled         bool
	Behind          bool
}

// ChainCollector exports the indexer's view of the finalized chain, read at
// scrape time (no database or RPC call).
type ChainCollector struct {
	Network string
	Status  func() ChainStatus
	Now     func() time.Time
}

var (
	descFinalized = prometheus.NewDesc("spendgate_chain_finalized_block",
		"Latest finalized block number seen by the indexer.", []string{"network"}, nil)
	descFinalizedAge = prometheus.NewDesc("spendgate_chain_finalized_head_age_seconds",
		"Wall-clock time minus the finalized head's block timestamp (finality lag).", []string{"network"}, nil)
	descSinceAdvance = prometheus.NewDesc("spendgate_chain_finalized_head_unchanged_seconds",
		"Seconds since the finalized head last advanced (finality stall; ALERT after INDEXER_STALL_AFTER).", []string{"network"}, nil)
	descCursor = prometheus.NewDesc("spendgate_indexer_cursor_block",
		"Indexer cursor (last indexed finalized block).", []string{"network"}, nil)
	descCursorLag = prometheus.NewDesc("spendgate_indexer_cursor_lag_blocks",
		"Blocks between the finalized head and the indexer cursor.", []string{"network"}, nil)
	descHalted = prometheus.NewDesc("spendgate_indexer_halted",
		"1 if the indexer halted (finalized hash mismatch or RPC quorum disagreement; settlement paused).", []string{"network"}, nil)
	descStalled = prometheus.NewDesc("spendgate_indexer_finality_stalled",
		"1 if the finalized head has not advanced for INDEXER_STALL_AFTER.", []string{"network"}, nil)
	descBehind = prometheus.NewDesc("spendgate_indexer_behind",
		"1 if the cursor has stayed below the finalized head for INDEXER_STALL_AFTER.", []string{"network"}, nil)
)

// Describe implements prometheus.Collector.
func (c *ChainCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descFinalized, descFinalizedAge, descSinceAdvance, descCursor, descCursorLag,
		descHalted, descStalled, descBehind} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c *ChainCollector) Collect(ch chan<- prometheus.Metric) {
	st := c.Status()
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	gauge := func(d *prometheus.Desc, v float64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, c.Network)
	}
	b := func(v bool) float64 {
		if v {
			return 1
		}
		return 0
	}
	gauge(descHalted, b(st.Halted))
	gauge(descStalled, b(st.Stalled))
	gauge(descBehind, b(st.Behind))
	if st.FinalizedNumber == 0 {
		return // no finalized head read yet
	}
	gauge(descFinalized, float64(st.FinalizedNumber))
	gauge(descCursor, float64(st.Cursor))
	gauge(descCursorLag, float64(st.CursorLag))
	if st.FinalizedTime > 0 {
		gauge(descFinalizedAge, now.Sub(time.Unix(int64(st.FinalizedTime), 0)).Seconds()) // #nosec G115 -- block timestamps fit in int64
	}
	if !st.LastAdvance.IsZero() {
		gauge(descSinceAdvance, now.Sub(st.LastAdvance).Seconds())
	}
}
