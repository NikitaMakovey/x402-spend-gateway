package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// ErrNoPayload: the intent has no stored payload.
var ErrNoPayload = errors.New("channels: no stored payload")

// StorePayload records the payload of an attempt before it is sent, so a
// retry re-sends it instead of signing again (I4). Append-only.
func StorePayload(ctx context.Context, q store.DBTX, intentID uuid.UUID, attempt int, p types.PaymentPayload) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO intent_payloads (intent_id, attempt, payload) VALUES ($1, $2, $3)`,
		intentID, attempt, raw); err != nil {
		return fmt.Errorf("channels: store payload: %w", err)
	}
	return nil
}

// LastPayload returns the payload of the intent's last attempt.
func LastPayload(ctx context.Context, q store.DBTX, intentID uuid.UUID) (types.PaymentPayload, int, error) {
	var (
		raw     []byte
		attempt int
	)
	err := q.QueryRow(ctx, `SELECT payload, attempt FROM intent_payloads WHERE intent_id = $1
		ORDER BY attempt DESC LIMIT 1`, intentID).Scan(&raw, &attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.PaymentPayload{}, 0, ErrNoPayload
	}
	if err != nil {
		return types.PaymentPayload{}, 0, fmt.Errorf("channels: load payload: %w", err)
	}
	var p types.PaymentPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return types.PaymentPayload{}, 0, fmt.Errorf("channels: decode payload: %w", err)
	}
	return p, attempt, nil
}

// HasSignedVoucher reports whether the intent signed a voucher.
func HasSignedVoucher(ctx context.Context, q store.DBTX, intentID uuid.UUID) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM channel_vouchers WHERE intent_id = $1 AND signature IS NOT NULL)`,
		intentID).Scan(&ok)
	return ok, err
}
