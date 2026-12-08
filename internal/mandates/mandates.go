// Package mandates stores human approvals of payments above an agent's
// mandate threshold (review defect 9).
//
// A mandate belongs to one intent in state approval_required and pins the
// payment by the hash of its normalized requirements (Hash), its max_amount,
// origin and payTo, and an expiry. Only an operator with an admin key can
// approve or reject it (internal/admin); the agent cannot. When the agent
// retries, the gateway normalizes the seller's current requirements again
// and uses the mandate only if the hash is unchanged, the amount is within
// max_amount, the mandate has not expired and the policy (except the
// threshold) still allows the payment. Otherwise the mandate is superseded
// and a new one is required.
//
// The database enforces the lifecycle (pending → approved | rejected |
// expired | superseded; approved → expired | superseded until used), makes
// the terms and the decision immutable, and lets the intent become
// authorized only together with consuming its approved mandate.
package mandates

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Status of a mandate.
type Status string

// Statuses.
const (
	StatusPending  Status = "pending"
	StatusApproved Status = "approved"
	StatusRejected Status = "rejected"
	StatusExpired  Status = "expired"
	// StatusSuperseded: the seller's requirements changed before the mandate
	// was used; a new mandate replaced it.
	StatusSuperseded Status = "superseded"
)

// DefaultTTL is how long a mandate can wait for a decision and, once
// approved, for the agent's retry.
const DefaultTTL = time.Hour

// Errors.
var (
	ErrNotFound = errors.New("mandates: not found")
	// ErrNotPending: the mandate was already decided, expired or superseded.
	ErrNotPending = errors.New("mandates: mandate is not pending")
	// ErrExpired: the mandate expired before it was decided.
	ErrExpired = errors.New("mandates: mandate expired")
)

// Failure reasons recorded on the intent.
const (
	ReasonRejected            = "mandate rejected"
	ReasonExpired             = "mandate expired"
	ReasonRequirementsChanged = "seller requirements changed after the mandate was requested; a new mandate replaces it"
	ReasonNoLongerRequired    = "mandate no longer required by the policy"
)

// Terms are the normalized requirements a mandate approves.
type Terms struct {
	Scheme  string
	Network string
	Asset   common.Address
	PayTo   common.Address
	Amount  *big.Int
	// Origin is the counterparty and ResourceURL the URL the agent requested.
	Origin      string
	ResourceURL string
	// Method is the HTTP method of the paid request, RequestHash the
	// Idempotency-Key request hash (method, URL, headers and body): the
	// approval covers what the request does, not only what it costs.
	Method      string
	RequestHash [32]byte
}

