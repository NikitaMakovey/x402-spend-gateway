// Package ledger is the gateway's double-entry ledger in Postgres.
//
// It records what happens to the agent's funds, not what the policy allows:
// budgets are a projection checked against it. Payments use the two-phase
// (pending/post/void) model of TigerBeetle, with the pending amount kept in a
// dedicated held:{agent} account:
//
//	Fund  wallet:{addr}    Dr / equity:funding   Cr   tokens arrived in the wallet
//	Hold  held:{agent}     Dr / wallet:{addr}    Cr   reserve before signing
//	Post  expense:{origin} Dr / held:{agent}     Cr   transfer finalized onchain
//	Void  wallet:{addr}    Dr / held:{agent}     Cr   transfer can no longer execute
//
// The balance of wallet:{addr} is what the agent can still reserve; the
// wallet's total holdings are wallet:{addr} + held:{agent}, which drop only
// on Post. Each account is per (code, network, asset), and every transaction
// balances per (network, asset); a deferred constraint trigger rejects an
// unbalanced transaction at COMMIT. The ledger tables are append-only, and
// entries can only be added by the database transaction that created their
// ledger transaction.
//
// Balances of the per-agent and per-channel asset accounts (wallet, held,
// escrow, escrow_held) are also kept in ledger_account_balances, a
// projection that triggers update in the database transaction that writes
// the entries (migration 00008). Hold and LockWallet read the available
// balance from it, so their cost does not grow with the wallet's history;
// the database refuses a transaction that leaves a projected account below
// zero (ledger_no_overdraft, at COMMIT), and CheckProjection proves the
// projection equals the sum of the entries. Balance always sums the entries.
//
// The database also ties the ledger to the intents, checked at COMMIT: a hold
// is held:{agent} Dr / wallet:{agent wallet} Cr for exactly the intent's
// amount; a post or void mirrors the hold and commits together with the
// intent becoming settled or voided; and an intent with a hold cannot become
// settled or voided without it. Post and Void therefore belong in the same
// transaction as the intent's transition.
//
// Write operations take a pgx.Tx supplied by the caller, so the gateway
// commits a hold together with the intent and its authorization. Use READ
// COMMITTED (store.InTx; Hold refuses REPEATABLE READ). A failed operation
// can leave the transaction aborted (e.g. after a unique violation); the
// caller must roll it back.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/attribute"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// Asset identifies a token on a network (CAIP-2 network id, token contract).
type Asset struct {
	Network string
	Token   common.Address
}

// Side is the side of an entry, and the normal side of an account.
type Side string

// Sides.
const (
	Debit  Side = "debit"
	Credit Side = "credit"
)

// Kind is the kind of a ledger transaction.
type Kind string

// Transaction kinds.
const (
	KindFund Kind = "fund"
	KindHold Kind = "hold"
	KindPost Kind = "post"
	KindVoid Kind = "void"
	// Batch-settlement channel kinds (ADR-0007, channel.go).
	KindDeposit        Kind = "deposit"
	KindDepositVoid    Kind = "deposit_void"
	KindChannelHold    Kind = "channel_hold"
	KindChannelClaim   Kind = "channel_claim"
	KindChannelRelease Kind = "channel_release"
	KindChannelRefund  Kind = "channel_refund"
)

// EquityFunding is the contra account of external deposits into wallets.
const EquityFunding = "equity:funding"

// WalletAccount is the code of the available balance of a wallet.
func WalletAccount(addr common.Address) string { return "wallet:" + strings.ToLower(addr.Hex()) }

// HeldAccount is the code of the amount reserved for an agent's open intents.
func HeldAccount(agentID uuid.UUID) string { return "held:" + agentID.String() }

// ExpenseAccount is the code of the amount paid to a counterparty origin.
func ExpenseAccount(origin string) string { return "expense:" + origin }

// normalSide: equity is credit-normal, everything else (assets and expenses)
// is debit-normal.
func normalSide(code string) Side {
	if strings.HasPrefix(code, "equity:") {
		return Credit
	}
	return Debit
}

