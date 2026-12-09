package bscontract_test

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/channels/bscontract"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

// The startup code check (cmd/gateway batchEnabled) accepts the canonical
// deployment and refuses code that differs anywhere, immutables included.
func TestRuntimeMatchesDeployedCode(t *testing.T) {
	ctx := context.Background()
	c := testchain.New(t)
	c.DeployBatchSettlement(t)
	settlement, collector, err := bscontract.Runtimes()
	if err != nil {
		t.Fatal(err)
	}
	code := func(addr common.Address) []byte {
		b, err := c.Client.CodeAt(ctx, addr, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sCode, cCode := code(bscontract.SettlementAddress), code(bscontract.CollectorAddress)
	if err := settlement.Matches(sCode, c.ChainID); err != nil {
		t.Fatalf("settlement: %v", err)
	}
	if err := collector.Matches(cCode, c.ChainID); err != nil {
		t.Fatalf("collector: %v", err)
	}

	// The settlement's immutables are the domain of this chain: another
	// chain id expects another domain separator.
	if err := settlement.Matches(sCode, new(big.Int).Add(c.ChainID, big.NewInt(1))); err == nil {
		t.Error("settlement code matched the runtime of another chain id")
	}
	// A collector forwarding to another settlement contract (its only
	// immutable patched) is not the canonical collector.
	for _, ref := range collector.ImmutableReferences["9055"] {
		patched := bytes.Clone(cCode)
		patched[ref.Start+ref.Length-1] ^= 0xee
		if err := collector.Matches(patched, c.ChainID); err == nil {
			t.Errorf("collector with the immutable at %d patched matched", ref.Start)
		}
	}
	// Every settlement immutable is checked, not masked.
	for id, refs := range settlement.ImmutableReferences {
		patched := bytes.Clone(sCode)
		patched[refs[0].Start] ^= 0x01
		if err := settlement.Matches(patched, c.ChainID); err == nil {
			t.Errorf("settlement with immutable %s patched matched", id)
		}
	}
	// Plain code bytes, and the length.
	patched := bytes.Clone(sCode)
	patched[0] ^= 0xff
	if err := settlement.Matches(patched, c.ChainID); err == nil {
		t.Error("settlement with its first byte flipped matched")
	}
	if err := settlement.Matches(sCode[1:], c.ChainID); err == nil {
		t.Error("truncated settlement code matched")
	}
	if err := collector.Matches(sCode, c.ChainID); err == nil {
		t.Error("settlement code matched the collector runtime")
	}
	if err := settlement.Matches(nil, c.ChainID); err == nil {
		t.Error("no code matched")
	}
}

func TestRuntimeWithoutImmutableValues(t *testing.T) {
	settlement, _, err := bscontract.Runtimes()
	if err != nil {
		t.Fatal(err)
	}
	settlement.Immutables = nil
	if _, err := settlement.Expected(big.NewInt(1)); err == nil {
		t.Error("a runtime without immutable values built an expected code")
	}
}