// Hash is the requirements_hash: SHA-256 over a version tag and the
// length-prefixed terms (addresses lower-case hex, amount decimal, request
// hash hex). The seller's description, extra fields and maxTimeoutSeconds are
// not part of it; any change of who is paid, how much, in what asset, for
// what URL, method, headers or body is.
func Hash(t Terms) [32]byte {
	amount := "0"
	if t.Amount != nil {
		amount = t.Amount.String()
	}
	h := sha256.New()
	for _, p := range []string{
		"spendgate-mandate-v1", t.Scheme, t.Network,
		strings.ToLower(t.Asset.Hex()), strings.ToLower(t.PayTo.Hex()), amount,
		t.Origin, t.ResourceURL, t.Method, hex.EncodeToString(t.RequestHash[:]),
	} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// Mandate is a row of mandates.
type Mandate struct {
	ID               uuid.UUID
	AgentID          uuid.UUID
	IntentID         uuid.UUID
	RequirementsHash [32]byte
	MaxAmount        *big.Int
	Origin           string
	PayTo            common.Address
	Network          string
	Asset            common.Address
	ResourceURL      string
	Method           string
	RequestHash      [32]byte
	BodyPreview      string // the start of the request body (Preview)
	PolicyVersion    int
	Status           Status
	DecidedBy        string
	DecidedAt        *time.Time
	DecisionNote     string
	ConsumedAt       *time.Time
	ExpiresAt        time.Time
	CreatedAt        time.Time
}

// MaxPreview bounds BodyPreview, in bytes.
const MaxPreview = 256

// Preview is what an operator sees of a request body: at most MaxPreview
// bytes of UTF-8 text, cut on a character boundary, with the total size when
// cut; a body that is not text is shown by its size only.
func Preview(body string) string {
	if body == "" {
		return ""
	}
	if !utf8.ValidString(body) {
		return fmt.Sprintf("[%d bytes, not UTF-8 text]", len(body))
	}
	if len(body) <= MaxPreview {
		return body
	}
	n := MaxPreview
	for n > 0 && !utf8.RuneStart(body[n]) {
		n--
	}
	return fmt.Sprintf("%s… [%d bytes]", body[:n], len(body))
}

// New describes a mandate request.
type New struct {
	AgentID       uuid.UUID
	IntentID      uuid.UUID
	Terms         Terms
	BodyPreview   string // Preview of the request body
	PolicyVersion int
	ExpiresAt     time.Time
}

// Create inserts a pending mandate for an intent in approval_required.
func Create(ctx context.Context, tx pgx.Tx, n New) (Mandate, error) {
	h := Hash(n.Terms)
	return scan(tx.QueryRow(ctx, `
		INSERT INTO mandates (agent_id, intent_id, requirements_hash, max_amount, origin, pay_to,
		                      network, asset, resource_url, method, request_hash, body_preview,
		                      policy_version, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		RETURNING `+columns,
		n.AgentID, n.IntentID, h[:], store.Numeric(n.Terms.Amount), n.Terms.Origin, n.Terms.PayTo.Bytes(),
		n.Terms.Network, n.Terms.Asset.Bytes(), n.Terms.ResourceURL, n.Terms.Method, n.Terms.RequestHash[:],
		n.BodyPreview, n.PolicyVersion, n.ExpiresAt))
}

// Get reads a mandate.
func Get(ctx context.Context, q store.DBTX, id uuid.UUID) (Mandate, error) {
	return scan(q.QueryRow(ctx, `SELECT `+columns+` FROM mandates WHERE id = $1`, id))
}

// ForIntent reads the mandate of an intent.
func ForIntent(ctx context.Context, q store.DBTX, intentID uuid.UUID) (Mandate, error) {
	return scan(q.QueryRow(ctx, `SELECT `+columns+` FROM mandates WHERE intent_id = $1`, intentID))
}

// ForIntentForUpdate reads and locks the mandate of an intent.
func ForIntentForUpdate(ctx context.Context, tx pgx.Tx, intentID uuid.UUID) (Mandate, error) {
	return scan(tx.QueryRow(ctx, `SELECT `+columns+` FROM mandates WHERE intent_id = $1 FOR UPDATE`, intentID))
}

// Filter selects mandates for List.
type Filter struct {
	AgentID uuid.UUID // uuid.Nil: every agent
	Status  Status    // "": every status
	Limit   int       // 0: 100
}

// List returns mandates, newest first.
func List(ctx context.Context, q store.DBTX, f Filter) ([]Mandate, error) {
	var (
		agent  *uuid.UUID
		status *string
	)
	if f.AgentID != uuid.Nil {
		agent = &f.AgentID
	}
	if f.Status != "" {
		s := string(f.Status)
		status = &s
	}
	limit := f.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := q.Query(ctx, `
		SELECT `+columns+` FROM mandates
		WHERE ($1::uuid IS NULL OR agent_id = $1) AND ($2::text IS NULL OR status = $2)
		ORDER BY created_at DESC, id
		LIMIT $3`, agent, status, limit)
	if err != nil {
		return nil, fmt.Errorf("mandates: list: %w", err)
	}
	defer rows.Close()
	out := []Mandate{}
	for rows.Next() {
		m, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Approve approves a pending mandate on behalf of decidedBy (an admin key
// name). A mandate past its expiry is expired instead (with its intent) and
// ErrExpired is returned.
func Approve(ctx context.Context, db store.TxBeginner, id uuid.UUID, decidedBy, note string, now time.Time) (Mandate, error) {
	return decide(ctx, db, id, StatusApproved, decidedBy, note, now)
}

// Reject rejects a pending mandate and fails its intent, in one transaction.
func Reject(ctx context.Context, db store.TxBeginner, id uuid.UUID, decidedBy, note string, now time.Time) (Mandate, error) {
	return decide(ctx, db, id, StatusRejected, decidedBy, note, now)
}

func decide(ctx context.Context, db store.TxBeginner, id uuid.UUID, to Status, decidedBy, note string, now time.Time) (Mandate, error) {
	if decidedBy == "" {
		return Mandate{}, errors.New("mandates: decided_by is required")
	}
	var (
		out     Mandate
		expired bool
	)
	err := store.InTx(ctx, db, func(tx pgx.Tx) error {
		m, err := scan(tx.QueryRow(ctx, `SELECT `+columns+` FROM mandates WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if m.Status != StatusPending {
			out = m
			return fmt.Errorf("%w: %s", ErrNotPending, m.Status)
		}
		if !now.Before(m.ExpiresAt) {
			if out, err = expire(ctx, tx, m); err != nil {
				return err
			}
			expired = true
			return nil
		}
		var notePtr *string
		if note != "" {
			notePtr = &note
		}
		if out, err = scan(tx.QueryRow(ctx, `
			UPDATE mandates SET status = $2, decided_by = $3, decided_at = $4, decision_note = $5
			WHERE id = $1 RETURNING `+columns, id, to, decidedBy, now, notePtr)); err != nil {
			return err
		}
		if to == StatusRejected {
			return failIntent(ctx, tx, m.IntentID, ReasonRejected)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	if expired {
		return out, ErrExpired
	}
	return out, nil
}

// Expire marks a pending or unused approved mandate expired and its intent
// expired, in tx. The caller holds the mandate row lock.
func Expire(ctx context.Context, tx pgx.Tx, m Mandate) (Mandate, error) { return expire(ctx, tx, m) }

func expire(ctx context.Context, tx pgx.Tx, m Mandate) (Mandate, error) {
	out, err := scan(tx.QueryRow(ctx, `
		UPDATE mandates SET status = 'expired' WHERE id = $1 RETURNING `+columns, m.ID))
	if err != nil {
		return Mandate{}, err
	}
	err = intents.Transition(ctx, tx, m.IntentID, intents.StateApprovalRequired, intents.StateExpired,
		intents.WithFailureReason(ReasonExpired))
	var conflict *intents.StateConflictError
	if errors.As(err, &conflict) {
		err = nil // already resolved some other way
	}
	return out, err
}

// Supersede marks a pending or unused approved mandate superseded and fails
// its intent with reason, in tx. The caller holds the mandate row lock.
func Supersede(ctx context.Context, tx pgx.Tx, m Mandate, reason string) error {
	if _, err := tx.Exec(ctx, `UPDATE mandates SET status = 'superseded' WHERE id = $1`, m.ID); err != nil {
		return fmt.Errorf("mandates: supersede: %w", err)
	}
	return failIntent(ctx, tx, m.IntentID, reason)
}

// Consume records that the approved mandate authorized its payment. Call it
// in the transaction that moves the intent approval_required → authorized
// (the database requires both together).
func Consume(ctx context.Context, tx pgx.Tx, id uuid.UUID, now time.Time) error {
	tag, err := tx.Exec(ctx, `
		UPDATE mandates SET consumed_at = $2
		WHERE id = $1 AND status = 'approved' AND consumed_at IS NULL AND expires_at > $2`, id, now)
	if err != nil {
		return fmt.Errorf("mandates: consume: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: %s cannot be used", ErrNotPending, id)
	}
	return nil
}

// ExpireDue expires every pending or unused approved mandate whose expiry is
// at or before now, together with its intent. It returns how many expired.
func ExpireDue(ctx context.Context, db store.TxBeginner, now time.Time) (int, error) {
	n := 0
	err := store.InTx(ctx, db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+columns+` FROM mandates
			WHERE status IN ('pending', 'approved') AND consumed_at IS NULL AND expires_at <= $1
			ORDER BY expires_at
			LIMIT 500
			FOR UPDATE SKIP LOCKED`, now)
		if err != nil {
			return fmt.Errorf("mandates: list due: %w", err)
		}
		due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Mandate, error) { return scan(r) })
		if err != nil {
			return err
		}
		for _, m := range due {
			if _, err := expire(ctx, tx, m); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

func failIntent(ctx context.Context, tx pgx.Tx, intentID uuid.UUID, reason string) error {
	err := intents.Transition(ctx, tx, intentID, intents.StateApprovalRequired, intents.StateFailed,
		intents.WithFailureReason(reason))
	var conflict *intents.StateConflictError
	if errors.As(err, &conflict) {
		return nil
	}
	return err
}

const columns = `id, agent_id, intent_id, requirements_hash, max_amount, origin, pay_to, network, asset,
	resource_url, method, request_hash, body_preview, policy_version, status, coalesce(decided_by, ''), decided_at, coalesce(decision_note, ''),
	consumed_at, expires_at, created_at`

func scan(row pgx.Row) (Mandate, error) {
	var (
		m                           Mandate
		hash, payTo, asset, reqHash []byte
		maxAmount                   pgtype.Numeric
	)
	err := row.Scan(&m.ID, &m.AgentID, &m.IntentID, &hash, &maxAmount, &m.Origin, &payTo, &m.Network, &asset,
		&m.ResourceURL, &m.Method, &reqHash, &m.BodyPreview, &m.PolicyVersion, &m.Status, &m.DecidedBy, &m.DecidedAt, &m.DecisionNote,
		&m.ConsumedAt, &m.ExpiresAt, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Mandate{}, ErrNotFound
	}
	if err != nil {
		return Mandate{}, fmt.Errorf("mandates: %w", err)
	}
	if m.MaxAmount, err = store.BigInt(maxAmount); err != nil {
		return Mandate{}, err
	}
	copy(m.RequirementsHash[:], hash)
	copy(m.RequestHash[:], reqHash)
	m.PayTo = common.BytesToAddress(payTo)
	m.Asset = common.BytesToAddress(asset)
	return m, nil
}
