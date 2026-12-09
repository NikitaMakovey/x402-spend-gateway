package channels

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Event kinds of the batch-settlement contract (channel_events.kind).
const (
	EventDeposited         = "deposited"
	EventClaimed           = "claimed"
	EventRefunded          = "refunded"
	EventWithdrawInitiated = "withdraw_initiated"
	EventWithdrawFinalized = "withdraw_finalized"
	EventChannelClosed     = "channel_closed"
)

// Event is a finalized contract event of a channel.
type Event struct {
	ChainID   *big.Int
	TxHash    common.Hash
	LogIndex  uint
	Kind      string
	ChannelID [32]byte
	Sender    *common.Address
	// Amount: Deposited amount, Claimed claimAmount, Refunded and
	// WithdrawFinalized amount, WithdrawInitiated amount.
	Amount *big.Int
	// NewTotal: Deposited newBalance, Claimed newTotalClaimed.
	NewTotal      *big.Int
	FinalizeAfter int64
}

// Ref is the event's reference: {chainId}:0x{tx}:{logIndex}.
func (e Event) Ref() string {
	return fmt.Sprintf("%s:0x%x:%d", e.ChainID, e.TxHash, e.LogIndex)
}

// Applied is what ApplyFinalized did.
type Applied struct {
	Known           bool     // the channel is one of ours
	Claimed         *big.Int // booked claim delta
	Refunded        *big.Int // booked refund
	DepositMatched  bool
	Settled, Voided int
}

// ApplyFinalized books a finalized contract event of an agent channel, in
// the indexer's range transaction (after the range's token events are
// stored: a deposit is matched with the AuthorizationUsed of its
// transaction). Idempotent by the ledger references. Events of unknown
// channels are ignored.
//
//   - deposited: the deposit reservation whose (from, nonce) the same
//     transaction used becomes deposited, deposit_final += amount; a deposit
//     without one is not booked (someone else's money; recon reports it);
//   - claimed: claimed rises to least(newTotalClaimed, signed_ceiling, our
//     finalized deposits - refunded), posted as channel_claim per held
//     period, oldest first; intents covered by claimed are settled. What the
//     chain claimed above the ceiling is reported by recon, never booked;
//   - refunded / withdraw_finalized: refunded rises (capped at what is ours
//     and unclaimed), the exposure is released, the refund moves escrow back
//     to the wallet; intents above the new exposure are voided;
//   - withdraw_initiated: withdraw_finalize_after;
//   - channel_closed: status closed.
func ApplyFinalized(ctx context.Context, tx pgx.Tx, e Event) (Applied, error) {
	ch, err := lock(ctx, tx, e.ChannelID)
	if errors.Is(err, ErrNotFound) {
		return Applied{}, nil
	}
	if err != nil {
		return Applied{}, err
	}
	a := Applied{Known: true}
	switch e.Kind {
	case EventDeposited:
		return a, applyDeposited(ctx, tx, ch, e, &a)
	case EventClaimed:
		return a, applyClaimed(ctx, tx, ch, e, &a)
	case EventRefunded, EventWithdrawFinalized:
		return a, applyRefund(ctx, tx, ch, e, &a)
	case EventWithdrawInitiated:
		_, err := tx.Exec(ctx, `UPDATE channels SET withdraw_finalize_after = $2 WHERE id = $1`, ch.ID[:], e.FinalizeAfter)
		return a, wrap("withdraw initiated", err)
	case EventChannelClosed:
		_, err := tx.Exec(ctx, `UPDATE channels SET status = 'closed' WHERE id = $1`, ch.ID[:])
		return a, wrap("channel closed", err)
	}
	return a, fmt.Errorf("channels: unknown event kind %q", e.Kind)
}

func wrap(what string, err error) error {
	if err != nil {
		return fmt.Errorf("channels: %s: %w", what, err)
	}
	return nil
}

