package indexer

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// channelsPerQuery bounds the topic-1 list of one eth_getLogs.
const channelsPerQuery = 50

var settlementABI = func() *abi.ABI {
	a, err := bscontract.BatchSettlementMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	return a
}()

// channelEventKinds maps the indexed contract events to channel_events.kind.
var channelEventKinds = map[common.Hash]string{
	settlementABI.Events["Deposited"].ID:         channels.EventDeposited,
	settlementABI.Events["Claimed"].ID:           channels.EventClaimed,
	settlementABI.Events["Refunded"].ID:          channels.EventRefunded,
	settlementABI.Events["WithdrawInitiated"].ID: channels.EventWithdrawInitiated,
	settlementABI.Events["WithdrawFinalized"].ID: channels.EventWithdrawFinalized,
	settlementABI.Events["ChannelClosed"].ID:     channels.EventChannelClosed,
}

var channelEventNames = map[string]string{
	channels.EventDeposited:         "Deposited",
	channels.EventClaimed:           "Claimed",
	channels.EventRefunded:          "Refunded",
	channels.EventWithdrawInitiated: "WithdrawInitiated",
	channels.EventWithdrawFinalized: "WithdrawFinalized",
	channels.EventChannelClosed:     "ChannelClosed",
}

// channelEvent is a decoded contract log.
type channelEvent struct {
	ev          channels.Event
	blockNumber uint64
	blockHash   common.Hash
}

// fetchChannelLogs reads the contract's channel events of the agents'
// channels (topic 1), with the integrity checks of fetchLogs.
func (ix *Indexer) fetchChannelLogs(ctx context.Context, q ethereum.FilterQuery, ids [][32]byte) ([]types.Log, error) {
	if !ix.BatchSettlement || len(ids) == 0 {
		return nil, nil
	}
	q.Addresses = []common.Address{channels.ContractAddress}
	topics := make([]common.Hash, len(ids))
	for i, id := range ids {
		topics[i] = id
	}
	kinds := make([]common.Hash, 0, len(channelEventKinds))
	for t := range channelEventKinds {
		kinds = append(kinds, t)
	}
	slices.SortFunc(kinds, func(a, b common.Hash) int { return a.Cmp(b) })
	contract := map[common.Address]bool{channels.ContractAddress: true}
	var out []types.Log
	for chunk := range slices.Chunk(topics, channelsPerQuery) {
		q.Topics = [][]common.Hash{kinds, chunk}
		logs, err := ix.Primary.Chain.FilterLogs(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errLogsQuery, err)
		}
		for _, l := range logs {
			if l.Removed {
				continue
			}
			if err := checkLog(l, q, contract); err != nil {
				return nil, err
			}
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b types.Log) int {
		if a.BlockNumber != b.BlockNumber {
			return cmpU64(a.BlockNumber, b.BlockNumber)
		}
		return cmpU64(uint64(a.Index), uint64(b.Index))
	})
	return out, nil
}

// decodeChannelLogs decodes contract logs; undecodable ones are logged and
// skipped (recon compares the contract state anyway).
func decodeChannelLogs(chainID *big.Int, logs []types.Log, log *slog.Logger) []channelEvent {
	var out []channelEvent
	for _, l := range logs {
		e, err := decodeChannelLog(chainID, l)
		if err != nil {
			log.Warn("indexer: undecodable channel event", "tx", l.TxHash, "index", l.Index, "err", err)
			continue
		}
		out = append(out, e)
	}
	return out
}

func decodeChannelLog(chainID *big.Int, l types.Log) (channelEvent, error) {
	if len(l.Topics) < 2 {
		return channelEvent{}, fmt.Errorf("no channel id topic")
	}
	kind, ok := channelEventKinds[l.Topics[0]]
	if !ok {
		return channelEvent{}, fmt.Errorf("unknown event %s", l.Topics[0])
	}
	e := channels.Event{ChainID: chainID, TxHash: l.TxHash, LogIndex: l.Index, Kind: kind, ChannelID: l.Topics[1]}
	if kind != channels.EventWithdrawInitiated && kind != channels.EventChannelClosed {
		if len(l.Topics) != 3 {
			return channelEvent{}, fmt.Errorf("%s with %d topics", kind, len(l.Topics))
		}
		s := common.BytesToAddress(l.Topics[2].Bytes())
		e.Sender = &s
	}
	fields := map[string]any{}
	if err := settlementABI.UnpackIntoMap(fields, channelEventNames[kind], l.Data); err != nil {
		return channelEvent{}, err
	}
	num := func(k string) *big.Int {
		if v, ok := fields[k].(*big.Int); ok {
			return v
		}
		return nil
	}
	switch kind {
	case channels.EventDeposited:
		e.Amount, e.NewTotal = num("amount"), num("newBalance")
	case channels.EventClaimed:
		e.Amount, e.NewTotal = num("claimAmount"), num("newTotalClaimed")
	case channels.EventRefunded, channels.EventWithdrawFinalized:
		e.Amount = num("amount")
	case channels.EventWithdrawInitiated:
		e.Amount = num("amount")
		if f := num("finalizeAfter"); f != nil && f.IsInt64() {
			e.FinalizeAfter = f.Int64()
		}
	}
	if kind != channels.EventChannelClosed && kind != channels.EventWithdrawInitiated && e.Amount == nil {
		return channelEvent{}, fmt.Errorf("%s without an amount", kind)
	}
	if (kind == channels.EventDeposited || kind == channels.EventClaimed) && e.NewTotal == nil {
		return channelEvent{}, fmt.Errorf("%s without a total", kind)
	}
	return channelEvent{ev: e, blockNumber: l.BlockNumber, blockHash: l.BlockHash}, nil
}

// storeChannelEvent inserts a finalized contract event and books it.
// Re-indexing a range is a no-op (the event exists).
func storeChannelEvent(ctx context.Context, tx pgx.Tx, e channelEvent) (bool, error) {
	var sender []byte
	if e.ev.Sender != nil {
		sender = e.ev.Sender.Bytes()
	}
	num := func(v *big.Int) any {
		if v == nil {
			return nil
		}
		return store.Numeric(v)
	}
	var finalizeAfter *int64
	if e.ev.Kind == channels.EventWithdrawInitiated {
		finalizeAfter = &e.ev.FinalizeAfter
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO channel_events (chain_id, tx_hash, log_index, block_number, block_hash, contract, kind, channel_id,
		                            sender, amount, new_total, finalize_after)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (chain_id, tx_hash, log_index) DO NOTHING`,
		e.ev.ChainID.Int64(), e.ev.TxHash.Bytes(), int64(e.ev.LogIndex), int64(e.blockNumber), e.blockHash.Bytes(), // #nosec G115 -- fit in int64
		channels.ContractAddress.Bytes(), e.ev.Kind, e.ev.ChannelID[:], sender, num(e.ev.Amount), num(e.ev.NewTotal), finalizeAfter)
	if err != nil {
		return false, fmt.Errorf("indexer: store channel event: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := channels.ApplyFinalized(ctx, tx, e.ev); err != nil {
		return false, fmt.Errorf("indexer: apply channel event %s: %w", e.ev.Ref(), err)
	}
	return true, nil
}

// fromContract reports whether a transfer comes from the settlement
// contract or the deposit collector: a channel refund or withdrawal (booked
// as channel_refund), never external funding.
func fromContract(a common.Address) bool {
	return a == channels.ContractAddress || a == channels.CollectorAddress
}
