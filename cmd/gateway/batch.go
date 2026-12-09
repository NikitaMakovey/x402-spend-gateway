package main

import (
	"context"
	"log/slog"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// latestReader is the channel signer's contract reader (the SDK client's
// session recovery reads channels(id) at the latest block).
type latestReader struct{ *rpcClient }

// codeReader reads deployed code (eth_getCode at latest).
type codeReader interface {
	CodeAt(ctx context.Context, account common.Address, blockNumber *big.Int) ([]byte, error)
}

// batchEnabled decides whether this process pays batch-settlement
// requirements: BATCH_SETTLEMENT_ENABLED, and (unless
// BATCH_SETTLEMENT_VERIFY_CODE=false) the runtime code at the canonical
// contract and collector addresses is the pinned build with the immutables
// of this chain. A mismatch, or code that cannot be read, is an ALERT and
// turns channel payments off; exact payments are unaffected (contract
// §3.6). Only a broken embedded runtime is an error. The outcome is exported
// as spendgate_batch_settlement_state, so the two ALERTs have a metric
// (and a Prometheus rule) behind them.
func batchEnabled(ctx context.Context, cfg config.Config, eth codeReader, log *slog.Logger) (bool, error) {
	if !cfg.Batch.Enabled {
		telemetry.SetBatchSettlementState(telemetry.BatchOff)
		return false, nil
	}
	if !cfg.Batch.VerifyCode {
		log.Warn("batch-settlement contract code check disabled (BATCH_SETTLEMENT_VERIFY_CODE=false)")
		telemetry.SetBatchSettlementState(telemetry.BatchUnverified)
		return true, nil
	}
	settlement, collector, err := bscontract.Runtimes()
	if err != nil {
		return false, err
	}
	chainID, err := evm.GetEvmChainId(string(cfg.Network))
	if err != nil {
		return false, err
	}
	checks := []struct {
		name    string
		rt      bscontract.Runtime
		address common.Address
	}{
		{"x402BatchSettlement", settlement, channels.ContractAddress},
		{"ERC3009DepositCollector", collector, channels.CollectorAddress},
	}
	for _, c := range checks {
		code, err := eth.CodeAt(ctx, c.address, nil)
		if err != nil {
			log.Error("ALERT batch-settlement contract code could not be read; channel payments are disabled until a restart",
				"contract", c.name, "address", c.address, "err", err)
			telemetry.SetBatchSettlementState(telemetry.BatchCodeUnreadable)
			return false, nil
		}
		if err := c.rt.Matches(code, chainID); err != nil {
			log.Error("ALERT batch-settlement contract code does not match the pinned build; channel payments are disabled",
				"contract", c.name, "address", c.address, "err", err)
			telemetry.SetBatchSettlementState(telemetry.BatchCodeMismatch)
			return false, nil
		}
	}
	log.Info("batch-settlement enabled", "contract", channels.ContractAddress, "collector", channels.CollectorAddress)
	telemetry.SetBatchSettlementState(telemetry.BatchOn)
	return true, nil
}
