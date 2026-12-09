package finality

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// voidDeposits voids the signed channel deposits of the network whose
// authorization is unused at the finalized block and expired by its
// timestamp: they can never execute. A used one is left to the indexer,
// which books it from the contract's Deposited event.
func (p *Poller) voidDeposits(ctx context.Context, head *types.Header) (int, error) {
	rows, err := p.DB.Query(ctx, `
		SELECT d.id, c.token, d.from_addr, d.nonce, d.valid_before
		FROM channel_deposits d JOIN channels c ON c.id = d.channel_id
		WHERE c.network = $1 AND d.state = 'reserved' AND d.signature IS NOT NULL AND d.valid_before <= $2
		ORDER BY d.created_at LIMIT $3`, p.Network, int64(head.Time), p.batch()) // #nosec G115 -- unix seconds
	if err != nil {
		return 0, fmt.Errorf("finality: list deposits: %w", err)
	}
	type dep struct {
		id          uuid.UUID
		token, from common.Address
		nonce       [32]byte
		validBefore int64
	}
	var deps []dep
	for rows.Next() {
		var (
			d               dep
			tok, from, nonc []byte
		)
		if err := rows.Scan(&d.id, &tok, &from, &nonc, &d.validBefore); err != nil {
			rows.Close()
			return 0, err
		}
		d.token, d.from = common.BytesToAddress(tok), common.BytesToAddress(from)
		copy(d.nonce[:], nonc)
		deps = append(deps, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	voided := 0
	var errs []error
	for _, d := range deps {
		used, err := p.authorizationState(ctx, d.token, d.from, d.nonce, head)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if used {
			continue
		}
		reason := fmt.Sprintf("deposit authorization unused at finalized block %s (timestamp %d >= validBefore %d)",
			head.Number, head.Time, d.validBefore)
		var ok bool
		err = store.InTx(ctx, p.DB, func(tx pgx.Tx) error {
			var err error
			ok, err = channels.VoidDeposit(ctx, tx, d.id, reason)
			return err
		})
		if err != nil && !errors.Is(err, channels.ErrDepositUnknown) {
			errs = append(errs, fmt.Errorf("finality: void deposit %s: %w", d.id, err))
			continue
		}
		if ok {
			voided++
			p.log().Info("channel deposit voided", "deposit", d.id, "reason", reason)
		}
	}
	return voided, errors.Join(errs...)
}