// Errors.
var (
	ErrInvalidAmount     = errors.New("ledger: amount must be positive")
	ErrInsufficientFunds = errors.New("ledger: insufficient available balance")
	ErrDuplicateHold     = errors.New("ledger: intent already has a hold")
	ErrNoHold            = errors.New("ledger: intent has no hold")
	// ErrAlreadyResolved: the hold was already posted or voided (I12).
	// ErrAlreadyPosted and ErrAlreadyVoided wrap it when the kind is known.
	ErrAlreadyResolved = errors.New("ledger: hold already resolved")
	ErrAlreadyPosted   = fmt.Errorf("%w: posted", ErrAlreadyResolved)
	ErrAlreadyVoided   = fmt.Errorf("%w: voided", ErrAlreadyResolved)
	// ErrDuplicateExternalRef: external_ref is already used (I5).
	ErrDuplicateExternalRef = errors.New("ledger: external_ref already recorded")
)

// IsUnbalanced reports whether err is the balance trigger rejecting a
// transaction (returned by COMMIT, since the trigger is deferred).
func IsUnbalanced(err error) bool {
	return store.IsConstraint(err, store.CodeCheckViolation, "ledger_transaction_balanced")
}

// IsAppendOnlyViolation reports whether err is an UPDATE, DELETE or TRUNCATE
// rejected on a ledger table.
func IsAppendOnlyViolation(err error) bool {
	pgErr, ok := store.PgError(err)
	return ok && pgErr.Code == store.CodeInsufficientPrivilege && strings.HasPrefix(pgErr.TableName, "ledger_")
}

// FundRequest is an external deposit into a wallet.
type FundRequest struct {
	Wallet common.Address
	Asset  Asset
	Amount *big.Int
	// ExternalRef identifies the deposit, e.g. "chain:{chainId}:{txHash}:{logIndex}".
	ExternalRef string
}

// Fund credits a wallet with an external deposit.
func Fund(ctx context.Context, tx pgx.Tx, f FundRequest) (uuid.UUID, error) {
	if err := checkAmount(f.Amount); err != nil {
		return uuid.Nil, err
	}
	if f.ExternalRef == "" {
		return uuid.Nil, errors.New("ledger: fund needs an external_ref")
	}
	return record(ctx, tx, KindFund, uuid.Nil, f.ExternalRef, f.Asset, f.Amount,
		WalletAccount(f.Wallet), EquityFunding)
}

// HoldRequest reserves funds for an intent.
type HoldRequest struct {
	IntentID uuid.UUID
	AgentID  uuid.UUID
	Wallet   common.Address
	Asset    Asset
	Amount   *big.Int
}

// Hold moves Amount from wallet:{addr} to held:{agent}. It serializes
// with other holds on the same wallet and fails with ErrInsufficientFunds if
// the available balance is too low.
func Hold(ctx context.Context, tx pgx.Tx, h HoldRequest) (_ uuid.UUID, err error) {
	// The wallet advisory lock below is where concurrent holds on one
	// wallet queue (the span shows the wait).
	ctx, span := telemetry.Start(ctx, "ledger.hold", attribute.String("spendgate.intent_id", h.IntentID.String()))
	defer func() { telemetry.End(span, err) }()
	if err := checkAmount(h.Amount); err != nil {
		return uuid.Nil, err
	}
	if h.IntentID == uuid.Nil || h.AgentID == uuid.Nil {
		return uuid.Nil, errors.New("ledger: hold needs an intent and an agent")
	}
	if _, err := holdTx(ctx, tx, h.IntentID); err == nil {
		return uuid.Nil, ErrDuplicateHold
	} else if !errors.Is(err, ErrNoHold) {
		return uuid.Nil, err
	}

	wallet := WalletAccount(h.Wallet)
	walletID, err := ensureAccount(ctx, tx, wallet, h.Asset)
	if err != nil {
		return uuid.Nil, err
	}
	// Row locks (SELECT ... FOR UPDATE) need UPDATE privilege, which the
	// ledger tables do not grant; a transaction-scoped advisory lock on the
	// account id serializes holds on this wallet instead. The balance read
	// below must see holds committed while we waited for the lock, which
	// REPEATABLE READ (one snapshot per transaction) would hide.
	var isolation string
	if err := tx.QueryRow(ctx, `
		SELECT current_setting('transaction_isolation')
		FROM (SELECT pg_advisory_xact_lock($1, hashint8($2))) AS l`,
		advisoryClassWallet, walletID).Scan(&isolation); err != nil {
		return uuid.Nil, fmt.Errorf("ledger: lock wallet: %w", err)
	}
	if isolation == "repeatable read" {
		return uuid.Nil, errors.New("ledger: Hold needs READ COMMITTED or SERIALIZABLE isolation")
	}
	available, err := accountBalance(ctx, tx, walletID, Debit)
	if err != nil {
		return uuid.Nil, err
	}
	if available.Cmp(h.Amount) < 0 {
		return uuid.Nil, fmt.Errorf("%w: available %s, hold %s", ErrInsufficientFunds, available, h.Amount)
	}
	return record(ctx, tx, KindHold, h.IntentID, "hold:"+h.IntentID.String(), h.Asset, h.Amount,
		HeldAccount(h.AgentID), wallet)
}

