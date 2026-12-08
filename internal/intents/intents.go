// Package intents stores payment intents, their state machine and the EIP-3009
// authorization (nonce, validity window, signature) attached to each.
//
// Every state change goes through Transition, which is a compare-and-set
// (UPDATE ... WHERE state = $expected, invariant I7). The database enforces
// the same transition table with a trigger, makes the payment terms immutable
// and only accepts new intents in state created.
package intents

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Errors.
var (
	ErrNotFound          = errors.New("intents: not found")
	ErrInvalidTransition = errors.New("intents: transition not allowed")
	// ErrStateConflict: the intent is not in the expected state (another
	// worker moved it first). Use errors.As with *StateConflictError for the
	// actual state.
	ErrStateConflict = errors.New("intents: state conflict")
	// ErrNonceReused: (from, nonce) is already recorded (I4).
	ErrNonceReused = errors.New("intents: nonce already used by this payer")
	// ErrAuthorizationExists: the intent already has an authorization.
	ErrAuthorizationExists = errors.New("intents: intent already has an authorization")
	// ErrAlreadySigned: a different signature is already attached.
	ErrAlreadySigned = errors.New("intents: authorization already signed")
	// ErrNotSignable: the intent is not authorized, or has no ledger hold, so
	// its authorization must not be signed (I3).
	ErrNotSignable = errors.New("intents: intent is not authorized with a hold")
)

// StateConflictError reports a failed compare-and-set.
type StateConflictError struct {
	ID       uuid.UUID
	Expected State
	Actual   State
}

func (e *StateConflictError) Error() string {
	return fmt.Sprintf("intents: intent %s is %s, expected %s", e.ID, e.Actual, e.Expected)
}

// Unwrap makes errors.Is(err, ErrStateConflict) true.
func (e *StateConflictError) Unwrap() error { return ErrStateConflict }

// Intent is a row of payment_intents.
type Intent struct {
	ID            uuid.UUID
	AgentID       uuid.UUID
	ResourceURL   string
	Origin        string
	Scheme        string
	Network       string
	Asset         common.Address
	PayTo         common.Address
	Amount        *big.Int
	State         State
	TxHash        *common.Hash
	FailureReason string
	// PeriodStart is the UTC day whose budget the intent is charged to and
	// PolicyVersion the policy that authorized it (nil before I3).
	PeriodStart   *time.Time
	PolicyVersion *int
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// New holds the immutable payment terms of an intent.
type New struct {
	AgentID     uuid.UUID
	ResourceURL string
	Origin      string
	Scheme      string
	Network     string
	Asset       common.Address
	PayTo       common.Address
	Amount      *big.Int
	// PeriodStart (a UTC date) and PolicyVersion are set together, or not at
	// all (agents without a policy, in tests of the lower layers).
	PeriodStart   *time.Time
	PolicyVersion int
}

// Create inserts an intent in state created.
func Create(ctx context.Context, q store.DBTX, n New) (Intent, error) {
	if n.Amount == nil || n.Amount.Sign() <= 0 {
		return Intent{}, errors.New("intents: amount must be positive")
	}
	var version *int
	if n.PeriodStart != nil {
		version = &n.PolicyVersion
	}
	return scanIntent(q.QueryRow(ctx, `
		INSERT INTO payment_intents (agent_id, resource_url, origin, scheme, network, asset, pay_to, amount,
		                             period_start, policy_version)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING `+intentColumns,
		n.AgentID, n.ResourceURL, n.Origin, n.Scheme, n.Network, n.Asset.Bytes(), n.PayTo.Bytes(), store.Numeric(n.Amount),
		dateArg(n.PeriodStart), version,
	))
}

// Get reads an intent.
func Get(ctx context.Context, q store.DBTX, id uuid.UUID) (Intent, error) {
	return scanIntent(q.QueryRow(ctx, `SELECT `+intentColumns+` FROM payment_intents WHERE id = $1`, id))
}

// GetForUpdate reads an intent and locks its row until tx ends.
func GetForUpdate(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Intent, error) {
	return scanIntent(tx.QueryRow(ctx, `SELECT `+intentColumns+` FROM payment_intents WHERE id = $1 FOR UPDATE`, id))
}

// TransitionOption sets optional columns together with a state change.
type TransitionOption func(*transitionOpts)

type transitionOpts struct {
	txHash        *common.Hash
	failureReason *string
	periodStart   *time.Time
	policyVersion *int
}

// WithTxHash records the settlement transaction hash. It can be set once.
func WithTxHash(h common.Hash) TransitionOption {
	return func(o *transitionOpts) { o.txHash = &h }
}

// WithFailureReason records why the intent failed, expired or was voided.
func WithFailureReason(reason string) TransitionOption {
	return func(o *transitionOpts) { o.failureReason = &reason }
}

// WithBudget sets the budget period (a UTC date) and the policy version, when
// an intent that waited for approval is authorized. The database allows it
// only while the intent is created or approval_required.
func WithBudget(periodStart time.Time, policyVersion int) TransitionOption {
	return func(o *transitionOpts) { o.periodStart, o.policyVersion = &periodStart, &policyVersion }
}

// dateArg passes a UTC date to a date column (pgx would otherwise convert a
// time.Time through the session time zone).
func dateArg(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.DateOnly)
	return &s
}

