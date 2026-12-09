package channels

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Lease defaults (CHANNEL_LEASE_TIMEOUT, CHANNEL_LEASE_WAIT).
const (
	DefaultLeaseTimeout = 60 * time.Second
	DefaultLeaseWait    = 2 * time.Second
	leasePoll           = 50 * time.Millisecond
)

// AcquireLease makes the caller the channel's only payer until it releases
// the lease or the lease expires (ttl): one request per channel at a time,
// from building the payload to recording the seller's answer (the seller
// enforces the same rule). It waits up to wait for a busy channel, then
// returns ErrBusy.
func AcquireLease(ctx context.Context, q store.DBTX, id [32]byte, ttl, wait time.Duration) (uuid.UUID, error) {
	token := uuid.New()
	deadline := time.Now().Add(wait)
	for {
		tag, err := q.Exec(ctx, `
			UPDATE channels SET lease_token = $2, lease_until = now() + $3::interval
			WHERE id = $1 AND (lease_token IS NULL OR lease_until < now())`, id[:], token, ttl)
		if err != nil {
			return uuid.Nil, fmt.Errorf("channels: lease: %w", err)
		}
		if tag.RowsAffected() == 1 {
			return token, nil
		}
		if !time.Now().Before(deadline) {
			return uuid.Nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			return uuid.Nil, ctx.Err()
		case <-time.After(leasePoll):
		}
	}
}

// ReleaseLease ends the lease if the caller still holds it.
func ReleaseLease(ctx context.Context, q store.DBTX, id [32]byte, token uuid.UUID) error {
	if _, err := q.Exec(ctx, `UPDATE channels SET lease_token = NULL, lease_until = NULL
		WHERE id = $1 AND lease_token = $2`, id[:], token); err != nil {
		return fmt.Errorf("channels: release lease: %w", err)
	}
	return nil
}
