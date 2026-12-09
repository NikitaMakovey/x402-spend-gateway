package indexer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Cursor is the last finalized block the indexer fully indexed.
type Cursor struct {
	ChainID int64
	Number  uint64
	Hash    common.Hash
	// Start is the block the cursor was created at; earlier events are not
	// indexed.
	Start     uint64
	UpdatedAt time.Time
}

func (c Cursor) toInternal() cursor { return cursor{number: c.Number, hash: c.Hash} }

// LoadCursor returns the cursor of a chain; ok is false if there is none yet.
func LoadCursor(ctx context.Context, q store.DBTX, chainID *big.Int) (c Cursor, ok bool, err error) {
	var (
		n, start int64
		hash     []byte
	)
	err = q.QueryRow(ctx, `
		SELECT chain_id, last_finalized_number, last_finalized_hash, start_number, updated_at
		FROM indexer_cursor WHERE chain_id = $1`, chainID.Int64()).Scan(&c.ChainID, &n, &hash, &start, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Cursor{}, false, nil
	}
	if err != nil {
		return Cursor{}, false, fmt.Errorf("indexer: load cursor: %w", err)
	}
	c.Number, c.Hash, c.Start = uint64(n), common.BytesToHash(hash), uint64(start) // #nosec G115 -- CHECK >= 0
	return c, true, nil
}

// Event is a decoded token event.
type Event struct {
	BlockNumber uint64
	BlockHash   common.Hash
	TxHash      common.Hash
	LogIndex    uint
	Token       common.Address
	Kind        Kind
	// Authorization events.
	Authorizer common.Address
	Nonce      [32]byte
	// Transfers.
	From, To common.Address
	Value    *big.Int
}

// columns are token, kind, authorizer, nonce, from_addr, to_addr, value.
func (e Event) columns() []any {
	if e.Kind == KindTransfer {
		return []any{e.Token.Bytes(), string(e.Kind), nil, nil, e.From.Bytes(), e.To.Bytes(), store.Numeric(e.Value)}
	}
	return []any{e.Token.Bytes(), string(e.Kind), e.Authorizer.Bytes(), e.Nonce[:], nil, nil, nil}
}

// decodeLogs decodes the token events it recognizes; anything else (another
// event with the same topic 0 but another shape) is logged and skipped.
func decodeLogs(logs []types.Log, log *slog.Logger) []Event {
	var out []Event
	for _, l := range logs {
		e, ok := decodeLog(l)
		if !ok {
			log.Warn("indexer: skipping an undecodable log", "tx", l.TxHash, "index", l.Index, "address", l.Address)
			continue
		}
		out = append(out, e)
	}
	return out
}

func decodeLog(l types.Log) (Event, bool) {
	e := Event{BlockNumber: l.BlockNumber, BlockHash: l.BlockHash, TxHash: l.TxHash, LogIndex: l.Index, Token: l.Address}
	if len(l.Topics) != 3 {
		return Event{}, false
	}
	switch l.Topics[0] {
	case TopicTransfer:
		if len(l.Data) != 32 {
			return Event{}, false
		}
		e.Kind = KindTransfer
		e.From = common.BytesToAddress(l.Topics[1].Bytes())
		e.To = common.BytesToAddress(l.Topics[2].Bytes())
		e.Value = new(big.Int).SetBytes(l.Data)
	case TopicAuthorizationUsed, TopicAuthorizationCanceled:
		e.Kind = KindAuthorizationUsed
		if l.Topics[0] == TopicAuthorizationCanceled {
			e.Kind = KindAuthorizationCanceled
		}
		e.Authorizer = common.BytesToAddress(l.Topics[1].Bytes())
		e.Nonce = l.Topics[2]
	default:
		return Event{}, false
	}
	return e, true
}

