package ledger

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// EscrowAccount is the code of what an agent has in a batch-settlement
// channel and has not promised to the seller (ADR-0007).
func EscrowAccount(channelID [32]byte) string { return "escrow:0x" + hex.EncodeToString(channelID[:]) }

// EscrowHeldAccount is the code of the part of a channel's escrow covered by
// signed, unclaimed voucher ceilings: the channel's hold.
func EscrowHeldAccount(channelID [32]byte) string {
	return "escrow_held:0x" + hex.EncodeToString(channelID[:])
}

// ChannelEntry is one channel ledger transaction: a two-entry transfer of
// Amount from Credit to Debit on the channel's asset. The database checks
// the shape of each kind (ledger_channel_shape), the channel's I13 balances
// (channels_ledger_consistent) and, for holds, claims and releases, moves
// the budget of Period (budgets_project_channel).
type ChannelEntry struct {
	Kind        Kind
	ChannelID   [32]byte
	IntentID    uuid.UUID // uuid.Nil: none
	Period      *time.Time
	Asset       Asset
	Amount      *big.Int
	ExternalRef string
	Debit       string
	Credit      string
}

// RecordChannel writes a channel transaction. It does not lock anything:
// the caller holds the channel row (and the wallet lock for a deposit).
func RecordChannel(ctx context.Context, tx pgx.Tx, e ChannelEntry) (uuid.UUID, error) {
	if err := checkAmount(e.Amount); err != nil {
		return uuid.Nil, err
	}
	if e.ExternalRef == "" || e.Debit == "" || e.Credit == "" {
		return uuid.Nil, errors.New("ledger: channel entry needs an external_ref and both accounts")
	}
	drID, err := ensureAccount(ctx, tx, e.Debit, e.Asset)
	if err != nil {
		return uuid.Nil, err
	}
	crID, err := ensureAccount(ctx, tx, e.Credit, e.Asset)
	if err != nil {
		return uuid.Nil, err
	}
	var intent *uuid.UUID
	if e.IntentID != uuid.Nil {
		intent = &e.IntentID
	}
	var period *string
	if e.Period != nil {
		d := e.Period.UTC().Format(time.DateOnly)
		period = &d
	}
	n := store.Numeric(e.Amount)
	var txID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO ledger_transactions (intent_id, kind, external_ref, channel_id, period_start, amount)
		VALUES ($1, $2, $3, $4, $5::date, $6) RETURNING id`,
		intent, e.Kind, e.ExternalRef, e.ChannelID[:], period, n).Scan(&txID)
	switch {
	case store.IsConstraint(err, store.CodeUniqueViolation, "ledger_transactions_external_ref_key"):
		return uuid.Nil, fmt.Errorf("%w: %s", ErrDuplicateExternalRef, e.ExternalRef)
	case err != nil:
		return uuid.Nil, fmt.Errorf("ledger: insert %s transaction: %w", e.Kind, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (tx_id, account_id, direction, amount)
		VALUES ($1, $2, 'debit', $4), ($1, $3, 'credit', $4)`, txID, drID, crID, n); err != nil {
		return uuid.Nil, fmt.Errorf("ledger: insert %s entries: %w", e.Kind, err)
	}
	return txID, nil
}

// LockWallet takes the wallet's overdraft lock (the advisory lock Hold
// takes) and returns its available balance. Deposits into channels take it,
// so they serialize with holds on the same wallet.
func LockWallet(ctx context.Context, tx pgx.Tx, wallet common.Address, asset Asset) (*big.Int, error) {
	walletID, err := ensureAccount(ctx, tx, WalletAccount(wallet), asset)
	if err != nil {
		return nil, err
	}
	var isolation string
	if err := tx.QueryRow(ctx, `
		SELECT current_setting('transaction_isolation')
		FROM (SELECT pg_advisory_xact_lock($1, hashint8($2))) AS l`,
		advisoryClassWallet, walletID).Scan(&isolation); err != nil {
		return nil, fmt.Errorf("ledger: lock wallet: %w", err)
	}
	if isolation == "repeatable read" {
		return nil, errors.New("ledger: LockWallet needs READ COMMITTED or SERIALIZABLE isolation")
	}
	return accountBalance(ctx, tx, walletID, Debit)
}
