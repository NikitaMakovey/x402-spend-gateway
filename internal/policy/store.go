package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// ErrNoPolicy: the agent has no active policy. The gateway denies every
// payment of such an agent (fail closed).
var ErrNoPolicy = errors.New("policy: agent has no active policy")

// Version is one stored version of an agent's rules.
type Version struct {
	AgentID   uuid.UUID `json:"agent_id"`
	Version   int       `json:"version"`
	Rules     Rules     `json:"rules"`
	Active    bool      `json:"active"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

// Active returns the agent's active policy, or ErrNoPolicy.
func Active(ctx context.Context, q store.DBTX, agentID uuid.UUID) (Version, error) {
	v, err := scanVersion(q.QueryRow(ctx, `
		SELECT agent_id, version, rules, active, created_by, created_at
		FROM policies WHERE agent_id = $1 AND active`, agentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Version{}, ErrNoPolicy
	}
	return v, err
}

// History returns every version of the agent's policy, newest first.
func History(ctx context.Context, q store.DBTX, agentID uuid.UUID) ([]Version, error) {
	rows, err := q.Query(ctx, `
		SELECT agent_id, version, rules, active, created_by, created_at
		FROM policies WHERE agent_id = $1 ORDER BY version DESC`, agentID)
	if err != nil {
		return nil, fmt.Errorf("policy: history: %w", err)
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Put stores rules as the agent's new active version (the previous one is
// deactivated, never edited) and returns it. It serializes with other Puts
// for the same agent on the agent row. createdBy names the admin key.
func Put(ctx context.Context, tx pgx.Tx, agentID uuid.UUID, rules Rules, createdBy string) (Version, error) {
	if err := rules.Validate(); err != nil {
		return Version{}, err
	}
	raw, err := json.Marshal(rules)
	if err != nil {
		return Version{}, fmt.Errorf("policy: encode: %w", err)
	}
	// NO KEY UPDATE: does not block payment intents (their foreign key takes
	// KEY SHARE on the agent row).
	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT true FROM agents WHERE id = $1 FOR NO KEY UPDATE`, agentID).Scan(&exists); errors.Is(err, pgx.ErrNoRows) {
		return Version{}, fmt.Errorf("policy: agent %s not found", agentID)
	} else if err != nil {
		return Version{}, fmt.Errorf("policy: lock agent: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE policies SET active = false WHERE agent_id = $1 AND active`, agentID); err != nil {
		return Version{}, fmt.Errorf("policy: deactivate: %w", err)
	}
	v, err := scanVersion(tx.QueryRow(ctx, `
		INSERT INTO policies (agent_id, version, rules, created_by)
		SELECT $1, coalesce(max(version), 0) + 1, $2, $3 FROM policies WHERE agent_id = $1
		RETURNING agent_id, version, rules, active, created_by, created_at`, agentID, raw, createdBy))
	if err != nil {
		return Version{}, err
	}
	return v, refreshLimits(ctx, tx, agentID, rules)
}

// refreshLimits applies the new limits to the stored budget rows of the
// current UTC day (the database backstop, CHECK spent + held <= limit), never
// below what is already spent or held. Reservations refresh them too, but a
// denied reservation rolls its refresh back.
func refreshLimits(ctx context.Context, tx pgx.Tx, agentID uuid.UUID, r Rules) error {
	const today = `(now() AT TIME ZONE 'UTC')::date`
	if _, err := tx.Exec(ctx, `
		UPDATE budgets SET limit_amount = greatest($2::numeric, spent + held), updated_at = now()
		WHERE agent_id = $1 AND period_start >= `+today,
		agentID, store.Numeric(r.DailyMax.Int())); err != nil {
		return fmt.Errorf("policy: refresh budget limits: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT period_start, origin FROM counterparty_usage
		WHERE agent_id = $1 AND period_start >= `+today+` FOR UPDATE`, agentID)
	if err != nil {
		return fmt.Errorf("policy: refresh counterparty limits: %w", err)
	}
	type key struct {
		day    time.Time
		origin string
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (key, error) {
		var k key
		return k, row.Scan(&k.day, &k.origin)
	})
	if err != nil {
		return fmt.Errorf("policy: refresh counterparty limits: %w", err)
	}
	for _, k := range keys {
		var limit any // NULL: no origin limit
		if o := r.Origin(k.origin); o != nil && o.DailyMax != nil {
			limit = store.Numeric(o.DailyMax.Int())
		}
		if _, err := tx.Exec(ctx, `
			UPDATE counterparty_usage
			SET limit_amount = CASE WHEN $4::numeric IS NULL THEN NULL ELSE greatest($4::numeric, spent + held) END,
			    updated_at = now()
			WHERE agent_id = $1 AND period_start = $2 AND origin = $3`, agentID, k.day, k.origin, limit); err != nil {
			return fmt.Errorf("policy: refresh counterparty limit: %w", err)
		}
	}
	return nil
}

func scanVersion(row pgx.Row) (Version, error) {
	var (
		v   Version
		raw []byte
	)
	if err := row.Scan(&v.AgentID, &v.Version, &raw, &v.Active, &v.CreatedBy, &v.CreatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Version{}, err
		}
		return Version{}, fmt.Errorf("policy: read: %w", err)
	}
	r, err := Parse(raw)
	if err != nil {
		return Version{}, fmt.Errorf("policy: stored rules of %s v%d: %w", v.AgentID, v.Version, err)
	}
	v.Rules = r
	return v, nil
}
