package channels

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/budgets"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// SchemeBatch is the intent scheme of channel payments.
const SchemeBatch = "batch-settlement"

// DepositRequest reserves a deposit authorization before it is signed.
type DepositRequest struct {
	ChannelID   [32]byte
	IntentID    uuid.UUID
	From        common.Address
	Amount      *big.Int
	Nonce       [32]byte
	ValidAfter  int64
	ValidBefore int64
	Now         time.Time
}

// ReserveDeposit records a deposit authorization, unsigned, with its ledger
// deposit (escrow Dr / wallet Cr) and the channel's deposit_reserved, in one
// transaction committed before the agent key signs (I3). It refuses a
// deposit the wallet's available balance does not cover
// (ledger.ErrInsufficientFunds), one that would take the agent's open escrow
// above batch_settlement.escrow_max (escrow_limit), and one whose re-exposure
// of old vouchers the daily limits deny. Lock order: channel, agent, budget
// and counterparty (only for a re-exposure), wallet.
func ReserveDeposit(ctx context.Context, db store.TxBeginner, r DepositRequest) (uuid.UUID, error) {
	if r.Amount == nil || r.Amount.Sign() <= 0 {
		return uuid.Nil, fmt.Errorf("%w: deposit amount must be positive", ErrMismatch)
	}
	var depositID uuid.UUID
	err := store.InTxRetry(ctx, db, func(tx pgx.Tx) error {
		ch, in, rules, err := begin(ctx, tx, r.ChannelID, r.IntentID)
		if err != nil {
			return err
		}
		if r.From != ch.Payer {
			return fmt.Errorf("%w: deposit from %s, channel payer %s", ErrMismatch, r.From, ch.Payer)
		}
		open, err := OpenEscrow(ctx, tx, ch.AgentID, ch.Network, ch.Token)
		if err != nil {
			return err
		}
		limit := rules.BatchSettlement.EscrowMax.Int()
		if after := new(big.Int).Add(open, r.Amount); after.Cmp(limit) > 0 {
			return denied(policy.ReasonEscrowLimit, "open escrow %s + deposit %s is above batch_settlement.escrow_max %s",
				open, r.Amount, limit)
		}
		next := ch
		next.DepositReserved = new(big.Int).Add(ch.DepositReserved, r.Amount)
		rise := new(big.Int).Sub(next.Exposure(), ch.Exposure())
		period := budgets.Period(r.Now)
		if rise.Sign() > 0 {
			// A deposit makes old vouchers claimable again (ADR-0007): the
			// re-exposure is held today, under the daily limits.
			if err := lockBudget(ctx, tx, ch, rules, period, rise); err != nil {
				return err
			}
		}
		available, err := ledger.LockWallet(ctx, tx, r.From, ch.Asset())
		if err != nil {
			return err
		}
		if available.Cmp(r.Amount) < 0 {
			return fmt.Errorf("%w: available %s, deposit %s", ledger.ErrInsufficientFunds, available, r.Amount)
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO channel_deposits (channel_id, intent_id, from_addr, collector, amount, nonce, valid_after, valid_before)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
			ch.ID[:], in.ID, r.From.Bytes(), CollectorAddress.Bytes(), store.Numeric(r.Amount), r.Nonce[:],
			r.ValidAfter, r.ValidBefore).Scan(&depositID); err != nil {
			if store.IsConstraint(err, store.CodeUniqueViolation, "channel_deposits_from_nonce_key") {
				return fmt.Errorf("%w: %w", intents.ErrNonceReused, err)
			}
			return fmt.Errorf("channels: record deposit: %w", err)
		}
		if _, err := ledger.RecordChannel(ctx, tx, ledger.ChannelEntry{
			Kind: ledger.KindDeposit, ChannelID: ch.ID, IntentID: in.ID, Asset: ch.Asset(), Amount: r.Amount,
			ExternalRef: "bs:deposit:" + depositID.String(),
			Debit:       ledger.EscrowAccount(ch.ID), Credit: ledger.WalletAccount(ch.Payer),
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE channels SET deposit_reserved = deposit_reserved + $2, status = 'open' WHERE id = $1`,
			ch.ID[:], store.Numeric(r.Amount)); err != nil {
			return fmt.Errorf("channels: reserve deposit: %w", err)
		}
		return rebalance(ctx, tx, next, &holdSpec{period: period, ref: fmt.Sprintf("bs:rehold:%s", depositID)}, "")
	})
	if err != nil {
		return uuid.Nil, backstop(err)
	}
	return depositID, nil
}

// AttachDepositSignature stores the deposit's signature, once.
func AttachDepositSignature(ctx context.Context, q store.DBTX, depositID uuid.UUID, sig []byte) error {
	tag, err := q.Exec(ctx, `UPDATE channel_deposits SET signature = $2, signed_at = now()
		WHERE id = $1 AND signature IS NULL`, depositID, sig)
	if err != nil {
		return fmt.Errorf("channels: attach deposit signature: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: deposit %s", ErrAlreadySigned, depositID)
	}
	return nil
}

// VoucherRequest reserves a voucher ceiling before it is signed.
type VoucherRequest struct {
	ChannelID [32]byte
	IntentID  uuid.UUID
	Attempt   int
	Ceiling   *big.Int
}

// Voucher is a reserved voucher.
type Voucher struct {
	ID            int64
	CeilingBefore *big.Int
	Ceiling       *big.Int
	Increment     *big.Int
}

// ReserveVoucher raises the channel's signed ceiling to Ceiling (a
// high-water mark) and holds the increment against the intent's budget
// period, in one transaction committed before the agent key signs (I3,
// I13). It refuses a ceiling above what the channel holds (committed:
// channel_underfunded; the SDK deposits first, and the deposit in the same
// payload is reserved before the voucher), increments of the intent's
// attempts that add up to more than the request amount (ErrOvercharge),
// and an increment the daily limits deny. Lock order: channel,
// agent, budget and counterparty.
func ReserveVoucher(ctx context.Context, db store.TxBeginner, r VoucherRequest) (Voucher, error) {
	if r.Ceiling == nil || r.Ceiling.Sign() <= 0 || (r.Attempt != 1 && r.Attempt != 2) {
		return Voucher{}, fmt.Errorf("%w: ceiling must be positive and attempt 1 or 2", ErrMismatch)
	}
	var v Voucher
	err := store.InTxRetry(ctx, db, func(tx pgx.Tx) error {
		ch, in, rules, err := begin(ctx, tx, r.ChannelID, r.IntentID)
		if err != nil {
			return err
		}
		if in.PeriodStart == nil {
			return fmt.Errorf("%w: intent %s has no budget period", ErrNotReservable, in.ID)
		}
		if committed := ch.Committed(); r.Ceiling.Cmp(committed) > 0 {
			return denied(policy.ReasonChannelUnderfunded, "voucher ceiling %s is above the channel's committed escrow %s",
				r.Ceiling, committed)
		}
		inc := new(big.Int).Sub(r.Ceiling, ch.SignedCeiling)
		if inc.Sign() < 0 {
			inc.SetInt64(0)
		}
		// One request raises the ceiling by at most its amount over all its
		// attempts: a corrective 402 that reports our own attempt-1 voucher
		// as already charged must not get a second increment.
		var priorN pgtype.Numeric
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(increment), 0) FROM channel_vouchers WHERE intent_id = $1`,
			in.ID).Scan(&priorN); err != nil {
			return fmt.Errorf("channels: intent increments: %w", err)
		}
		prior, err := store.BigInt(priorN)
		if err != nil {
			return err
		}
		if total := new(big.Int).Add(prior, inc); total.Cmp(in.Amount) > 0 {
			return fmt.Errorf("%w: the intent's vouchers would raise the ceiling by %s (%s before this attempt), above the request amount %s",
				ErrOvercharge, total, prior, in.Amount)
		}
		if inc.Sign() > 0 {
			if err := lockBudget(ctx, tx, ch, rules, *in.PeriodStart, inc); err != nil {
				return err
			}
		}
		next := ch
		if inc.Sign() > 0 {
			next.SignedCeiling = new(big.Int).Set(r.Ceiling)
			if _, err := tx.Exec(ctx, `UPDATE channels SET signed_ceiling = $2 WHERE id = $1`,
				ch.ID[:], store.Numeric(r.Ceiling)); err != nil {
				return fmt.Errorf("channels: raise ceiling: %w", err)
			}
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO channel_vouchers (channel_id, intent_id, attempt, ceiling_before, ceiling, increment)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
			ch.ID[:], in.ID, r.Attempt, store.Numeric(ch.SignedCeiling), store.Numeric(r.Ceiling), store.Numeric(inc)).Scan(&v.ID); err != nil {
			if store.IsConstraint(err, store.CodeUniqueViolation, "channel_vouchers_attempt_key") {
				return fmt.Errorf("%w: intent %s already reserved attempt %d", ErrAlreadySigned, in.ID, r.Attempt)
			}
			return fmt.Errorf("channels: record voucher: %w", err)
		}
		v.CeilingBefore, v.Ceiling, v.Increment = ch.SignedCeiling, r.Ceiling, inc
		return rebalance(ctx, tx, next, &holdSpec{period: *in.PeriodStart, intent: in.ID,
			ref: fmt.Sprintf("bs:hold:%d", v.ID)}, "")
	})
	if err != nil {
		return Voucher{}, backstop(err)
	}
	return v, nil
}

// AttachVoucherSignature stores the voucher's signature, once (the database
// refuses it above the channel's signed ceiling).
func AttachVoucherSignature(ctx context.Context, q store.DBTX, voucherID int64, sig []byte) error {
	tag, err := q.Exec(ctx, `UPDATE channel_vouchers SET signature = $2, signed_at = now()
		WHERE id = $1 AND signature IS NULL`, voucherID, sig)
	if err != nil {
		return fmt.Errorf("channels: attach voucher signature: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: voucher %d", ErrAlreadySigned, voucherID)
	}
	return nil
}

// RecordCharge stores the seller's reported charge on the intent's last
// voucher (untrusted; recon compares it with the claims).
func RecordCharge(ctx context.Context, q store.DBTX, intentID uuid.UUID, charged *big.Int) error {
	if charged == nil || charged.Sign() < 0 {
		return nil
	}
	_, err := q.Exec(ctx, `
		UPDATE channel_vouchers SET reported_charged = $2
		WHERE id = (SELECT id FROM channel_vouchers WHERE intent_id = $1 AND signature IS NOT NULL
		            ORDER BY attempt DESC LIMIT 1)
		  AND reported_charged IS NULL`, intentID, store.Numeric(charged))
	if err != nil {
		return fmt.Errorf("channels: record charge: %w", err)
	}
	return nil
}

// begin locks the channel, checks the intent against it and reads the
// active policy (agent row FOR SHARE, as payments.Reserve).
func begin(ctx context.Context, tx pgx.Tx, channelID [32]byte, intentID uuid.UUID) (Channel, intents.Intent, policy.Rules, error) {
	ch, err := lock(ctx, tx, channelID)
	if err != nil {
		return Channel{}, intents.Intent{}, policy.Rules{}, err
	}
	in, err := intents.Get(ctx, tx, intentID)
	if err != nil {
		return Channel{}, intents.Intent{}, policy.Rules{}, err
	}
	switch {
	case in.State != intents.StateAuthorized:
		return Channel{}, intents.Intent{}, policy.Rules{}, fmt.Errorf("%w: intent %s is %s", ErrNotReservable, in.ID, in.State)
	case in.AgentID != ch.AgentID || in.Scheme != SchemeBatch || in.Network != ch.Network ||
		in.Asset != ch.Token || in.PayTo != ch.Receiver || in.Origin != ch.Origin:
		return Channel{}, intents.Intent{}, policy.Rules{}, fmt.Errorf("%w: intent %s is not a payment on channel %s",
			ErrMismatch, in.ID, ch.IDHex())
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT true FROM agents WHERE id = $1 FOR SHARE`, ch.AgentID).Scan(&ok); err != nil {
		return Channel{}, intents.Intent{}, policy.Rules{}, fmt.Errorf("channels: lock agent: %w", err)
	}
	active, err := policy.Active(ctx, tx, ch.AgentID)
	if errors.Is(err, policy.ErrNoPolicy) {
		return Channel{}, intents.Intent{}, policy.Rules{}, denied(policy.ReasonNoPolicy, "the agent has no active spend policy")
	}
	if err != nil {
		return Channel{}, intents.Intent{}, policy.Rules{}, err
	}
	if !active.Rules.BatchEnabled() {
		return Channel{}, intents.Intent{}, policy.Rules{}, denied(policy.ReasonBatchDisabled, "the policy does not enable batch_settlement")
	}
	return ch, in, active.Rules, nil
}

// lockBudget locks the agent's budget and counterparty rows of the period
// and checks a hold of amount against the daily limits.
func lockBudget(ctx context.Context, tx pgx.Tx, ch Channel, rules policy.Rules, period time.Time, amount *big.Int) error {
	var originMax *big.Int
	if o := rules.Origin(ch.Origin); o != nil && o.DailyMax != nil {
		originMax = o.DailyMax.Int()
	}
	usage, err := budgets.Lock(ctx, tx, ch.AgentID, period, rules.DailyMax.Int(), ch.Origin, originMax)
	if err != nil {
		return err
	}
	if d := policy.CheckExposure(rules, ch.Origin, usage, amount); d.Outcome == policy.Deny {
		return &DeniedError{Reason: d.Reason, Detail: d.Detail}
	}
	return nil
}

// backstop turns the database refusing a channel hold or deposit under the
// active policy into a denial (the evaluation should have caught it).
func backstop(err error) error {
	if budgets.IsBackstop(err) {
		return &DeniedError{Reason: policy.ReasonBackstop, Detail: err.Error()}
	}
	return err
}

// holdSpec says where a rising exposure is held.
type holdSpec struct {
	period time.Time
	intent uuid.UUID
	ref    string
}

// rebalance makes the channel's hold equal to its exposure: a rise is held
// in hold's period (policy-checked by the database), a fall is released from
// the newest periods first, with releaseSource in the references. ch carries
// the counters as they will commit.
func rebalance(ctx context.Context, tx pgx.Tx, ch Channel, hold *holdSpec, releaseSource string) error {
	target := ch.Exposure()
	// The projection row, not a sum over the channel's history (every
	// voucher adds entries); the channel row lock serializes its writers.
	current, err := ledger.ProjectedBalance(ctx, tx, ledger.EscrowHeldAccount(ch.ID), ch.Asset())
	if err != nil {
		return err
	}
	diff := new(big.Int).Sub(target, current)
	switch diff.Sign() {
	case 0:
		return nil
	case 1:
		if hold == nil {
			return fmt.Errorf("channels: exposure of %s rises by %s without a hold", ch.IDHex(), diff)
		}
		p := hold.period
		_, err := ledger.RecordChannel(ctx, tx, ledger.ChannelEntry{
			Kind: ledger.KindChannelHold, ChannelID: ch.ID, IntentID: hold.intent, Period: &p, Asset: ch.Asset(),
			Amount: diff, ExternalRef: hold.ref,
			Debit: ledger.EscrowHeldAccount(ch.ID), Credit: ledger.EscrowAccount(ch.ID),
		})
		return err
	}
	if releaseSource == "" {
		return fmt.Errorf("channels: exposure of %s falls by %s without a release source", ch.IDHex(), diff.Neg(diff))
	}
	return consume(ctx, tx, ch, new(big.Int).Neg(diff), ledger.KindChannelRelease, "bs:release:"+releaseSource)
}

// consume takes amount out of the channel's held periods: oldest first for
// a claim (cumulative claims consume the bottom of the ceiling range),
// newest first for a release (it removes the top). One ledger transaction
// per period, referenced refPrefix:{period}.
func consume(ctx context.Context, tx pgx.Tx, ch Channel, amount *big.Int, kind ledger.Kind, refPrefix string) error {
	order := "DESC"
	debit, credit := ledger.EscrowAccount(ch.ID), ledger.EscrowHeldAccount(ch.ID)
	if kind == ledger.KindChannelClaim {
		order = "ASC"
		debit = ledger.ExpenseAccount(ch.Origin)
	}
	rows, err := tx.Query(ctx, `
		SELECT period_start, sum(CASE kind WHEN 'channel_hold' THEN amount ELSE -amount END)
		FROM ledger_transactions
		WHERE channel_id = $1 AND kind IN ('channel_hold', 'channel_claim', 'channel_release')
		GROUP BY period_start
		HAVING sum(CASE kind WHEN 'channel_hold' THEN amount ELSE -amount END) > 0
		ORDER BY period_start `+order, ch.ID[:])
	if err != nil {
		return fmt.Errorf("channels: held periods: %w", err)
	}
	type slice struct {
		period time.Time
		held   *big.Int
	}
	var slices []slice
	for rows.Next() {
		var (
			s slice
			n pgtype.Numeric
		)
		if err := rows.Scan(&s.period, &n); err != nil {
			rows.Close()
			return err
		}
		if s.held, err = store.BigInt(n); err != nil {
			rows.Close()
			return err
		}
		slices = append(slices, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	left := new(big.Int).Set(amount)
	for _, s := range slices {
		if left.Sign() == 0 {
			break
		}
		take := new(big.Int).Set(s.held)
		if left.Cmp(take) < 0 {
			take.Set(left)
		}
		p := s.period
		if _, err := ledger.RecordChannel(ctx, tx, ledger.ChannelEntry{
			Kind: kind, ChannelID: ch.ID, Period: &p, Asset: ch.Asset(), Amount: take,
			ExternalRef: refPrefix + ":" + p.Format(time.DateOnly), Debit: debit, Credit: credit,
		}); err != nil {
			return err
		}
		left.Sub(left, take)
	}
	if left.Sign() != 0 {
		return fmt.Errorf("channels: %s of %s on %s exceeds the held periods by %s", kind, amount, ch.IDHex(), left)
	}
	return nil
}