// advisoryClassWallet namespaces the ledger's two-key advisory locks.
const advisoryClassWallet int32 = 0x4c47 // "LG"

// PostRequest settles the hold of an intent.
type PostRequest struct {
	IntentID uuid.UUID
	// Origin is the counterparty; the amount goes to expense:{Origin}.
	Origin string
	// ExternalRef is the onchain evidence, unique across the ledger (I5):
	// payments.SettlementRef, "eip3009:{chainId}:{from}:0x{nonce}" with the
	// decimal chain id and the lower-case payer address.
	ExternalRef string
}

// Post moves the full held amount of an intent to expense:{origin}. The
// caller moves the intent to settled in the same transaction.
func Post(ctx context.Context, tx pgx.Tx, p PostRequest) (uuid.UUID, error) {
	if p.Origin == "" || p.ExternalRef == "" {
		return uuid.Nil, errors.New("ledger: post needs an origin and an external_ref")
	}
	h, err := openHold(ctx, tx, p.IntentID)
	if err != nil {
		return uuid.Nil, err
	}
	return record(ctx, tx, KindPost, p.IntentID, p.ExternalRef, h.asset, h.amount,
		ExpenseAccount(p.Origin), h.heldCode)
}

// Void returns the full held amount of an intent to the wallet. The caller
// moves the intent to voided in the same transaction.
// externalRef may be empty; it then defaults to "void:{intent}".
func Void(ctx context.Context, tx pgx.Tx, intentID uuid.UUID, externalRef string) (uuid.UUID, error) {
	if externalRef == "" {
		externalRef = "void:" + intentID.String()
	}
	h, err := openHold(ctx, tx, intentID)
	if err != nil {
		return uuid.Nil, err
	}
	return record(ctx, tx, KindVoid, intentID, externalRef, h.asset, h.amount,
		h.walletCode, h.heldCode)
}

type heldFunds struct {
	asset      Asset
	amount     *big.Int
	heldCode   string // debited by the hold
	walletCode string // credited by the hold
}

// openHold returns the hold of an intent that is neither posted nor voided.
func openHold(ctx context.Context, tx pgx.Tx, intentID uuid.UUID) (heldFunds, error) {
	holdID, err := holdTx(ctx, tx, intentID)
	if err != nil {
		return heldFunds{}, err
	}
	var kind Kind
	err = tx.QueryRow(ctx, `
		SELECT kind FROM ledger_transactions
		WHERE intent_id = $1 AND kind IN ('post', 'void')`, intentID).Scan(&kind)
	switch {
	case err == nil && kind == KindPost:
		return heldFunds{}, ErrAlreadyPosted
	case err == nil:
		return heldFunds{}, ErrAlreadyVoided
	case !errors.Is(err, pgx.ErrNoRows):
		return heldFunds{}, fmt.Errorf("ledger: read resolution: %w", err)
	}

	entries, err := Entries(ctx, tx, holdID)
	if err != nil {
		return heldFunds{}, err
	}
	var h heldFunds
	for _, e := range entries {
		switch e.Side {
		case Debit:
			h.heldCode, h.asset, h.amount = e.Account, e.Asset, e.Amount
		case Credit:
			h.walletCode = e.Account
		}
	}
	if len(entries) != 2 || h.heldCode == "" || h.walletCode == "" {
		return heldFunds{}, fmt.Errorf("ledger: hold %s has an unexpected shape", holdID)
	}
	return h, nil
}

func holdTx(ctx context.Context, q store.DBTX, intentID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := q.QueryRow(ctx, `
		SELECT id FROM ledger_transactions WHERE intent_id = $1 AND kind = 'hold'`, intentID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrNoHold
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("ledger: read hold: %w", err)
	}
	return id, nil
}

