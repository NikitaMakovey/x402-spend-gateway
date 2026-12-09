package policy

import (
	"math/big"
	"strings"
	"testing"
)

func TestBatchSettlementRules(t *testing.T) {
	base := `{"per_payment_max":"100","daily_max":"1000","origins":[{"origin":"https://a.example","daily_max":"500","pay_to":["0x00000000000000000000000000000000000000aa"]}]`
	r, err := Parse([]byte(base + `,"batch_settlement":{"enabled":true,"escrow_max":"5000","deposit_amount":"2000"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !r.BatchEnabled() || !r.PreferBatch() || r.BatchSettlement.MaxWithdrawDelay() != MinWithdrawDelayS ||
		r.BatchSettlement.MaxChannels() != DefaultMaxChannelsPerOrigin || r.BatchSettlement.Deposit().Int64() != 2000 {
		t.Fatalf("defaults: %+v", r.BatchSettlement)
	}
	r, err = Parse([]byte(base + `,"batch_settlement":{"enabled":true,"prefer":false,"escrow_max":"5000",
		"max_withdraw_delay_s":86400,"max_channels_per_origin":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.PreferBatch() || r.BatchSettlement.MaxWithdrawDelay() != 86400 || r.BatchSettlement.MaxChannels() != 1 ||
		r.BatchSettlement.Deposit() != nil {
		t.Fatalf("explicit: %+v", r.BatchSettlement)
	}
	if r, _ := Parse([]byte(base + `}`)); r.BatchEnabled() || r.PreferBatch() {
		t.Fatal("absent batch_settlement must not enable channels")
	}
	for name, bs := range map[string]string{
		"no escrow_max":       `{"enabled":true}`,
		"zero escrow_max":     `{"enabled":true,"escrow_max":"0"}`,
		"escrow_max > u128":   `{"enabled":true,"escrow_max":"340282366920938463463374607431768211456"}`,
		"deposit > escrow":    `{"enabled":true,"escrow_max":"10","deposit_amount":"11"}`,
		"delay below minimum": `{"enabled":true,"escrow_max":"10","max_withdraw_delay_s":899}`,
		"delay above maximum": `{"enabled":true,"escrow_max":"10","max_withdraw_delay_s":2592001}`,
		"too many channels":   `{"enabled":true,"escrow_max":"10","max_channels_per_origin":101}`,
		"unknown field":       `{"enabled":true,"escrow_max":"10","refund":true}`,
	} {
		if _, err := Parse([]byte(base + `,"batch_settlement":` + bs + `}`)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCheckExposure(t *testing.T) {
	r, err := Parse([]byte(`{"per_payment_max":"100","daily_max":"1000",
		"origins":[{"origin":"https://a.example","daily_max":"500","pay_to":["0x00000000000000000000000000000000000000aa"]}],
		"batch_settlement":{"enabled":true,"escrow_max":"5000"}}`))
	if err != nil {
		t.Fatal(err)
	}
	u := Usage{DaySpent: big.NewInt(600), DayHeld: big.NewInt(300), OriginSpent: big.NewInt(400), OriginHeld: big.NewInt(50)}
	for _, c := range []struct {
		origin    string
		increment int64
		reason    Reason
	}{
		{"https://a.example", 50, ""},
		{"https://a.example", 51, ReasonOriginDailyLimit},
		{"https://b.example", 100, ""},
		{"https://b.example", 101, ReasonDailyLimit},
		{"https://a.example", 0, ""},
	} {
		d := CheckExposure(r, c.origin, u, big.NewInt(c.increment))
		if c.reason == "" && d.Outcome != Allow || c.reason != "" && d.Reason != c.reason {
			t.Errorf("%s +%d: %+v, want %q", c.origin, c.increment, d, c.reason)
		}
		if c.reason != "" && !strings.Contains(d.Detail, "exposure") {
			t.Errorf("detail %q", d.Detail)
		}
	}
}
