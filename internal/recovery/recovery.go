// Package recovery cleans up holds the request path abandoned.
//
// The gateway commits the intent, the hold and the nonce first, and signs
// afterwards (I3). If the process dies in between, the intent stays authorized
// with a hold and no signature. The agent may retry with the same
// Idempotency-Key, and the gateway then resumes the intent (same nonce, same
// hold). If nobody retries, the Job voids the hold once it is older than
// After.
//
// Void, not sign: a signature made by a background job would be delivered to
// nobody, yet it would be a bearer authorization to move funds until
// validBefore. Without a signature the transfer cannot execute, so the void is
// safe immediately (I6), and the hold stops blocking the wallet. The Job and
// signer.SignIntent both lock the intent row and re-check
// (authorized, unsigned), so an intent is either signed or voided, never both.
// After should exceed the time the request path needs between committing the
// hold and signing (milliseconds), with a wide margin.
//
// The Job also deletes expired idempotency keys (and the seller responses
// stored with them) when Idempotency is set; otherwise they would only be
// forgotten lazily, when the same key is used again. And it expires mandates
// past their expires_at, with their approval_required intents (the gateway
// also expires them lazily when the agent retries).
package recovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/finality"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/idempotency"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/mandates"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// Defaults for Job.
const (
	DefaultAfter    = 2 * time.Minute
	DefaultInterval = 30 * time.Second
)

// VoidReason is recorded as the failure_reason of intents the Job voids.
const VoidReason = "recovery: hold without a signature (the request did not finish)"

// Job voids unsigned holds older than After.
type Job struct {
	DB finality.DB
	// After is the minimum age of an unsigned hold; zero means DefaultAfter.
	After time.Duration
	// Interval between ticks in Run; zero means DefaultInterval.
	Interval time.Duration
	// Idempotency, if set, has its expired keys deleted on every tick.
	Idempotency *idempotency.Store
	// Now is the clock for mandate expiry; nil means time.Now.
	Now func() time.Time
	Log *slog.Logger
}

// Run ticks until ctx is done.
func (j *Job) Run(ctx context.Context) error {
	interval := j.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if n, err := j.Tick(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			j.log().Error("recovery tick failed", "err", err)
		} else if n > 0 {
			j.log().Info("recovery voided unsigned holds", "count", n)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Tick voids every stale unsigned hold and returns how many it voided, then
// expires due mandates and deletes expired idempotency keys.
func (j *Job) Tick(ctx context.Context) (voided int, err error) {
	ctx, span := telemetry.Start(ctx, "recovery.tick")
	defer func() {
		span.SetAttributes(attribute.Int("spendgate.recovery.voided", voided))
		telemetry.End(span, err)
	}()
	return j.tick(ctx)
}

func (j *Job) tick(ctx context.Context) (int, error) {
	voided, err := j.voidStale(ctx)
	if err != nil && ctx.Err() != nil {
		return voided, err
	}
	n, berr := j.voidStaleBatch(ctx)
	voided += n
	err = errors.Join(err, berr)
	if err != nil && ctx.Err() != nil {
		return voided, err
	}
	now := time.Now
	if j.Now != nil {
		now = j.Now
	}
	if n, merr := mandates.ExpireDue(ctx, j.DB, now()); merr != nil {
		err = errors.Join(err, fmt.Errorf("recovery: %w", merr))
	} else if n > 0 {
		j.log().Info("expired mandates", "count", n)
	}
	if j.Idempotency != nil {
		n, derr := j.Idempotency.DeleteExpired(ctx, j.DB)
		if derr != nil {
			err = errors.Join(err, fmt.Errorf("recovery: %w", derr))
		} else if n > 0 {
			j.log().Info("deleted expired idempotency keys", "count", n)
		}
	}
	return voided, err
}

func (j *Job) voidStale(ctx context.Context) (int, error) {
	after := j.After
	if after <= 0 {
		after = DefaultAfter
	}
	// The age is measured with the database clock, which also stamped created_at.
	rows, err := j.DB.Query(ctx, `
		SELECT i.id
		FROM payment_intents i
		JOIN authorizations a ON a.intent_id = i.id
		WHERE i.state = 'authorized' AND a.signature IS NULL
		  AND a.created_at <= now() - $1::interval
		  AND EXISTS (SELECT 1 FROM ledger_transactions l WHERE l.intent_id = i.id AND l.kind = 'hold')
		ORDER BY a.created_at
		LIMIT 100`, after)
	if err != nil {
		return 0, fmt.Errorf("recovery: list unsigned holds: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, fmt.Errorf("recovery: list unsigned holds: %w", err)
	}
	// One intent that cannot be voided must not stall the others.
	voided := 0
	var errs []error
	for _, id := range ids {
		ok, err := j.voidUnsigned(ctx, id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			voided++
		}
	}
	return voided, errors.Join(errs...)
}

// voidUnsigned voids the hold if the intent is still authorized and unsigned
// under its row lock (SignIntent takes the same lock).
func (j *Job) voidUnsigned(ctx context.Context, id uuid.UUID) (bool, error) {
	done := false
	err := store.InTx(ctx, j.DB, func(tx pgx.Tx) error {
		in, err := intents.GetForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if in.State != intents.StateAuthorized {
			return nil
		}
		auth, err := intents.GetAuthorization(ctx, tx, id)
		if err != nil {
			return err
		}
		if auth.Signature != nil {
			return nil // signed meanwhile: the finality poller owns it now
		}
		if _, err := ledger.Void(ctx, tx, id, ""); err != nil {
			return err
		}
		if err := intents.Transition(ctx, tx, id, intents.StateAuthorized, intents.StateVoided,
			intents.WithFailureReason(VoidReason)); err != nil {
			return err
		}
		done = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("recovery: void %s: %w", id, err)
	}
	return done, nil
}

func (j *Job) log() *slog.Logger {
	if j.Log != nil {
		return j.Log
	}
	return slog.Default()
}