// record writes a two-entry transaction: debit dr, credit cr.
func record(ctx context.Context, tx pgx.Tx, kind Kind, intentID uuid.UUID, externalRef string,
	asset Asset, amount *big.Int, dr, cr string,
) (uuid.UUID, error) {
	drID, err := ensureAccount(ctx, tx, dr, asset)
	if err != nil {
		return uuid.Nil, err
	}
	crID, err := ensureAccount(ctx, tx, cr, asset)
	if err != nil {
		return uuid.Nil, err
	}
	var intent *uuid.UUID
	if intentID != uuid.Nil {
		intent = &intentID
	}
	var txID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO ledger_transactions (intent_id, kind, external_ref)
		VALUES ($1, $2, $3) RETURNING id`, intent, kind, externalRef).Scan(&txID)
	switch {
	case store.IsConstraint(err, store.CodeUniqueViolation, "ledger_transactions_hold_per_intent"):
		return uuid.Nil, ErrDuplicateHold
	case store.IsConstraint(err, store.CodeUniqueViolation, "ledger_transactions_resolution_per_intent"):
		return uuid.Nil, ErrAlreadyResolved
	case store.IsConstraint(err, store.CodeUniqueViolation, "ledger_transactions_external_ref_key"):
		return uuid.Nil, fmt.Errorf("%w: %s", ErrDuplicateExternalRef, externalRef)
	case err != nil:
		return uuid.Nil, fmt.Errorf("ledger: insert %s transaction: %w", kind, err)
	}
	n := store.Numeric(amount)
	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (tx_id, account_id, direction, amount)
		VALUES ($1, $2, 'debit', $4), ($1, $3, 'credit', $4)`, txID, drID, crID, n); err != nil {
		return uuid.Nil, fmt.Errorf("ledger: insert %s entries: %w", kind, err)
	}
	return txID, nil
}

// ensureAccount returns the id of (code, asset), creating the account if needed.
func ensureAccount(ctx context.Context, tx pgx.Tx, code string, asset Asset) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `
		INSERT INTO ledger_accounts (code, network, asset, normal_side)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (code, network, asset) DO NOTHING
		RETURNING id`, code, asset.Network, asset.Token.Bytes(), normalSide(code)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Created by someone else, possibly by a transaction that committed
		// after this statement's snapshot: read it in a new statement.
		err = tx.QueryRow(ctx, `
			SELECT id FROM ledger_accounts WHERE code = $1 AND network = $2 AND asset = $3`,
			code, asset.Network, asset.Token.Bytes()).Scan(&id)
	}
	if err != nil {
		return 0, fmt.Errorf("ledger: account %s: %w", code, err)
	}
	return id, nil
}

func checkAmount(v *big.Int) error {
	if v == nil || v.Sign() <= 0 {
		return ErrInvalidAmount
	}
	return nil
}

// IsOverdraft reports whether err is the database refusing a transaction
// that leaves a wallet, held or escrow account below zero (returned by
// COMMIT: the check is deferred).
func IsOverdraft(err error) bool {
	return store.IsConstraint(err, store.CodeCheckViolation, "ledger_no_overdraft")
}

// Balance returns the balance of an account on its normal side (debits minus
// credits for wallet/held/expense, credits minus debits for equity). An
// account that does not exist yet has balance zero.
func Balance(ctx context.Context, q store.DBTX, code string, asset Asset) (*big.Int, error) {
	var n pgtype.Numeric
	err := q.QueryRow(ctx, `
		SELECT coalesce(sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END), 0)
		FROM ledger_accounts a
		LEFT JOIN ledger_entries e ON e.account_id = a.id
		WHERE a.code = $1 AND a.network = $2 AND a.asset = $3`,
		code, asset.Network, asset.Token.Bytes()).Scan(&n)
	if err != nil {
		return nil, fmt.Errorf("ledger: balance %s: %w", code, err)
	}
	return normalize(n, normalSide(code))
}

