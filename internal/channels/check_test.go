package channels_test

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
)

// TestCheckPayloadMatchesReservations is I10 for channel payments: a
// payload leaves the gateway only if every field the seller and the
// contract act on is what the database reserved and signed (channel
// config, voucher ceiling and signature, deposit amount, window, signature,
// and the salt the collector turns into the reserved nonce). Each field is
// tampered with in turn.
func TestCheckPayloadMatchesReservations(t *testing.T) {
	ctx := t.Context()
	f := newFx(t, 1_000_000, 1_000_000, 1_000_000)
	res, err := f.intent(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	ch := *res.Channel

	var salt [32]byte
	_, _ = rand.Read(salt[:])
	saltHex := "0x" + hex.EncodeToString(salt[:])
	nonceHex, err := batchsettlement.BuildErc3009DepositNonce(ch.IDHex(), saltHex)
	if err != nil {
		t.Fatal(err)
	}
	validBefore := time.Now().Add(time.Hour).Unix()
	depositID, err := channels.ReserveDeposit(ctx, f.pool, channels.DepositRequest{
		ChannelID: ch.ID, IntentID: res.Intent.ID, From: f.wallet, Amount: big.NewInt(5000),
		Nonce: common.HexToHash(nonceHex), ValidAfter: 0, ValidBefore: validBefore, Now: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	dsig := sig()
	if err := channels.AttachDepositSignature(ctx, f.pool, depositID, dsig); err != nil {
		t.Fatal(err)
	}
	v, err := channels.ReserveVoucher(ctx, f.pool, channels.VoucherRequest{ChannelID: ch.ID, IntentID: res.Intent.ID,
		Attempt: 1, Ceiling: big.NewInt(1000)})
	if err != nil {
		t.Fatal(err)
	}
	vsig := sig()
	if err := channels.AttachVoucherSignature(ctx, f.pool, v.ID, vsig); err != nil {
		t.Fatal(err)
	}
	ch = f.channel(t, ch.ID)

	valid := func() batchsettlement.BatchSettlementDepositPayload {
		return batchsettlement.BatchSettlementDepositPayload{
			Type:          "deposit",
			ChannelConfig: ch.Config(),
			Voucher: batchsettlement.BatchSettlementVoucherFields{ChannelId: ch.IDHex(), MaxClaimableAmount: "1000",
				Signature: "0x" + hex.EncodeToString(vsig)},
			Deposit: batchsettlement.BatchSettlementDepositData{Amount: "5000",
				Authorization: batchsettlement.BatchSettlementDepositAuthorization{
					Erc3009Authorization: &batchsettlement.BatchSettlementErc3009Authorization{
						ValidAfter: "0", ValidBefore: big.NewInt(validBefore).String(), Salt: saltHex,
						Signature: "0x" + hex.EncodeToString(dsig)}}},
		}
	}
	check := func(p batchsettlement.BatchSettlementDepositPayload, deposit uuid.UUID) error {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return channels.CheckPayload(ctx, f.pool, ch, v.ID, deposit, types.PaymentPayload{X402Version: 2, Payload: m})
	}
	if err := check(valid(), depositID); err != nil {
		t.Fatalf("the reserved payload is refused: %v", err)
	}
	other := common.HexToAddress("0x00000000000000000000000000000000000000aa").Hex()
	for name, mutate := range map[string]func(p *batchsettlement.BatchSettlementDepositPayload){
		"receiver":           func(p *batchsettlement.BatchSettlementDepositPayload) { p.ChannelConfig.Receiver = other },
		"receiverAuthorizer": func(p *batchsettlement.BatchSettlementDepositPayload) { p.ChannelConfig.ReceiverAuthorizer = other },
		"payer":              func(p *batchsettlement.BatchSettlementDepositPayload) { p.ChannelConfig.Payer = other },
		"token":              func(p *batchsettlement.BatchSettlementDepositPayload) { p.ChannelConfig.Token = other },
		"withdrawDelay":      func(p *batchsettlement.BatchSettlementDepositPayload) { p.ChannelConfig.WithdrawDelay++ },
		"channel salt":       func(p *batchsettlement.BatchSettlementDepositPayload) { p.ChannelConfig.Salt = saltHex },
		"voucher channel":    func(p *batchsettlement.BatchSettlementDepositPayload) { p.Voucher.ChannelId = saltHex },
		"voucher ceiling":    func(p *batchsettlement.BatchSettlementDepositPayload) { p.Voucher.MaxClaimableAmount = "1001" },
		"voucher signature": func(p *batchsettlement.BatchSettlementDepositPayload) {
			p.Voucher.Signature = "0x" + hex.EncodeToString(sig())
		},
		"deposit amount": func(p *batchsettlement.BatchSettlementDepositPayload) { p.Deposit.Amount = "50000" },
		"deposit validBefore": func(p *batchsettlement.BatchSettlementDepositPayload) {
			p.Deposit.Authorization.Erc3009Authorization.ValidBefore = "1"
		},
		"deposit validAfter": func(p *batchsettlement.BatchSettlementDepositPayload) {
			p.Deposit.Authorization.Erc3009Authorization.ValidAfter = "1"
		},
		"deposit salt (nonce)": func(p *batchsettlement.BatchSettlementDepositPayload) {
			p.Deposit.Authorization.Erc3009Authorization.Salt = ch.IDHex()
		},
		"deposit signature": func(p *batchsettlement.BatchSettlementDepositPayload) {
			p.Deposit.Authorization.Erc3009Authorization.Signature = "0x00"
		},
		"pendingId":                   func(p *batchsettlement.BatchSettlementDepositPayload) { p.PendingId = "x" },
		"cancel":                      func(p *batchsettlement.BatchSettlementDepositPayload) { p.Cancel = true },
		"voucher type with a deposit": func(p *batchsettlement.BatchSettlementDepositPayload) { p.Type = "voucher" },
		"unknown type":                func(p *batchsettlement.BatchSettlementDepositPayload) { p.Type = "refund" },
	} {
		t.Run(name, func(t *testing.T) {
			p := valid()
			mutate(&p)
			if err := check(p, depositID); !errors.Is(err, channels.ErrMismatch) {
				t.Fatalf("CheckPayload = %v, want ErrMismatch", err)
			}
		})
	}
	// A deposit payload where only a voucher was reserved.
	if err := check(valid(), uuid.Nil); !errors.Is(err, channels.ErrMismatch) {
		t.Fatalf("deposit without a reserved deposit: %v", err)
	}
}
