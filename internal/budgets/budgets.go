// Package budgets is the per-agent, per-UTC-day projection of the ledger that
// the spend policy is evaluated against.
//
// Two tables hold it: budgets (agent, day: spent, held, limit) and
// counterparty_usage (agent, day, origin: spent, held, limit). The
// application never writes spent or held. A trigger on ledger_transactions
// (migration 00005) moves them in the same database transaction as every
// hold, post and void of an intent that has a budget period:
//
//	hold: held += amount
//	post: held -= amount, spent += amount
//	void: held -= amount
//
// so the projection cannot drift from the ledger, and Reconcile proves it.
// CHECK spent + held <= limit_amount on both tables, and the trigger's check
// of every hold against the agent's active policy (IsBackstop), are the
// database backstop of invariant I2.
//
// Lock order: Lock takes the budget row, then the counterparty row, with
// SELECT ... FOR UPDATE; the projection trigger updates them in the same
// order. Concurrent reservations for one agent therefore serialize on the
// budget row and each one evaluates the policy against the usage committed
// by the previous one.
package budgets

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Period returns the budget period of t: its UTC date at midnight UTC.
func Period(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func date(t time.Time) string { return Period(t).Format(time.DateOnly) }

// IsBackstop reports whether err is the database refusing a hold that the
// policy evaluation should have denied: spent + held above a stored limit
// (budgets_within_limit, counterparty_usage_within_limit), or the hold
// breaking the agent's active policy (budgets_policy: a policy version that
// is no longer active, an unpinned payTo, a per-payment, daily or origin
// limit, or the mandate threshold without an approved mandate). It is the
// database side of I2; payments.Reserve turns it into a denial.
func IsBackstop(err error) bool {
	return store.IsConstraint(err, store.CodeCheckViolation, "budgets_within_limit") ||
		store.IsConstraint(err, store.CodeCheckViolation, "counterparty_usage_within_limit") ||
		store.IsConstraint(err, store.CodeCheckViolation, "budgets_policy")
}

// Lock creates the agent's budget row for the period and the counterparty row
// for origin if they do not exist, locks both (budget first), refreshes their
// limits from the active policy, and returns the usage to evaluate against.
// dailyMax is the policy's daily_max; originMax its origin daily_max, or nil.
// A stored limit never drops below spent + held: a limit lowered mid-day
// blocks new holds, it does not invalidate the ones already made.
func Lock(ctx context.Context, tx pgx.Tx, agentID uuid.UUID, period time.Time, dailyMax *big.Int,
	origin string, originMax *big.Int,
) (policy.Usage, error) {
	if dailyMax == nil || dailyMax.Sign() < 0 {
		return policy.Usage{}, errors.New("budgets: daily limit must be non-negative")
	}
	day := date(period)
	var u policy.Usage
	var spent, held pgtype.Numeric
	if _, err := tx.Exec(ctx, `
		INSERT INTO budgets (agent_id, period_start, limit_amount) VALUES ($1, $2, $3)
		ON CONFLICT (agent_id, period_start) DO NOTHING`, agentID, day, store.Numeric(dailyMax)); err != nil {
		return u, fmt.Errorf("budgets: create budget: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT spent, held FROM budgets WHERE agent_id = $1 AND period_start = $2
		FOR UPDATE`, agentID, day).Scan(&spent, &held); err != nil {
		return u, fmt.Errorf("budgets: lock budget: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE budgets SET limit_amount = greatest($3::numeric, spent + held), updated_at = now()
		WHERE agent_id = $1 AND period_start = $2 AND limit_amount <> greatest($3::numeric, spent + held)`,
		agentID, day, store.Numeric(dailyMax)); err != nil {
		return u, fmt.Errorf("budgets: refresh limit: %w", err)
	}
	var err error
	if u.DaySpent, err = store.BigInt(spent); err != nil {
		return u, err
	}
	if u.DayHeld, err = store.BigInt(held); err != nil {
		return u, err
	}

	var limit *pgtype.Numeric
	if originMax != nil {
		n := store.Numeric(originMax)
		limit = &n
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO counterparty_usage (agent_id, period_start, origin, limit_amount) VALUES ($1, $2, $3, $4)
		ON CONFLICT (agent_id, period_start, origin) DO NOTHING`, agentID, day, origin, limit); err != nil {
		return u, fmt.Errorf("budgets: create counterparty usage: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT spent, held FROM counterparty_usage WHERE agent_id = $1 AND period_start = $2 AND origin = $3
		FOR UPDATE`, agentID, day, origin).Scan(&spent, &held); err != nil {
		return u, fmt.Errorf("budgets: lock counterparty usage: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE counterparty_usage
		SET limit_amount = CASE WHEN $4::numeric IS NULL THEN NULL ELSE greatest($4::numeric, spent + held) END,
		    updated_at = now()
		WHERE agent_id = $1 AND period_start = $2 AND origin = $3
		  AND limit_amount IS DISTINCT FROM CASE WHEN $4::numeric IS NULL THEN NULL ELSE greatest($4::numeric, spent + held) END`,
		agentID, day, origin, limit); err != nil {
		return u, fmt.Errorf("budgets: refresh counterparty limit: %w", err)
	}
	if u.OriginSpent, err = store.BigInt(spent); err != nil {
		return u, err
	}
	if u.OriginHeld, err = store.BigInt(held); err != nil {
		return u, err
	}
	return u, nil
}

// Budget is one agent's usage in one period.
type Budget struct {
	AgentID     uuid.UUID
	PeriodStart time.Time
	Spent, Held *big.Int
	// Limit is the stored limit (nil when no row exists yet).
	Limit          *big.Int
	Counterparties []Counterparty
}

// Counterparty is the usage at one origin.
type Counterparty struct {
	Origin      string
	Spent, Held *big.Int
	Limit       *big.Int // nil: no per-origin limit
}

// Get reads the agent's budget for the period (zero usage when nothing was
// reserved yet).
func Get(ctx context.Context, q store.DBTX, agentID uuid.UUID, period time.Time) (Budget, error) {
	day := date(period)
	b := Budget{AgentID: agentID, PeriodStart: Period(period), Spent: new(big.Int), Held: new(big.Int)}
	var spent, held, limit pgtype.Numeric
	err := q.QueryRow(ctx, `
		SELECT spent, held, limit_amount FROM budgets WHERE agent_id = $1 AND period_start = $2`,
		agentID, day).Scan(&spent, &held, &limit)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, nil
	}
	if err != nil {
		return Budget{}, fmt.Errorf("budgets: get: %w", err)
	}
	if b.Spent, err = store.BigInt(spent); err != nil {
		return Budget{}, err
	}
	if b.Held, err = store.BigInt(held); err != nil {
		return Budget{}, err
	}
	if b.Limit, err = store.BigInt(limit); err != nil {
		return Budget{}, err
	}
	rows, err := q.Query(ctx, `
		SELECT origin, spent, held, limit_amount FROM counterparty_usage
		WHERE agent_id = $1 AND period_start = $2 ORDER BY origin`, agentID, day)
	if err != nil {
		return Budget{}, fmt.Errorf("budgets: counterparties: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			c                Counterparty
			cspent, cheld, l pgtype.Numeric
		)
		if err := rows.Scan(&c.Origin, &cspent, &cheld, &l); err != nil {
			return Budget{}, fmt.Errorf("budgets: counterparties: %w", err)
		}
		if c.Spent, err = store.BigInt(cspent); err != nil {
			return Budget{}, err
		}
		if c.Held, err = store.BigInt(cheld); err != nil {
			return Budget{}, err
		}
		if l.Valid {
			if c.Limit, err = store.BigInt(l); err != nil {
				return Budget{}, err
			}
		}
		b.Counterparties = append(b.Counterparties, c)
	}
	return b, rows.Err()
}

// Drift is a difference between the projection and the ledger. Origin is ""
// for the agent's day total (budgets), else the counterparty row.
type Drift struct {
	AgentID       uuid.UUID
	PeriodStart   time.Time
	Origin        string
	Spent, Held   *big.Int // projection
	LSpent, LHeld *big.Int // ledger
}

func (d Drift) String() string {
	where := "day total"
	if d.Origin != "" {
		where = d.Origin
	}
	return fmt.Sprintf("agent %s %s %s: projection spent %s held %s, ledger spent %s held %s",
		d.AgentID, d.PeriodStart.Format(time.DateOnly), where, d.Spent, d.Held, d.LSpent, d.LHeld)
}

// reconcileSQL recomputes spent and held from the ledger for every intent
// with a budget period: held is the amount of a hold that is neither posted
// nor voided, spent the amount of a post; and for every channel period:
// held is holds minus claims and releases, spent the claims. It returns every (agent, day) and
// (agent, day, origin) where the projection differs.
const reconcileSQL = `
WITH per_intent AS (
    SELECT i.agent_id, i.period_start, i.origin,
           (SELECT e.amount FROM ledger_entries e WHERE e.tx_id = h.id AND e.direction = 'debit') AS hold_amount,
           r.kind AS resolution,
           (SELECT e.amount FROM ledger_entries e WHERE e.tx_id = r.id AND e.direction = 'debit') AS resolved_amount
    FROM payment_intents i
    JOIN ledger_transactions h ON h.intent_id = i.id AND h.kind = 'hold'
    LEFT JOIN ledger_transactions r ON r.intent_id = i.id AND r.kind IN ('post', 'void')
    WHERE i.period_start IS NOT NULL AND ($1::uuid IS NULL OR i.agent_id = $1)
),
per_channel AS (
    -- Batch-settlement channels (ADR-0007): holds per period, claims move
    -- held to spent, releases drop held.
    SELECT c.agent_id, l.period_start, c.origin,
           CASE l.kind WHEN 'channel_claim' THEN l.amount ELSE 0 END AS spent,
           CASE l.kind WHEN 'channel_hold' THEN l.amount ELSE -l.amount END AS held
    FROM ledger_transactions l JOIN channels c ON c.id = l.channel_id
    WHERE l.kind IN ('channel_hold', 'channel_claim', 'channel_release')
      AND ($1::uuid IS NULL OR c.agent_id = $1)
),
ledger_origin AS (
    SELECT agent_id, period_start, origin, sum(spent) AS spent, sum(held) AS held FROM (
        SELECT agent_id, period_start, origin,
               coalesce(sum(resolved_amount) FILTER (WHERE resolution = 'post'), 0) AS spent,
               coalesce(sum(hold_amount) FILTER (WHERE resolution IS NULL), 0) AS held
        FROM per_intent GROUP BY agent_id, period_start, origin
        UNION ALL
        SELECT agent_id, period_start, origin, sum(spent), sum(held)
        FROM per_channel GROUP BY agent_id, period_start, origin
    ) u GROUP BY agent_id, period_start, origin
),
ledger_day AS (
    SELECT agent_id, period_start, sum(spent) AS spent, sum(held) AS held
    FROM ledger_origin GROUP BY agent_id, period_start
),
proj_origin AS (
    SELECT agent_id, period_start, origin, spent, held FROM counterparty_usage
    WHERE $1::uuid IS NULL OR agent_id = $1
),
proj_day AS (
    SELECT agent_id, period_start, spent, held FROM budgets
    WHERE $1::uuid IS NULL OR agent_id = $1
)
SELECT coalesce(p.agent_id, l.agent_id), to_char(coalesce(p.period_start, l.period_start), 'YYYY-MM-DD'), '',
       coalesce(p.spent, 0), coalesce(p.held, 0), coalesce(l.spent, 0), coalesce(l.held, 0)
FROM proj_day p FULL JOIN ledger_day l ON l.agent_id = p.agent_id AND l.period_start = p.period_start
WHERE coalesce(p.spent, 0) <> coalesce(l.spent, 0) OR coalesce(p.held, 0) <> coalesce(l.held, 0)
UNION ALL
SELECT coalesce(p.agent_id, l.agent_id), to_char(coalesce(p.period_start, l.period_start), 'YYYY-MM-DD'),
       coalesce(p.origin, l.origin),
       coalesce(p.spent, 0), coalesce(p.held, 0), coalesce(l.spent, 0), coalesce(l.held, 0)
FROM proj_origin p FULL JOIN ledger_origin l
  ON l.agent_id = p.agent_id AND l.period_start = p.period_start AND l.origin = p.origin
WHERE coalesce(p.spent, 0) <> coalesce(l.spent, 0) OR coalesce(p.held, 0) <> coalesce(l.held, 0)
ORDER BY 1, 2, 3`

// Reconcile compares the projection with the ledger, for one agent or (with
// uuid.Nil) all of them, and returns every difference. An empty result
// proves budgets and counterparty_usage equal the ledger.
func Reconcile(ctx context.Context, q store.DBTX, agentID uuid.UUID) ([]Drift, error) {
	var filter *uuid.UUID
	if agentID != uuid.Nil {
		filter = &agentID
	}
	rows, err := q.Query(ctx, reconcileSQL, filter)
	if err != nil {
		return nil, fmt.Errorf("budgets: reconcile: %w", err)
	}
	defer rows.Close()
	var out []Drift
	for rows.Next() {
		var (
			d              Drift
			day            string
			ps, ph, ls, lh pgtype.Numeric
		)
		if err := rows.Scan(&d.AgentID, &day, &d.Origin, &ps, &ph, &ls, &lh); err != nil {
			return nil, fmt.Errorf("budgets: reconcile: %w", err)
		}
		if d.PeriodStart, err = time.Parse(time.DateOnly, day); err != nil {
			return nil, err
		}
		for _, p := range []struct {
			dst **big.Int
			src pgtype.Numeric
		}{{&d.Spent, ps}, {&d.Held, ph}, {&d.LSpent, ls}, {&d.LHeld, lh}} {
			if *p.dst, err = store.BigInt(p.src); err != nil {
				return nil, err
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Summary is the read-only view of an agent's budget for a day: the active
// policy's limits next to the projected usage. It is what GET /v1/budget
// (agent) and GET /admin/v1/agents/{id}/budget (operator) return. Amounts are
// decimal strings in atomic units.
type Summary struct {
	AgentID          uuid.UUID             `json:"agent_id"`
	PeriodStart      string                `json:"period_start"`
	PolicyVersion    *int                  `json:"policy_version"`
	PerPaymentMax    *string               `json:"per_payment_max"`
	MandateThreshold *string               `json:"mandate_threshold,omitempty"` // admin view only
	DailyMax         *string               `json:"daily_max"`
	Spent            string                `json:"spent"`
	Held             string                `json:"held"`
	Available        *string               `json:"available"`
	Counterparties   []CounterpartySummary `json:"counterparties"`
}

// CounterpartySummary is the usage at one origin. DailyMax and Available are
// nil when the policy sets no limit for the origin.
type CounterpartySummary struct {
	Origin    string  `json:"origin"`
	Allowed   bool    `json:"allowed"`
	Spent     string  `json:"spent"`
	Held      string  `json:"held"`
	DailyMax  *string `json:"daily_max"`
	Available *string `json:"available"`
}

// Summarize builds the Summary of the agent's budget for the period of at.
// Without an active policy the limits are null (the agent can pay nothing).
func Summarize(ctx context.Context, q store.DBTX, agentID uuid.UUID, at time.Time) (Summary, error) {
	b, err := Get(ctx, q, agentID, at)
	if err != nil {
		return Summary{}, err
	}
	s := Summary{
		AgentID: agentID, PeriodStart: date(at), Spent: b.Spent.String(), Held: b.Held.String(),
		Counterparties: []CounterpartySummary{},
	}
	usage := map[string]Counterparty{}
	for _, c := range b.Counterparties {
		usage[c.Origin] = c
	}
	active, err := policy.Active(ctx, q, agentID)
	switch {
	case errors.Is(err, policy.ErrNoPolicy):
	case err != nil:
		return Summary{}, err
	default:
		r := active.Rules
		s.PolicyVersion = &active.Version
		s.PerPaymentMax = ptr(r.PerPaymentMax.String())
		s.DailyMax = ptr(r.DailyMax.String())
		s.Available = ptr(available(r.DailyMax.Int(), b.Spent, b.Held).String())
		if r.MandateThreshold != nil {
			s.MandateThreshold = ptr(r.MandateThreshold.String())
		}
		for _, o := range r.Origins {
			c := usage[o.Origin]
			delete(usage, o.Origin)
			cs := CounterpartySummary{Origin: o.Origin, Allowed: true, Spent: orZero(c.Spent).String(), Held: orZero(c.Held).String()}
			if o.DailyMax != nil {
				cs.DailyMax = ptr(o.DailyMax.String())
				cs.Available = ptr(available(o.DailyMax.Int(), orZero(c.Spent), orZero(c.Held)).String())
			}
			s.Counterparties = append(s.Counterparties, cs)
		}
	}
	// Usage at origins the current policy no longer lists.
	for _, c := range b.Counterparties {
		if _, left := usage[c.Origin]; left {
			s.Counterparties = append(s.Counterparties, CounterpartySummary{
				Origin: c.Origin, Spent: c.Spent.String(), Held: c.Held.String(),
			})
		}
	}
	return s, nil
}

// available is max(0, limit - spent - held).
func available(limit, spent, held *big.Int) *big.Int {
	a := new(big.Int).Sub(limit, spent)
	a.Sub(a, held)
	if a.Sign() < 0 {
		a.SetInt64(0)
	}
	return a
}

func orZero(v *big.Int) *big.Int {
	if v == nil {
		return new(big.Int)
	}
	return v
}

func ptr[T any](v T) *T { return &v }
