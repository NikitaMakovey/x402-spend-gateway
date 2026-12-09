package recon

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// channelRow is a channel's accounting as the snapshot saw it.
type channelRow struct {
	id                         [32]byte
	agent                      uuid.UUID
	signedCeiling, claimed     *big.Int
	onchainClaimed, onchainBal *big.Int
}

var settlementABI = func() *abi.ABI {
	a, err := bscontract.BatchSettlementMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	return a
}()

// readChannels reads the network's channels, reports the finalized
// Deposited events no reserved deposit of ours explains
// (channel_unknown_deposit), and collects the deposits reserved in the
// ledger whose authorization is not used at the cursor (they are still in
// the wallet onchain).
func (s *snapshot) readChannels(ctx context.Context) error {
	rows, err := s.tx.Query(ctx, `
		SELECT id, agent_id, signed_ceiling, claimed, onchain_total_claimed, onchain_balance
		FROM channels WHERE network = $1 AND chain_id = $2 ORDER BY created_at, id`, s.r.Network, s.chainID.Int64())
	if err != nil {
		return fmt.Errorf("recon: channels: %w", err)
	}
	for rows.Next() {
		var (
			c          channelRow
			id         []byte
			sc, cl, oc pgtype.Numeric
			ob         pgtype.Numeric
		)
		if err := rows.Scan(&id, &c.agent, &sc, &cl, &oc, &ob); err != nil {
			rows.Close()
			return err
		}
		copy(c.id[:], id)
		for _, p := range []struct {
			dst **big.Int
			src pgtype.Numeric
		}{{&c.signedCeiling, sc}, {&c.claimed, cl}, {&c.onchainClaimed, oc}, {&c.onchainBal, ob}} {
			if *p.dst, err = store.BigInt(p.src); err != nil {
				rows.Close()
				return err
			}
		}
		s.channels = append(s.channels, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = s.tx.Query(ctx, `
		SELECT c.agent_id, c.token, sum(d.amount)
		FROM channel_deposits d JOIN channels c ON c.id = d.channel_id
		WHERE c.network = $1 AND d.state = 'reserved'
		  AND NOT EXISTS (SELECT 1 FROM chain_events u
		                  WHERE u.chain_id = $2 AND u.kind = 'authorization_used' AND u.block_number <= $3
		                    AND u.authorizer = d.from_addr AND u.nonce = d.nonce)
		GROUP BY c.agent_id, c.token`, s.r.Network, s.chainID.Int64(), int64(s.cursor.Number)) // #nosec G115
	if err != nil {
		return fmt.Errorf("recon: pending channel deposits: %w", err)
	}
	for rows.Next() {
		var (
			agent uuid.UUID
			token []byte
			sum   pgtype.Numeric
		)
		if err := rows.Scan(&agent, &token, &sum); err != nil {
			rows.Close()
			return err
		}
		v, err := store.BigInt(sum)
		if err != nil {
			rows.Close()
			return err
		}
		addTo(s.pendingDeposits, walletKey{agent: agent, token: common.BytesToAddress(token)}, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = s.tx.Query(ctx, `
		SELECT e.tx_hash, e.log_index, e.block_number, e.channel_id, e.sender, e.amount
		FROM channel_events e JOIN channels c ON c.id = e.channel_id
		WHERE e.chain_id = $1 AND e.kind = 'deposited' AND e.block_number BETWEEN $2 AND $3
		  AND NOT EXISTS (SELECT 1 FROM channel_deposits d WHERE d.channel_id = e.channel_id AND d.deposit_tx = e.tx_hash)
		ORDER BY e.block_number, e.log_index`,
		s.chainID.Int64(), int64(s.rep.FromBlock), int64(s.rep.ToBlock)) // #nosec G115
	if err != nil {
		return fmt.Errorf("recon: channel deposits: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			txHash, id, sender []byte
			logIndex, block    int64
			amount             pgtype.Numeric
		)
		if err := rows.Scan(&txHash, &logIndex, &block, &id, &sender, &amount); err != nil {
			return err
		}
		v, err := store.BigInt(amount)
		if err != nil {
			return err
		}
		s.rep.Checked.Events++
		s.add(Discrepancy{Kind: KindChannelUnknownDeposit, ChainRef: s.ref(txHash, logIndex), Details: map[string]any{
			"reason":     "a finalized Deposited on an agent channel that no reserved deposit of the gateway explains",
			"channel_id": hexOf(id), "block": block, "tx_hash": hexOf(txHash), "sender": addrOf(sender), "amount": v.String(),
		}})
	}
	return rows.Err()
}

// judgeChannels compares every channel with the contract at the cursor
// block: totalClaimed above the highest ceiling the agent signed is an
// overclaim (the contract verifies the payer's signature, so this means
// a voucher was signed outside the gateway: the agent key is compromised
// or shared); a balance or totalClaimed that differs from the indexed
// events is drift. Without a chain client the indexed totals are judged.
func (s *snapshot) judgeChannels(ctx context.Context) error {
	for _, c := range s.channels {
		claimed, balance := c.onchainClaimed, c.onchainBal
		if s.r.Chain != nil {
			var err error
			if balance, claimed, err = s.channelState(ctx, c.id); err != nil {
				return err
			}
		}
		ref := fmt.Sprintf("channel:%s:0x%x@%d", s.chainID, c.id, s.cursor.Number)
		details := map[string]any{
			"agent_id": c.agent.String(), "channel_id": fmt.Sprintf("0x%x", c.id), "cursor_block": s.cursor.Number,
			"onchain_total_claimed": claimed.String(), "onchain_balance": balance.String(),
			"signed_ceiling": c.signedCeiling.String(), "ledger_claimed": c.claimed.String(),
		}
		if claimed.Cmp(c.signedCeiling) > 0 {
			details["overclaim"] = new(big.Int).Sub(claimed, c.signedCeiling).String()
			details["reason"] = "the contract's totalClaimed is above the highest voucher ceiling the gateway signed"
			s.add(Discrepancy{Kind: KindChannelOverclaim, ChainRef: ref, Details: details})
		}
		if s.r.Chain != nil && (claimed.Cmp(c.onchainClaimed) != 0 || balance.Cmp(c.onchainBal) != 0) {
			d := make(map[string]any, len(details)+2)
			for k, v := range details {
				d[k] = v
			}
			d["indexed_total_claimed"], d["indexed_balance"] = c.onchainClaimed.String(), c.onchainBal.String()
			s.add(Discrepancy{Kind: KindChannelBalanceDrift, ChainRef: ref, Details: d})
		}
	}
	return nil
}

// channelState reads channels(id) = (balance, totalClaimed) at the cursor.
func (s *snapshot) channelState(ctx context.Context, id [32]byte) (balance, claimed *big.Int, err error) {
	data, err := settlementABI.Pack("channels", id)
	if err != nil {
		return nil, nil, err
	}
	to := channels.ContractAddress
	raw, err := s.r.Chain.CallContractAtHash(ctx, ethereum.CallMsg{To: &to, Data: data}, s.cursor.Hash)
	if err != nil {
		return nil, nil, fmt.Errorf("recon: channels(0x%x) at block %d: %w", id, s.cursor.Number, err)
	}
	if len(raw) == 0 {
		return new(big.Int), new(big.Int), nil // no contract at the cursor: nothing deposited
	}
	out, err := settlementABI.Unpack("channels", raw)
	if err != nil {
		return nil, nil, fmt.Errorf("recon: unpack channels(0x%x): %w", id, err)
	}
	if len(out) != 2 {
		return nil, nil, fmt.Errorf("recon: channels(0x%x) returned %d values", id, len(out))
	}
	b, ok1 := out[0].(*big.Int)
	c, ok2 := out[1].(*big.Int)
	if !ok1 || !ok2 {
		return nil, nil, fmt.Errorf("recon: channels(0x%x) returned %T, %T", id, out[0], out[1])
	}
	return b, c, nil
}
