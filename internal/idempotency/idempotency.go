// Package idempotency implements per-agent Idempotency-Key handling in the
// style of Stripe (https://stripe.com/docs/api/idempotent_requests) and
// brandur.org/idempotency-keys.
//
// A request first calls Store.Begin with the agent, the key and a hash of the
// request:
//
//   - new key: the caller gets a *Lock and proceeds;
//   - same key, different request hash: ErrMismatch (HTTP 422);
//   - same key, request completed: the stored *Response is returned for replay;
//   - same key, another request holds the lock: ErrInProgress (HTTP 409);
//   - same key, lock older than LockTimeout (its holder died) or released:
//     the caller takes the lock over, with Lock.IntentID as the recovery
//     point (resume that intent: same nonce, no second hold);
//   - key older than TTL: it is forgotten and treated as new.
//
// The lock is a committed row (locked_at, lock_token), not a database lock, so
// it survives across the outbound HTTP call. The holder ends it with
// Lock.Complete (stores the response) or Lock.Release (allows a retry). Both,
// and Lock.SetIntent, take a store.DBTX so they can commit atomically with the
// intent and ledger writes.
package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Errors.
var (
	ErrInvalidKey = errors.New("idempotency: key must be 1-255 printable ASCII characters")
	// ErrMismatch: the key was used with a different request (HTTP 422).
	ErrMismatch = errors.New("idempotency: key reused with a different request")
	// ErrInProgress: another request with this key is running (HTTP 409).
	ErrInProgress = errors.New("idempotency: request with this key is in progress")
	// ErrLockLost: the lock expired and another request took the key over.
	ErrLockLost = errors.New("idempotency: lock lost")
)

// Defaults for Store.
const (
	DefaultTTL         = 24 * time.Hour
	DefaultLockTimeout = 2 * time.Minute
)

// Store manages idempotency keys.
type Store struct {
	DB store.TxBeginner
	// TTL is how long a key is remembered. Zero means DefaultTTL.
	TTL time.Duration
	// LockTimeout is how long a lock is honoured before another request may
	// take it over. It must exceed the longest request. Zero means
	// DefaultLockTimeout.
	LockTimeout time.Duration
	// Now is the clock; nil means time.Now. Tests inject a fake.
	Now func() time.Time
}

// Response is a stored HTTP response.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Lock is held by the request that may execute for a key.
type Lock struct {
	AgentID uuid.UUID
	Key     string
	// IntentID is the recovery point: uuid.Nil for a fresh key, otherwise the
	// intent created by a previous holder of the key.
	IntentID uuid.UUID
	// Recovered is true when the lock was taken over from a released or stale
	// holder rather than created.
	Recovered bool

	token uuid.UUID
	now   func() time.Time
}

