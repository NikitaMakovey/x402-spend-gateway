package signer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// ContractReader reads contract state at the latest block (the SDK's local
// channel baseline only; accounting reads finalized events).
type ContractReader interface {
	CallContract(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error)
}

// ChannelSigner is the agent key as the batch-settlement SDK client sees it
// (evm.ClientEvmSigner and ClientEvmSignerWithReadContract), for one payment
// attempt on one leased channel. It signs only two kinds of typed data, each
// after its reservation is committed (I3), and recomputes every digest from
// checked fields with the pinned types and domains (I10): never what the
// SDK passed as types.
//
//   - ReceiveWithAuthorization (a deposit): the pinned token domain, from
//     the agent wallet, to the canonical deposit collector, validAfter 0,
//     validBefore within the window cap, a positive value; reserved by
//     channels.ReserveDeposit.
//   - Voucher: the batch-settlement domain of the chain, for the leased
//     channel; reserved by channels.ReserveVoucher.
//
// Anything else (Permit2, refund vouchers, a second deposit or voucher in
// the same attempt) is refused.
type ChannelSigner struct {
	svc     *Service
	db      DB
	in      intents.Intent
	ch      channels.Channel
	attempt int
	reader  ContractReader
	key     Key
	chainID *big.Int

	// DepositID and VoucherID are the reservations this attempt signed.
	DepositID uuid.UUID
	VoucherID int64
}

// DB is what the channel signer needs of the database.
type DB interface {
	store.DBTX
	store.TxBeginner
}

var (
	_ evm.ClientEvmSigner                 = (*ChannelSigner)(nil)
	_ evm.ClientEvmSignerWithReadContract = (*ChannelSigner)(nil)
)

// ErrUnsupportedTypedData: the SDK asked for a signature the gateway does
// not give in R2.
var ErrUnsupportedTypedData = errors.New("signer: typed data not allowed for channel payments")

// windowSlack tolerates the SDK computing validBefore with its own clock.
const windowSlack = 5 * time.Second

// ChannelSigner returns the signer for one attempt of a batch-settlement
// intent on its channel. reader may be nil (no onchain recovery).
func (s *Service) ChannelSigner(ctx context.Context, db DB, in intents.Intent, ch channels.Channel, attempt int,
	reader ContractReader,
) (*ChannelSigner, error) {
	if in.Scheme != channels.SchemeBatch || in.AgentID != ch.AgentID {
		return nil, fmt.Errorf("%w: intent %s is not a payment on channel %s", ErrMismatch, in.ID, ch.IDHex())
	}
	agent, err := agents.Get(ctx, db, in.AgentID)
	if err != nil {
		return nil, err
	}
	if agent.Status != agents.StatusActive {
		return nil, fmt.Errorf("%w: agent %s is %s", ErrNotSignable, agent.ID, agent.Status)
	}
	if agent.Wallet != ch.Payer || ch.PayerAuthorizer != ch.Payer {
		return nil, fmt.Errorf("%w: channel payer %s, agent wallet %s", ErrMismatch, ch.Payer, agent.Wallet)
	}
	key, ok := s.Keys[ch.Payer]
	if !ok || key.Address() != ch.Payer {
		return nil, fmt.Errorf("%w %s", ErrNoKey, ch.Payer)
	}
	chainID, err := evm.GetEvmChainId(ch.Network)
	if err != nil {
		return nil, err
	}
	return &ChannelSigner{svc: s, db: db, in: in, ch: ch, attempt: attempt, reader: reader, key: key, chainID: chainID}, nil
}

// Address implements evm.ClientEvmSigner: the agent wallet.
func (c *ChannelSigner) Address() string { return c.ch.Payer.Hex() }

// SignTypedData implements evm.ClientEvmSigner.
func (c *ChannelSigner) SignTypedData(ctx context.Context, domain evm.TypedDataDomain, _ map[string][]evm.TypedDataField,
	primaryType string, message map[string]any,
) ([]byte, error) {
	switch primaryType {
	case "ReceiveWithAuthorization":
		return c.signDeposit(ctx, domain, message)
	case "Voucher":
		return c.signVoucher(ctx, domain, message)
	}
	return nil, fmt.Errorf("%w: %q", ErrUnsupportedTypedData, primaryType)
}

