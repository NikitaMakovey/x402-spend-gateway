package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

type codeFunc func(common.Address) ([]byte, error)

func (f codeFunc) CodeAt(_ context.Context, a common.Address, _ *big.Int) ([]byte, error) {
	return f(a)
}

// batchEnabled: channel payments need the flag and, unless the check is
// off, the pinned contract code at the canonical addresses. Neither a
// mismatch nor an unreadable code stops the gateway (contract §3.6): it
// logs an ALERT and keeps exact payments.
func TestBatchEnabled(t *testing.T) {
	ctx := context.Background()
	c := testchain.New(t)
	cfg := config.Config{Network: config.Network(string(c.Network))}
	cfg.Batch.VerifyCode = true
	deployed := codeFunc(func(a common.Address) ([]byte, error) { return c.Client.CodeAt(ctx, a, nil) })

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	check := func(name string, cfg config.Config, eth codeReader, want bool, alert bool, state string) {
		t.Helper()
		logs.Reset()
		got, err := batchEnabled(ctx, cfg, eth, log)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != want {
			t.Errorf("%s: enabled = %v, want %v", name, got, want)
		}
		if hasAlert := strings.Contains(logs.String(), "ALERT"); hasAlert != alert {
			t.Errorf("%s: ALERT logged = %v, want %v (%s)", name, hasAlert, alert, logs.String())
		}
		// The ALERT has a metric behind it (spendgate_batch_settlement_state).
		if v := testutil.ToFloat64(telemetry.BatchSettlement.WithLabelValues(state)); v != 1 {
			t.Errorf("%s: spendgate_batch_settlement_state{state=%q} = %v, want 1", name, state, v)
		}
	}

	check("flag off", cfg, deployed, false, false, telemetry.BatchOff)
	cfg.Batch.Enabled = true
	check("not deployed", cfg, deployed, false, true, telemetry.BatchCodeMismatch)
	check("code unreadable", cfg, codeFunc(func(common.Address) ([]byte, error) {
		return nil, errors.New("rpc down")
	}), false, true, telemetry.BatchCodeUnreadable)
	c.DeployBatchSettlement(t)
	check("deployed", cfg, deployed, true, false, telemetry.BatchOn)
	other := cfg
	other.Network = "eip155:31337" // the same code expects another chain's EIP-712 domain
	check("other chain id", other, deployed, false, true, telemetry.BatchCodeMismatch)
	cfg.Batch.VerifyCode = false
	check("check off", cfg, codeFunc(func(common.Address) ([]byte, error) { return nil, errors.New("unused") }), true, false, telemetry.BatchUnverified)
}