// insertFinalizedBlock stores a finalized block, or checks that the stored
// block at that height has the same hash (I8).
func insertFinalizedBlock(ctx context.Context, tx pgx.Tx, chainID *big.Int, h *types.Header) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO chain_blocks (chain_id, number, hash, parent_hash, timestamp, finalized)
		VALUES ($1, $2, $3, $4, $5, true) ON CONFLICT DO NOTHING`,
		chainID.Int64(), h.Number.Int64(), h.Hash().Bytes(), h.ParentHash.Bytes(), int64(h.Time)); err != nil { // #nosec G115 -- unix seconds fit in int64
		return fmt.Errorf("indexer: store block %s: %w", h.Number, err)
	}
	var (
		stored    []byte
		finalized bool
	)
	if err := tx.QueryRow(ctx, `SELECT hash, finalized FROM chain_blocks WHERE chain_id = $1 AND number = $2`,
		chainID.Int64(), h.Number.Int64()).Scan(&stored, &finalized); err != nil {
		return fmt.Errorf("indexer: read block %s: %w", h.Number, err)
	}
	if common.BytesToHash(stored) != h.Hash() || !finalized {
		return fmt.Errorf("%w: block %s is %x in the database, %s on the node", ErrFinalizedHashMismatch, h.Number, stored, h.Hash())
	}
	return nil
}

// insertEvent stores a finalized event; false if it was already stored.
func insertEvent(ctx context.Context, tx pgx.Tx, chainID *big.Int, e Event) (bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO chain_events (chain_id, tx_hash, log_index, block_number, block_hash,
		                          token, kind, authorizer, nonce, from_addr, to_addr, value)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (chain_id, tx_hash, log_index) DO NOTHING`,
		append([]any{chainID.Int64(), e.TxHash.Bytes(), int64(e.LogIndex), int64(e.BlockNumber), e.BlockHash.Bytes()}, // #nosec G115 -- log index and block number fit in int64
			e.columns()...)...)
	if err != nil {
		return false, fmt.Errorf("indexer: store event %s:%d: %w", e.TxHash, e.LogIndex, err)
	}
	return tag.RowsAffected() == 1, nil
}

// linkIntent records the transaction that consumed an authorization on its
// intent (tx_hash can be set once).
func linkIntent(ctx context.Context, tx pgx.Tx, network string, e Event) error {
	if _, err := tx.Exec(ctx, `
		UPDATE payment_intents i SET tx_hash = $1
		FROM authorizations a
		WHERE a.intent_id = i.id AND a.from_addr = $2 AND a.nonce = $3
		  AND i.network = $4 AND i.asset = $5 AND i.tx_hash IS NULL`,
		e.TxHash.Bytes(), e.Authorizer.Bytes(), e.Nonce[:], network, e.Token.Bytes()); err != nil {
		return fmt.Errorf("indexer: link intent of %s: %w", e.TxHash, err)
	}
	return nil
}

// recordDeposit records an inbound transfer as a ledger deposit, unless its
// reference is already in the ledger.
func recordDeposit(ctx context.Context, tx pgx.Tx, chainID *big.Int, network string, e Event) (bool, error) {
	ref := EventRef(chainID, e.TxHash, e.LogIndex)
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ledger_transactions WHERE external_ref = $1)`, ref).Scan(&exists); err != nil {
		return false, fmt.Errorf("indexer: check deposit %s: %w", ref, err)
	}
	if exists {
		return false, nil
	}
	if _, err := ledger.Fund(ctx, tx, ledger.FundRequest{
		Wallet: e.To, Asset: ledgerAsset(network, e.Token), Amount: e.Value, ExternalRef: ref,
	}); err != nil {
		return false, fmt.Errorf("indexer: record deposit %s: %w", ref, err)
	}
	return true, nil
}

// agentWallets returns every agent wallet (disabled agents included: their
// wallets can still move funds).
func agentWallets(ctx context.Context, q store.DBTX) (map[common.Address]bool, error) {
	rows, err := q.Query(ctx, `SELECT wallet_address FROM agents`)
	if err != nil {
		return nil, fmt.Errorf("indexer: agent wallets: %w", err)
	}
	defer rows.Close()
	out := map[common.Address]bool{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out[common.BytesToAddress(b)] = true
	}
	return out, rows.Err()
}