func applyDeposited(ctx context.Context, tx pgx.Tx, ch Channel, e Event, a *Applied) error {
	if _, err := tx.Exec(ctx, `UPDATE channels SET onchain_balance = $2,
		status = CASE WHEN $2 > onchain_total_claimed THEN 'open' ELSE status END WHERE id = $1`,
		ch.ID[:], store.Numeric(e.NewTotal)); err != nil {
		return fmt.Errorf("channels: deposited: %w", err)
	}
	var depositID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT d.id FROM channel_deposits d
		JOIN chain_events u ON u.chain_id = $2 AND u.tx_hash = $3 AND u.kind = 'authorization_used'
		                   AND u.authorizer = d.from_addr AND u.nonce = d.nonce AND u.token = $5
		WHERE d.channel_id = $1 AND d.state = 'reserved' AND d.amount = $4
		ORDER BY d.created_at LIMIT 1`,
		ch.ID[:], e.ChainID.Int64(), e.TxHash.Bytes(), store.Numeric(e.Amount), ch.Token.Bytes()).Scan(&depositID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // not ours: recon reports channel_unknown_deposit
	}
	if err != nil {
		return fmt.Errorf("channels: match deposit: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE channel_deposits SET state = 'deposited', deposit_tx = $2 WHERE id = $1`,
		depositID, e.TxHash.Bytes()); err != nil {
		return fmt.Errorf("channels: deposit executed: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE channels SET deposit_final = deposit_final + $2 WHERE id = $1`,
		ch.ID[:], store.Numeric(e.Amount)); err != nil {
		return fmt.Errorf("channels: deposit final: %w", err)
	}
	a.DepositMatched = true
	return nil
}