func (c *ChannelSigner) signDeposit(ctx context.Context, domain evm.TypedDataDomain, msg map[string]any) ([]byte, error) {
	if c.DepositID != uuid.Nil {
		return nil, fmt.Errorf("%w: a second deposit in one attempt", ErrUnsupportedTypedData)
	}
	asset, ok := c.svc.Allowlist.Lookup(x402.Network(c.ch.Network), strings.ToLower(c.ch.Token.Hex()))
	if !ok {
		return nil, fmt.Errorf("%w: (%s, %s)", ErrAssetNotAllowed, c.ch.Network, c.ch.Token)
	}
	if domain.Name != asset.Domain.Name || domain.Version != asset.Domain.Version || domain.ChainID == nil ||
		domain.ChainID.Cmp(c.chainID) != 0 || !sameAddress(domain.VerifyingContract, c.ch.Token) {
		return nil, fmt.Errorf("%w: deposit domain %q/%q/%v/%s is not the pinned token domain", ErrMismatch,
			domain.Name, domain.Version, domain.ChainID, domain.VerifyingContract)
	}
	from, errF := addressField(msg, "from")
	to, errT := addressField(msg, "to")
	value, errV := uintField(msg, "value")
	validAfter, errA := uintField(msg, "validAfter")
	validBefore, errB := uintField(msg, "validBefore")
	nonce, errN := bytes32Field(msg, "nonce")
	if err := errors.Join(errF, errT, errV, errA, errB, errN); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMismatch, err)
	}
	now := c.svc.now()
	switch {
	case from != c.ch.Payer:
		return nil, fmt.Errorf("%w: deposit from %s, wallet %s", ErrMismatch, from, c.ch.Payer)
	case to != channels.CollectorAddress:
		return nil, fmt.Errorf("%w: deposit to %s, not the deposit collector", ErrMismatch, to)
	case value.Sign() <= 0:
		return nil, fmt.Errorf("%w: deposit value %s", ErrMismatch, value)
	case validAfter.Sign() != 0:
		return nil, fmt.Errorf("%w: deposit validAfter %s", ErrMismatch, validAfter)
	case !validBefore.IsInt64():
		return nil, fmt.Errorf("%w: deposit validBefore %s", ErrMismatch, validBefore)
	}
	remaining := time.Duration(validBefore.Int64()-now.Unix()) * time.Second
	if remaining < MinRemaining {
		return nil, fmt.Errorf("%w: validBefore %s, now %d", ErrExpired, validBefore, now.Unix())
	}
	if remaining > c.svc.maxWindow()+windowSlack {
		return nil, fmt.Errorf("%w: validBefore - now = %s > %s", ErrWindowTooLong, remaining, c.svc.maxWindow())
	}
	clean := map[string]any{
		"from": c.ch.Payer.Hex(), "to": channels.CollectorAddress.Hex(), "value": value,
		"validAfter": big.NewInt(0), "validBefore": validBefore, "nonce": nonce[:],
	}
	digest, err := evm.HashTypedData(evm.TypedDataDomain{Name: asset.Domain.Name, Version: asset.Domain.Version,
		ChainID: c.chainID, VerifyingContract: c.ch.Token.Hex()},
		map[string][]evm.TypedDataField{"ReceiveWithAuthorization": batchsettlement.ReceiveAuthorizationTypes["ReceiveWithAuthorization"]},
		"ReceiveWithAuthorization", clean)
	if err != nil {
		return nil, fmt.Errorf("signer: hash deposit: %w", err)
	}
	id, err := channels.ReserveDeposit(ctx, c.db, channels.DepositRequest{
		ChannelID: c.ch.ID, IntentID: c.in.ID, From: c.ch.Payer, Amount: value, Nonce: nonce,
		ValidAfter: 0, ValidBefore: validBefore.Int64(), Now: now,
	})
	if err != nil {
		return nil, err
	}
	sig, err := c.key.SignDigest(ctx, digest)
	if err != nil {
		return nil, err
	}
	if err := channels.AttachDepositSignature(ctx, c.db, id, sig); err != nil {
		return nil, err
	}
	c.DepositID = id
	return sig, nil
}