// Transition moves the intent from -> to if, and only if, it is currently in
// from. It returns ErrInvalidTransition for pairs outside the state machine,
// a *StateConflictError if the intent is in another state, and ErrNotFound.
func Transition(ctx context.Context, q store.DBTX, id uuid.UUID, from, to State, opts ...TransitionOption) error {
	if !CanTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, from, to)
	}
	var o transitionOpts
	for _, opt := range opts {
		opt(&o)
	}
	var txHash []byte
	if o.txHash != nil {
		txHash = o.txHash.Bytes()
	}
	tag, err := q.Exec(ctx, `
		UPDATE payment_intents
		SET state = $3,
		    tx_hash = COALESCE($4, tx_hash),
		    failure_reason = COALESCE($5, failure_reason),
		    period_start = COALESCE($6::date, period_start),
		    policy_version = COALESCE($7, policy_version)
		WHERE id = $1 AND state = $2`,
		id, from, to, txHash, o.failureReason, dateArg(o.periodStart), o.policyVersion,
	)
	if err != nil {
		return fmt.Errorf("intents: transition %s -> %s: %w", from, to, err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var actual State
	err = q.QueryRow(ctx, `SELECT state FROM payment_intents WHERE id = $1`, id).Scan(&actual)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("intents: transition %s -> %s: %w", from, to, err)
	}
	return &StateConflictError{ID: id, Expected: from, Actual: actual}
}

const intentColumns = `id, agent_id, resource_url, origin, scheme, network, asset, pay_to, amount,
	state, tx_hash, coalesce(failure_reason, ''), to_char(period_start, 'YYYY-MM-DD'), policy_version,
	created_at, updated_at`

func scanIntent(row pgx.Row) (Intent, error) {
	var (
		in           Intent
		asset, payTo []byte
		amount       pgtype.Numeric
		txHash       []byte
		period       *string
	)
	err := row.Scan(&in.ID, &in.AgentID, &in.ResourceURL, &in.Origin, &in.Scheme, &in.Network,
		&asset, &payTo, &amount, &in.State, &txHash, &in.FailureReason, &period, &in.PolicyVersion,
		&in.CreatedAt, &in.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Intent{}, ErrNotFound
	}
	if err != nil {
		return Intent{}, fmt.Errorf("intents: %w", err)
	}
	if in.Amount, err = store.BigInt(amount); err != nil {
		return Intent{}, err
	}
	if period != nil {
		d, err := time.Parse(time.DateOnly, *period)
		if err != nil {
			return Intent{}, fmt.Errorf("intents: period_start %q: %w", *period, err)
		}
		in.PeriodStart = &d
	}
	in.Asset = common.BytesToAddress(asset)
	in.PayTo = common.BytesToAddress(payTo)
	if txHash != nil {
		h := common.BytesToHash(txHash)
		in.TxHash = &h
	}
	return in, nil
}

