package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	bsclient "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement/client"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// ClientStorage is the SDK client's channel session store, on
// channels.sdk_state. It is a cache of what the seller charged (the
// cumulative base of the next voucher) and of the onchain balance; the
// ledger never reads it. Losing it costs a corrective 402 round trip.
type ClientStorage struct {
	DB store.DBTX
}

var _ bsclient.ClientChannelStorage = (*ClientStorage)(nil)

const storageTimeout = 5 * time.Second

// Get implements bsclient.ClientChannelStorage.
func (s *ClientStorage) Get(channelID string) (*bsclient.BatchSettlementClientContext, error) {
	id, err := ParseID(channelID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	var raw []byte
	err = s.DB.QueryRow(ctx, `SELECT sdk_state FROM channels WHERE id = $1`, id[:]).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && raw == nil) {
		return nil, nil //nolint:nilnil // the SDK's "no session"
	}
	if err != nil {
		return nil, fmt.Errorf("channels: sdk state: %w", err)
	}
	var c bsclient.BatchSettlementClientContext
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("channels: sdk state: %w", err)
	}
	return &c, nil
}

// Set implements bsclient.ClientChannelStorage.
func (s *ClientStorage) Set(channelID string, c *bsclient.BatchSettlementClientContext) error {
	id, err := ParseID(channelID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	tag, err := s.DB.Exec(ctx, `UPDATE channels SET sdk_state = $2 WHERE id = $1`, id[:], raw)
	if err != nil {
		return fmt.Errorf("channels: sdk state: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: %s", ErrNotFound, channelID)
	}
	return nil
}

// Delete implements bsclient.ClientChannelStorage.
func (s *ClientStorage) Delete(channelID string) error {
	id, err := ParseID(channelID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if _, err := s.DB.Exec(ctx, `UPDATE channels SET sdk_state = NULL WHERE id = $1`, id[:]); err != nil {
		return fmt.Errorf("channels: sdk state: %w", err)
	}
	return nil
}
