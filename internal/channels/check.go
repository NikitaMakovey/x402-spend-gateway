package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// CheckPayload is I10 for a channel payment: before a payload leaves the
// gateway, every field the seller and the contract act on must be what the
// database reserved: the channel config is the channel row, the voucher is
// the reserved ceiling with its stored signature, and a deposit is the
// reserved amount, window and signature, with nonce =
// keccak256(abi.encode(channelId, salt)) (the collector recomputes it from
// the salt, so a payload with another salt could not execute the reserved
// authorization).
func CheckPayload(ctx context.Context, q store.DBTX, ch Channel, voucherID int64, depositID uuid.UUID,
	p types.PaymentPayload,
) error {
	raw, err := json.Marshal(p.Payload)
	if err != nil {
		return err
	}
	var d batchsettlement.BatchSettlementDepositPayload
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("%w: payload: %w", ErrMismatch, err)
	}
	bad := func(what string) error { return fmt.Errorf("%w: payload %s", ErrMismatch, what) }
	switch {
	case d.Type == "deposit" && depositID == uuid.Nil, d.Type == "voucher" && depositID != uuid.Nil,
		d.Type != "deposit" && d.Type != "voucher":
		return bad("type " + d.Type)
	case d.PendingId != "" || d.Cancel:
		return bad("pendingId/cancel")
	}
	want := ch.Config()
	got := d.ChannelConfig
	if !sameAddr(got.Payer, ch.Payer) || !sameAddr(got.PayerAuthorizer, ch.PayerAuthorizer) ||
		!sameAddr(got.Receiver, ch.Receiver) || !sameAddr(got.ReceiverAuthorizer, ch.ReceiverAuthorizer) ||
		!sameAddr(got.Token, ch.Token) || got.WithdrawDelay != want.WithdrawDelay ||
		common.HexToHash(got.Salt) != common.Hash(ch.Salt) {
		return bad("channelConfig")
	}
	if id, err := ParseID(d.Voucher.ChannelId); err != nil || id != ch.ID {
		return bad("voucher.channelId")
	}
	var (
		ceiling pgtype.Numeric
		vsig    []byte
		vch     []byte
	)
	if err := q.QueryRow(ctx, `SELECT channel_id, ceiling, signature FROM channel_vouchers WHERE id = $1`, voucherID).
		Scan(&vch, &ceiling, &vsig); err != nil {
		return fmt.Errorf("channels: read voucher: %w", err)
	}
	c, err := store.BigInt(ceiling)
	if err != nil {
		return err
	}
	if !bytes.Equal(vch, ch.ID[:]) || vsig == nil || d.Voucher.MaxClaimableAmount != c.String() ||
		!bytes.Equal(common.FromHex(d.Voucher.Signature), vsig) {
		return bad("voucher")
	}
	if depositID == uuid.Nil {
		return nil
	}
	var (
		amount                  pgtype.Numeric
		nonce, dsig, dch        []byte
		validAfter, validBefore int64
	)
	if err := q.QueryRow(ctx, `SELECT channel_id, amount, nonce, valid_after, valid_before, signature
		FROM channel_deposits WHERE id = $1`, depositID).Scan(&dch, &amount, &nonce, &validAfter, &validBefore, &dsig); err != nil {
		return fmt.Errorf("channels: read deposit: %w", err)
	}
	amt, err := store.BigInt(amount)
	if err != nil {
		return err
	}
	auth := d.Deposit.Authorization.Erc3009Authorization
	if !bytes.Equal(dch, ch.ID[:]) || dsig == nil || d.Deposit.Amount != amt.String() || auth == nil ||
		d.Deposit.Authorization.Permit2Authorization != nil ||
		auth.ValidAfter != big.NewInt(validAfter).String() || auth.ValidBefore != big.NewInt(validBefore).String() ||
		!bytes.Equal(common.FromHex(auth.Signature), dsig) {
		return bad("deposit")
	}
	n, err := batchsettlement.BuildErc3009DepositNonce(ch.IDHex(), auth.Salt)
	if err != nil || !bytes.Equal(common.FromHex(n), nonce) {
		return bad("deposit salt (nonce)")
	}
	return nil
}

func sameAddr(s string, a common.Address) bool {
	return common.IsHexAddress(s) && common.HexToAddress(s) == a
}