// Authorization is the EIP-3009 authorization of an intent. Nonce and window
// are chosen by the gateway and stored before signing (I3).
type Authorization struct {
	IntentID    uuid.UUID
	From        common.Address
	Nonce       [32]byte
	ValidAfter  int64 // unix seconds
	ValidBefore int64 // unix seconds
	Signature   []byte
	CreatedAt   time.Time
	SignedAt    *time.Time
}

// NewNonce returns a random EIP-3009 nonce.
func NewNonce() ([32]byte, error) {
	var n [32]byte
	if _, err := rand.Read(n[:]); err != nil {
		return n, fmt.Errorf("intents: nonce: %w", err)
	}
	return n, nil
}

// RecordAuthorization stores the nonce and window of an intent, unsigned. It
// takes a pgx.Tx because it must commit atomically with the ledger hold.
func RecordAuthorization(ctx context.Context, tx pgx.Tx, a Authorization) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO authorizations (intent_id, from_addr, nonce, valid_after, valid_before)
		VALUES ($1, $2, $3, $4, $5)`,
		a.IntentID, a.From.Bytes(), a.Nonce[:], a.ValidAfter, a.ValidBefore,
	)
	switch {
	case store.IsConstraint(err, store.CodeUniqueViolation, "authorizations_from_nonce_key"):
		return ErrNonceReused
	case store.IsConstraint(err, store.CodeUniqueViolation, "authorizations_pkey"):
		return ErrAuthorizationExists
	case err != nil:
		return fmt.Errorf("intents: record authorization: %w", err)
	}
	return nil
}

// AttachSignature stores the signature once, and only while the intent is
// authorized; the database also requires the intent's ledger hold (I3).
// Attaching the same signature again is a no-op; a different one returns
// ErrAlreadySigned. An intent in another state, or without a hold, returns
// ErrNotSignable. Callers should hold the intent's row lock (GetForUpdate),
// as signer.SignIntent does.
func AttachSignature(ctx context.Context, q store.DBTX, intentID uuid.UUID, sig []byte) error {
	if len(sig) == 0 {
		return errors.New("intents: empty signature")
	}
	tag, err := q.Exec(ctx, `
		UPDATE authorizations a SET signature = $2, signed_at = now()
		WHERE a.intent_id = $1 AND a.signature IS NULL
		  AND EXISTS (SELECT 1 FROM payment_intents i WHERE i.id = a.intent_id AND i.state = 'authorized')`,
		intentID, sig)
	if store.IsConstraint(err, store.CodeCheckViolation, "authorizations_signable") {
		return fmt.Errorf("%w: %s", ErrNotSignable, intentID)
	}
	if err != nil {
		return fmt.Errorf("intents: attach signature: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	a, err := GetAuthorization(ctx, q, intentID)
	if err != nil {
		return err
	}
	switch {
	case a.Signature == nil:
		return fmt.Errorf("%w: %s", ErrNotSignable, intentID)
	case string(a.Signature) == string(sig):
		return nil
	default:
		return ErrAlreadySigned
	}
}

// GetAuthorization reads the authorization of an intent.
func GetAuthorization(ctx context.Context, q store.DBTX, intentID uuid.UUID) (Authorization, error) {
	var (
		a     Authorization
		from  []byte
		nonce []byte
	)
	err := q.QueryRow(ctx, `
		SELECT intent_id, from_addr, nonce, valid_after, valid_before, signature, created_at, signed_at
		FROM authorizations WHERE intent_id = $1`, intentID,
	).Scan(&a.IntentID, &from, &nonce, &a.ValidAfter, &a.ValidBefore, &a.Signature, &a.CreatedAt, &a.SignedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Authorization{}, ErrNotFound
	}
	if err != nil {
		return Authorization{}, fmt.Errorf("intents: get authorization: %w", err)
	}
	a.From = common.BytesToAddress(from)
	copy(a.Nonce[:], nonce)
	return a, nil
}