func applyClaimed(ctx context.Context, tx pgx.Tx, ch Channel, e Event, a *Applied) error {
	if _, err := tx.Exec(ctx, `UPDATE channels SET onchain_total_claimed = greatest(onchain_total_claimed, $2) WHERE id = $1`,
		ch.ID[:], store.Numeric(e.NewTotal)); err != nil {
		return fmt.Errorf("channels: claimed: %w", err)
	}
	// What the seller can have claimed of ours: the signed ceiling, and our
	// executed deposits less refunds.
	limit := minOf(e.NewTotal, ch.SignedCeiling, new(big.Int).Sub(ch.DepositFinal, ch.Refunded))
	delta := new(big.Int).Sub(limit, ch.Claimed)
	a.Claimed = new(big.Int)
	if delta.Sign() <= 0 {
		return nil
	}
	if err := consume(ctx, tx, ch, delta, ledger.KindChannelClaim, "bs:claim:"+e.Ref()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE channels SET claimed = claimed + $2 WHERE id = $1`,
		ch.ID[:], store.Numeric(delta)); err != nil {
		return fmt.Errorf("channels: claimed: %w", err)
	}
	ch.Claimed = new(big.Int).Add(ch.Claimed, delta)
	a.Claimed = delta
	if err := rebalance(ctx, tx, ch, nil, "claim:"+e.Ref()); err != nil {
		return err
	}
	n, err := resolveIntents(ctx, tx, ch, intents.StateSettled, ch.Claimed, "")
	a.Settled = n
	return err
}

func applyRefund(ctx context.Context, tx pgx.Tx, ch Channel, e Event, a *Applied) error {
	if _, err := tx.Exec(ctx, `UPDATE channels SET onchain_balance = greatest(0, onchain_balance - $2) WHERE id = $1`,
		ch.ID[:], store.Numeric(e.Amount)); err != nil {
		return fmt.Errorf("channels: refund: %w", err)
	}
	// Ours and unclaimed: our executed deposits less refunds and claims.
	ours := new(big.Int).Sub(ch.DepositFinal, ch.Refunded)
	ours.Sub(ours, ch.Claimed)
	r := minOf(e.Amount, ours)
	a.Refunded = new(big.Int)
	if r.Sign() > 0 {
		if _, err := tx.Exec(ctx, `UPDATE channels SET refunded = refunded + $2 WHERE id = $1`,
			ch.ID[:], store.Numeric(r)); err != nil {
			return fmt.Errorf("channels: refund: %w", err)
		}
		ch.Refunded = new(big.Int).Add(ch.Refunded, r)
		if err := rebalance(ctx, tx, ch, nil, e.Kind+":"+e.Ref()); err != nil {
			return err
		}
		if _, err := ledger.RecordChannel(ctx, tx, ledger.ChannelEntry{
			Kind: ledger.KindChannelRefund, ChannelID: ch.ID, Asset: ch.Asset(), Amount: r,
			ExternalRef: "bs:refund:" + e.Ref(),
			Debit:       ledger.WalletAccount(ch.Payer), Credit: ledger.EscrowAccount(ch.ID),
		}); err != nil {
			return err
		}
		a.Refunded = r
		n, err := resolveIntents(ctx, tx, ch, intents.StateVoided, new(big.Int).Add(ch.Exposure(), ch.Claimed),
			"the channel was refunded below the payment's voucher ceiling")
		if err != nil {
			return err
		}
		a.Voided = n
	}
	if _, err := tx.Exec(ctx, `UPDATE channels SET status = 'closed' WHERE id = $1 AND onchain_balance <= onchain_total_claimed`,
		ch.ID[:]); err != nil {
		return fmt.Errorf("channels: close: %w", err)
	}
	return nil
}

// resolveIntents moves the channel's open batch intents with a signed
// voucher: to settled those whose highest ceiling is at most bound, to
// voided those whose highest ceiling is above bound.
func resolveIntents(ctx context.Context, tx pgx.Tx, ch Channel, to intents.State, bound *big.Int, reason string) (int, error) {
	cmp := "<="
	if to == intents.StateVoided {
		cmp = ">"
	}
	rows, err := tx.Query(ctx, `
		SELECT i.id, i.state FROM payment_intents i
		JOIN channel_vouchers v ON v.intent_id = i.id AND v.signature IS NOT NULL
		WHERE v.channel_id = $1 AND i.state IN ('authorized', 'submitted')
		GROUP BY i.id, i.state
		HAVING max(v.ceiling) `+cmp+` $2
		ORDER BY i.id`, ch.ID[:], store.Numeric(bound))
	if err != nil {
		return 0, fmt.Errorf("channels: intents to resolve: %w", err)
	}
	type st struct {
		id    uuid.UUID
		state intents.State
	}
	var todo []st
	for rows.Next() {
		var s st
		if err := rows.Scan(&s.id, &s.state); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, s := range todo {
		var opts []intents.TransitionOption
		if reason != "" {
			opts = append(opts, intents.WithFailureReason(reason))
		}
		if err := intents.Transition(ctx, tx, s.id, s.state, to, opts...); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}

// VoidDeposit voids a reserved deposit that can no longer execute (its
// authorization unused at a finalized block past validBefore, or never
// signed): deposit_void moves the escrow back to the wallet, the exposure
// that relied on it is released, the deposit's intent is voided when it is
// still open and nothing it signed stays claimable. Lock order: channel,
// then the deposit and the intents. It returns false when the deposit is no
// longer reserved.
func VoidDeposit(ctx context.Context, tx pgx.Tx, depositID uuid.UUID, reason string) (bool, error) {
	var (
		chID     []byte
		intentID uuid.UUID
	)
	if err := tx.QueryRow(ctx, `SELECT channel_id, intent_id FROM channel_deposits WHERE id = $1`, depositID).
		Scan(&chID, &intentID); errors.Is(err, pgx.ErrNoRows) {
		return false, ErrDepositUnknown
	} else if err != nil {
		return false, fmt.Errorf("channels: read deposit: %w", err)
	}
	var id [32]byte
	copy(id[:], chID)
	ch, err := lock(ctx, tx, id)
	if err != nil {
		return false, err
	}
	var (
		state  string
		amount pgtype.Numeric
	)
	if err := tx.QueryRow(ctx, `SELECT state, amount FROM channel_deposits WHERE id = $1 FOR UPDATE`, depositID).
		Scan(&state, &amount); err != nil {
		return false, fmt.Errorf("channels: lock deposit: %w", err)
	}
	if state != "reserved" {
		return false, nil
	}
	amt, err := store.BigInt(amount)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE channel_deposits SET state = 'voided' WHERE id = $1`, depositID); err != nil {
		return false, fmt.Errorf("channels: void deposit: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE channels SET deposit_voided = deposit_voided + $2 WHERE id = $1`,
		ch.ID[:], store.Numeric(amt)); err != nil {
		return false, fmt.Errorf("channels: void deposit: %w", err)
	}
	ch.DepositVoided = new(big.Int).Add(ch.DepositVoided, amt)
	if err := rebalance(ctx, tx, ch, nil, "deposit_void:"+depositID.String()); err != nil {
		return false, err
	}
	if _, err := ledger.RecordChannel(ctx, tx, ledger.ChannelEntry{
		Kind: ledger.KindDepositVoid, ChannelID: ch.ID, IntentID: intentID, Asset: ch.Asset(), Amount: amt,
		ExternalRef: "bs:deposit_void:" + depositID.String(),
		Debit:       ledger.WalletAccount(ch.Payer), Credit: ledger.EscrowAccount(ch.ID),
	}); err != nil {
		return false, err
	}
	if _, err := resolveIntents(ctx, tx, ch, intents.StateVoided, new(big.Int).Add(ch.Exposure(), ch.Claimed), reason); err != nil {
		return false, err
	}
	// The deposit's own intent, when it never got a signed voucher.
	in, err := intents.Get(ctx, tx, intentID)
	if err != nil {
		return false, err
	}
	if in.State == intents.StateAuthorized || in.State == intents.StateSubmitted {
		var signed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM channel_vouchers WHERE intent_id = $1 AND signature IS NOT NULL)`,
			intentID).Scan(&signed); err != nil {
			return false, err
		}
		if !signed {
			if err := intents.Transition(ctx, tx, in.ID, in.State, intents.StateVoided, intents.WithFailureReason(reason)); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// VoidIntent voids an open batch intent that never got a signed voucher
// (recovery job; a resume that finds the payload lost; a payment that
// failed before it was sent). The channel is locked first; its unsigned
// deposit reservations are voided too. An intent with a stored payload is
// not voided: that payload left (or may have left) the gateway, so its
// voucher can still be claimed; the intent is marked submitted instead
// and the claims settle it (returns false).
func VoidIntent(ctx context.Context, tx pgx.Tx, intentID uuid.UUID, reason string) (bool, error) {
	var chID []byte
	err := tx.QueryRow(ctx, `
		SELECT channel_id FROM channel_vouchers WHERE intent_id = $1
		UNION SELECT channel_id FROM channel_deposits WHERE intent_id = $1 LIMIT 1`, intentID).Scan(&chID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("channels: intent channel: %w", err)
	}
	if chID != nil {
		var id [32]byte
		copy(id[:], chID)
		if _, err := lock(ctx, tx, id); err != nil {
			return false, err
		}
	}
	in, err := intents.GetForUpdate(ctx, tx, intentID)
	if err != nil {
		return false, err
	}
	if in.Scheme != SchemeBatch || (in.State != intents.StateAuthorized && in.State != intents.StateSubmitted) {
		return false, nil
	}
	rows, err := tx.Query(ctx, `SELECT id FROM channel_deposits WHERE intent_id = $1 AND state = 'reserved' AND signature IS NULL`, intentID)
	if err != nil {
		return false, err
	}
	deps, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return false, err
	}
	for _, d := range deps {
		if _, err := VoidDeposit(ctx, tx, d, reason); err != nil {
			return false, err
		}
	}
	in, err = intents.Get(ctx, tx, intentID)
	if err != nil {
		return false, err
	}
	var sent bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM intent_payloads WHERE intent_id = $1)`, intentID).Scan(&sent); err != nil {
		return false, fmt.Errorf("channels: intent payloads: %w", err)
	}
	if sent {
		if in.State == intents.StateAuthorized {
			if err := intents.Transition(ctx, tx, in.ID, in.State, intents.StateSubmitted); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if in.State == intents.StateAuthorized || in.State == intents.StateSubmitted {
		if err := intents.Transition(ctx, tx, in.ID, in.State, intents.StateVoided, intents.WithFailureReason(reason)); err != nil {
			return false, err
		}
	}
	return true, nil
}

func minOf(vs ...*big.Int) *big.Int {
	m := new(big.Int).Set(vs[0])
	for _, v := range vs[1:] {
		if v.Cmp(m) < 0 {
			m.Set(v)
		}
	}
	return m
}

// ChannelIDs returns the ids of every channel (the indexer's topic filter).
func ChannelIDs(ctx context.Context, q store.DBTX) ([][32]byte, error) {
	rows, err := q.Query(ctx, `SELECT id FROM channels ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("channels: ids: %w", err)
	}
	defer rows.Close()
	var out [][32]byte
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		var id [32]byte
		copy(id[:], b)
		out = append(out, id)
	}
	return out, rows.Err()
}