// ProjectedBalance is Balance read from ledger_account_balances for a
// projected account (wallet, held, escrow, escrow_held): one row, whatever
// the account's history. Use it on the request path, under the lock that
// serializes the account's writers; Balance stays the sum of the entries.
// An account that is not projected, or does not exist yet, is summed.
func ProjectedBalance(ctx context.Context, q store.DBTX, code string, asset Asset) (*big.Int, error) {
	var n pgtype.Numeric
	err := q.QueryRow(ctx, `
		SELECT b.balance FROM ledger_accounts a JOIN ledger_account_balances b ON b.account_id = a.id
		WHERE a.code = $1 AND a.network = $2 AND a.asset = $3`,
		code, asset.Network, asset.Token.Bytes()).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return Balance(ctx, q, code, asset)
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: projected balance %s: %w", code, err)
	}
	return normalize(n, normalSide(code))
}

// accountBalance reads a projected account's balance from
// ledger_account_balances (one row, whatever the account's history), and
// sums the entries of an account that is not projected.
func accountBalance(ctx context.Context, q store.DBTX, accountID int64, side Side) (*big.Int, error) {
	var n pgtype.Numeric
	err := q.QueryRow(ctx, `
		SELECT balance FROM ledger_account_balances WHERE account_id = $1`, accountID).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, `
			SELECT coalesce(sum(CASE direction WHEN 'debit' THEN amount ELSE -amount END), 0)
			FROM ledger_entries WHERE account_id = $1`, accountID).Scan(&n)
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: balance of account %d: %w", accountID, err)
	}
	return normalize(n, side)
}

func normalize(n pgtype.Numeric, side Side) (*big.Int, error) {
	v, err := store.BigInt(n)
	if err != nil {
		return nil, err
	}
	if side == Credit {
		v.Neg(v)
	}
	return v, nil
}

// Available is the balance of wallet:{addr}: what can still be held.
func Available(ctx context.Context, q store.DBTX, wallet common.Address, asset Asset) (*big.Int, error) {
	return Balance(ctx, q, WalletAccount(wallet), asset)
}

// Held is the balance of held:{agent}: reserved for open intents.
func Held(ctx context.Context, q store.DBTX, agentID uuid.UUID, asset Asset) (*big.Int, error) {
	return Balance(ctx, q, HeldAccount(agentID), asset)
}

// TrialBalance returns total debits minus total credits over every account of
// an asset. It is zero for a consistent ledger.
func TrialBalance(ctx context.Context, q store.DBTX, asset Asset) (*big.Int, error) {
	var n pgtype.Numeric
	err := q.QueryRow(ctx, `
		SELECT coalesce(sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END), 0)
		FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
		WHERE a.network = $1 AND a.asset = $2`, asset.Network, asset.Token.Bytes()).Scan(&n)
	if err != nil {
		return nil, fmt.Errorf("ledger: trial balance: %w", err)
	}
	return store.BigInt(n)
}

// Entry is a ledger entry joined with its account.
type Entry struct {
	Account string
	Asset   Asset
	Side    Side
	Amount  *big.Int
}

// Entries returns the entries of a transaction, debits first.
func Entries(ctx context.Context, q store.DBTX, txID uuid.UUID) ([]Entry, error) {
	rows, err := q.Query(ctx, `
		SELECT a.code, a.network, a.asset, e.direction, e.amount
		FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
		WHERE e.tx_id = $1
		ORDER BY e.direction DESC, e.id`, txID)
	if err != nil {
		return nil, fmt.Errorf("ledger: entries: %w", err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var (
			e     Entry
			token []byte
			n     pgtype.Numeric
		)
		if err := rows.Scan(&e.Account, &e.Asset.Network, &token, &e.Side, &n); err != nil {
			return nil, fmt.Errorf("ledger: entries: %w", err)
		}
		e.Asset.Token = common.BytesToAddress(token)
		if e.Amount, err = store.BigInt(n); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Resolution returns how the hold of an intent ended: KindPost, KindVoid, or
// "" while it is open. It returns ErrNoHold if there is no hold.
func Resolution(ctx context.Context, q store.DBTX, intentID uuid.UUID) (Kind, error) {
	if _, err := holdTx(ctx, q, intentID); err != nil {
		return "", err
	}
	var kind Kind
	err := q.QueryRow(ctx, `
		SELECT kind FROM ledger_transactions
		WHERE intent_id = $1 AND kind IN ('post', 'void')`, intentID).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("ledger: resolution: %w", err)
	}
	return kind, nil
}