func (c *ChannelSigner) signVoucher(ctx context.Context, domain evm.TypedDataDomain, msg map[string]any) ([]byte, error) {
	if c.VoucherID != 0 {
		return nil, fmt.Errorf("%w: a second voucher in one attempt", ErrUnsupportedTypedData)
	}
	want := batchsettlement.GetBatchSettlementEip712Domain(c.chainID)
	if domain.Name != want.Name || domain.Version != want.Version || domain.ChainID == nil ||
		domain.ChainID.Cmp(c.chainID) != 0 || !sameAddress(domain.VerifyingContract, channels.ContractAddress) {
		return nil, fmt.Errorf("%w: voucher domain is not the batch-settlement domain", ErrMismatch)
	}
	id, errI := bytes32Field(msg, "channelId")
	ceiling, errC := uintField(msg, "maxClaimableAmount")
	if err := errors.Join(errI, errC); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMismatch, err)
	}
	if id != c.ch.ID {
		return nil, fmt.Errorf("%w: voucher for channel 0x%x, leased channel %s", ErrMismatch, id, c.ch.IDHex())
	}
	digest, err := evm.HashTypedData(want, map[string][]evm.TypedDataField{"Voucher": batchsettlement.VoucherTypes["Voucher"]},
		"Voucher", map[string]any{"channelId": c.ch.ID[:], "maxClaimableAmount": ceiling})
	if err != nil {
		return nil, fmt.Errorf("signer: hash voucher: %w", err)
	}
	v, err := channels.ReserveVoucher(ctx, c.db, channels.VoucherRequest{
		ChannelID: c.ch.ID, IntentID: c.in.ID, Attempt: c.attempt, Ceiling: ceiling,
	})
	if err != nil {
		return nil, err
	}
	sig, err := c.key.SignDigest(ctx, digest)
	if err != nil {
		return nil, err
	}
	if err := channels.AttachVoucherSignature(ctx, c.db, v.ID, sig); err != nil {
		return nil, err
	}
	c.VoucherID = v.ID
	return sig, nil
}

var channelsABI = func() abi.ABI {
	a, err := abi.JSON(bytes.NewReader(batchsettlement.BatchSettlementChannelsABI))
	if err != nil {
		panic(err)
	}
	return a
}()

// ReadContract implements evm.ClientEvmSignerWithReadContract for
// channels(bytes32) of the canonical contract only.
func (c *ChannelSigner) ReadContract(ctx context.Context, address string, _ []byte, fn string, args ...any) (any, error) {
	if c.reader == nil {
		return nil, errors.New("signer: no chain reader")
	}
	if fn != "channels" || !sameAddress(address, channels.ContractAddress) || len(args) != 1 {
		return nil, fmt.Errorf("%w: ReadContract %s.%s", ErrUnsupportedTypedData, address, fn)
	}
	data, err := channelsABI.Pack("channels", args...)
	if err != nil {
		return nil, err
	}
	to := channels.ContractAddress
	raw, err := c.reader.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	if err != nil {
		return nil, fmt.Errorf("signer: channels(): %w", err)
	}
	out, err := channelsABI.Unpack("channels", raw)
	if err != nil {
		return nil, err
	}
	res := make([]any, len(out))
	copy(res, out)
	return res, nil
}

func sameAddress(s string, a common.Address) bool {
	return common.IsHexAddress(s) && common.HexToAddress(s) == a
}

func addressField(m map[string]any, k string) (common.Address, error) {
	s, ok := m[k].(string)
	if !ok || !common.IsHexAddress(s) {
		return common.Address{}, fmt.Errorf("%s is not an address", k)
	}
	return common.HexToAddress(s), nil
}

func uintField(m map[string]any, k string) (*big.Int, error) {
	switch v := m[k].(type) {
	case *big.Int:
		if v != nil && v.Sign() >= 0 {
			return new(big.Int).Set(v), nil
		}
	case string:
		if n, ok := new(big.Int).SetString(v, 10); ok && n.Sign() >= 0 {
			return n, nil
		}
	}
	return nil, fmt.Errorf("%s is not an unsigned integer", k)
}

func bytes32Field(m map[string]any, k string) ([32]byte, error) {
	var out [32]byte
	var b []byte
	switch v := m[k].(type) {
	case []byte:
		b = v
	case [32]byte:
		b = v[:]
	case string:
		b = common.FromHex(v)
	}
	if len(b) != 32 {
		return out, fmt.Errorf("%s is not 32 bytes", k)
	}
	copy(out[:], b)
	return out, nil
}