// RequestHash hashes the parts of a request that must match on a retry.
// Every part is length-prefixed, so different splits never collide.
func RequestHash(method, target string, body []byte) [32]byte {
	h := sha256.New()
	for _, p := range [][]byte{[]byte(method), []byte(target), body} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write(p)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// ValidKey reports whether key is acceptable as an Idempotency-Key.
func ValidKey(key string) bool {
	if len(key) == 0 || len(key) > 255 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// Begin claims the key for a request. On success exactly one of the results
// is non-nil: a *Lock to proceed, or a *Response to replay.
func (s *Store) Begin(ctx context.Context, agentID uuid.UUID, key string, requestHash [32]byte) (*Lock, *Response, error) {
	if !ValidKey(key) {
		return nil, nil, ErrInvalidKey
	}
	for attempt := 0; ; attempt++ {
		var (
			lock   *Lock
			replay *Response
		)
		// READ COMMITTED: after INSERT ... ON CONFLICT waited for a concurrent
		// first request, the next statement must see its committed row.
		err := store.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			var err error
			lock, replay, err = s.begin(ctx, tx, agentID, key, requestHash)
			return err
		})
		if errors.Is(err, errKeyVanished) && attempt < 3 {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		return lock, replay, nil
	}
}

// errKeyVanished: the key existed at INSERT time and was deleted (by
// DeleteExpired) before it could be read; Begin starts over.
var errKeyVanished = errors.New("idempotency: key deleted concurrently")

func (s *Store) begin(ctx context.Context, tx pgx.Tx, agentID uuid.UUID, key string, requestHash [32]byte) (*Lock, *Response, error) {
	now := s.now()
	lock := &Lock{AgentID: agentID, Key: key, token: uuid.New(), now: s.now}

	tag, err := tx.Exec(ctx, `
		INSERT INTO idempotency_keys (agent_id, key, request_hash, locked_at, lock_token, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $4, $6)
		ON CONFLICT (agent_id, key) DO NOTHING`,
		agentID, key, requestHash[:], now, lock.token, now.Add(s.ttl()))
	if err != nil {
		return nil, nil, fmt.Errorf("idempotency: insert key: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return lock, nil, nil
	}

	// The key exists. A concurrent first request has committed by now (the
	// INSERT waited for it), and this new statement sees its row.
	var (
		hash      []byte
		intentID  *uuid.UUID
		lockedAt  *time.Time
		status    *int
		header    http.Header
		body      []byte
		expiresAt time.Time
	)
	err = tx.QueryRow(ctx, `
		SELECT request_hash, intent_id, locked_at, response_status, response_headers, response_body, expires_at
		FROM idempotency_keys WHERE agent_id = $1 AND key = $2
		FOR UPDATE`, agentID, key,
	).Scan(&hash, &intentID, &lockedAt, &status, &header, &body, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, errKeyVanished
	}
	if err != nil {
		return nil, nil, fmt.Errorf("idempotency: read key: %w", err)
	}

	lockFresh := lockedAt != nil && now.Sub(*lockedAt) < s.lockTimeout()
	if !now.Before(expiresAt) && !lockFresh {
		// Expired (and nobody is working on it): forget the old request.
		_, err := tx.Exec(ctx, `
			UPDATE idempotency_keys
			SET request_hash = $3, intent_id = NULL, locked_at = $4, lock_token = $5,
			    response_status = NULL, response_headers = NULL, response_body = NULL,
			    completed_at = NULL, created_at = $4, expires_at = $6
			WHERE agent_id = $1 AND key = $2`,
			agentID, key, requestHash[:], now, lock.token, now.Add(s.ttl()))
		if err != nil {
			return nil, nil, fmt.Errorf("idempotency: reset expired key: %w", err)
		}
		return lock, nil, nil
	}
	if !bytes.Equal(hash, requestHash[:]) {
		return nil, nil, ErrMismatch
	}
	if status != nil {
		return nil, &Response{Status: *status, Header: header, Body: body}, nil
	}
	if lockFresh {
		return nil, nil, ErrInProgress
	}

	// Released, or the holder is presumed dead: take over.
	if _, err := tx.Exec(ctx, `
		UPDATE idempotency_keys SET locked_at = $3, lock_token = $4
		WHERE agent_id = $1 AND key = $2`, agentID, key, now, lock.token); err != nil {
		return nil, nil, fmt.Errorf("idempotency: take over key: %w", err)
	}
	lock.Recovered = true
	if intentID != nil {
		lock.IntentID = *intentID
	}
	return lock, nil, nil
}

// SetIntent records the intent created for this key, so a retry after a crash
// resumes it. Call it in the transaction that creates the intent.
func (l *Lock) SetIntent(ctx context.Context, q store.DBTX, intentID uuid.UUID) error {
	tag, err := q.Exec(ctx, `
		UPDATE idempotency_keys SET intent_id = $4
		WHERE agent_id = $1 AND key = $2 AND lock_token = $3`,
		l.AgentID, l.Key, l.token, intentID)
	if err != nil {
		return fmt.Errorf("idempotency: set intent: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrLockLost
	}
	l.IntentID = intentID
	return nil
}

// Complete stores the response and unlocks the key. Later requests with the
// same key and hash get it replayed.
func (l *Lock) Complete(ctx context.Context, q store.DBTX, resp Response) error {
	header := resp.Header
	if header == nil {
		header = http.Header{}
	}
	body := resp.Body
	if body == nil {
		body = []byte{}
	}
	tag, err := q.Exec(ctx, `
		UPDATE idempotency_keys
		SET response_status = $4, response_headers = $5, response_body = $6, completed_at = $7,
		    locked_at = NULL, lock_token = NULL
		WHERE agent_id = $1 AND key = $2 AND lock_token = $3`,
		l.AgentID, l.Key, l.token, resp.Status, header, body, l.now())
	if err != nil {
		return fmt.Errorf("idempotency: complete: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrLockLost
	}
	return nil
}

// Release unlocks the key without a response, so the client may retry. Use it
// only when the request had no effect that a retry could duplicate (or when
// IntentID records that effect).
func (l *Lock) Release(ctx context.Context, q store.DBTX) error {
	tag, err := q.Exec(ctx, `
		UPDATE idempotency_keys SET locked_at = NULL, lock_token = NULL
		WHERE agent_id = $1 AND key = $2 AND lock_token = $3`,
		l.AgentID, l.Key, l.token)
	if err != nil {
		return fmt.Errorf("idempotency: release: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrLockLost
	}
	return nil
}

// DeleteExpired removes keys that expired before now and are not locked.
func (s *Store) DeleteExpired(ctx context.Context, q store.DBTX) (int64, error) {
	tag, err := q.Exec(ctx, `
		DELETE FROM idempotency_keys WHERE expires_at <= $1 AND locked_at IS NULL`, s.now())
	if err != nil {
		return 0, fmt.Errorf("idempotency: delete expired: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return DefaultTTL
}

func (s *Store) lockTimeout() time.Duration {
	if s.LockTimeout > 0 {
		return s.LockTimeout
	}
	return DefaultLockTimeout
}
