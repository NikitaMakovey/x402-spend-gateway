package recovery

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// BatchVoidReason is the failure reason of a voided batch intent.
const BatchVoidReason = "recovery: channel payment without a signed voucher (the request did not finish)"

// voidStaleBatch voids batch-settlement intents still authorized without a
// signed voucher after After (the request crashed or gave up before
// signing), with their unsigned deposit reservations (ADR-0007). Nothing
// they reserved was signed, so nothing can be claimed or executed.
func (j *Job) voidStaleBatch(ctx context.Context) (int, error) {
	after := j.After
	if after <= 0 {
		after = DefaultAfter
	}
	rows, err := j.DB.Query(ctx, `
		SELECT i.id FROM payment_intents i
		WHERE i.scheme = 'batch-settlement' AND i.state = 'authorized' AND i.updated_at <= now() - $1::interval
		  AND NOT EXISTS (SELECT 1 FROM channel_vouchers v WHERE v.intent_id = i.id AND v.signature IS NOT NULL)
		  AND NOT EXISTS (SELECT 1 FROM intent_payloads p WHERE p.intent_id = i.id)
		ORDER BY i.updated_at
		LIMIT 100`, after)
	if err != nil {
		return 0, fmt.Errorf("recovery: list unsigned channel payments: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, fmt.Errorf("recovery: list unsigned channel payments: %w", err)
	}
	voided := 0
	var errs []error
	for _, id := range ids {
		var ok bool
		err := store.InTx(ctx, j.DB, func(tx pgx.Tx) error {
			var signed bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM channel_vouchers WHERE intent_id = $1 AND signature IS NOT NULL)`,
				id).Scan(&signed); err != nil || signed {
				return err
			}
			var err error
			ok, err = channels.VoidIntent(ctx, tx, id, BatchVoidReason)
			return err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("recovery: void channel payment %s: %w", id, err))
			continue
		}
		if ok {
			voided++
			j.log().Info("voided unsigned channel payment", "intent", id)
		}
	}
	return voided, errors.Join(errs...)
}
