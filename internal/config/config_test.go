package config

import (
	"slices"
	"testing"
	"time"
)

func TestLookupAsset(t *testing.T) {
	tests := []struct {
		name     string
		network  string
		address  string
		wantOK   bool
		wantName string
	}{
		{"amoy usdc mixed case", "eip155:80002", "0x41E94Eb019C0762f9Bfcf9Fb1E58725BfB0e7582", true, "USDC"},
		{"mainnet usdc", "eip155:137", "0x3c499c542cEF5E3811e1192ce70d8cC03d5c3359", true, "USD Coin"},
		{"wrong network for asset", "eip155:137", "0x41E94Eb019C0762f9Bfcf9Fb1E58725BfB0e7582", false, ""},
		{"unknown network", "eip155:1", "", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, ok := LookupAsset(Network(tt.network), tt.address)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if ok && a.Domain.Name != tt.wantName {
				t.Fatalf("domain name = %q, want %q", a.Domain.Name, tt.wantName)
			}
		})
	}
}

func TestFromEnvRejectsUnknownNetwork(t *testing.T) {
	t.Setenv("NETWORK", "eip155:1")
	if _, err := FromEnv(); err == nil {
		t.Fatal("expected error for unsupported network")
	}
}

func TestAllowlistIsolatedFromDefaults(t *testing.T) {
	local := Allowlist{{Network: "eip155:1337", Address: "0x00000000000000000000000000000000000000aa", Decimals: 6, Domain: EIP712Domain{Name: "USDC", Version: "2"}}}
	if _, ok := local.Lookup("eip155:1337", "0x00000000000000000000000000000000000000AA"); !ok {
		t.Fatal("local allowlist lookup failed")
	}
	if _, ok := LookupAsset("eip155:1337", ""); ok {
		t.Fatal("local asset leaked into DefaultAssets")
	}
}

func TestFromEnv(t *testing.T) {
	for _, k := range []string{"HTTP_ADDR", "DATABASE_URL", "NETWORK", "RPC_URL", "AMOY_RPC", "SIGNER_KEY_FILE",
		"SIGNER_KEYSTORE_FILE", "SIGNER_KEYSTORE_PASSWORD_FILE", "MIGRATE_ON_START", "MAX_TIMEOUT_SECONDS",
		"POLL_INTERVAL", "RECOVERY_AFTER", "FINALITY_DEPTH", "EGRESS_PORTS", "ADMIN_ADDR", "METRICS_ADDR", "MANDATE_TTL"} {
		t.Setenv(k, "")
	}
	t.Setenv("AMOY_RPC", "https://amoy.example")
	t.Setenv("MIGRATE_ON_START", "true")
	t.Setenv("MAX_TIMEOUT_SECONDS", "60")
	t.Setenv("POLL_INTERVAL", "2s")
	t.Setenv("FINALITY_DEPTH", "12")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.RPCURL != "https://amoy.example" || !c.MigrateOnStart || c.MaxTimeout.Seconds() != 60 ||
		c.PollInterval.Seconds() != 2 || c.FinalityDepth != 12 || c.RecoveryAfter.Minutes() != 2 {
		t.Fatalf("config = %+v", c)
	}
	// Loopback by default: the agent API is plain HTTP with bearer keys.
	if c.HTTPAddr != "127.0.0.1:8080" || !slices.Equal(c.EgressPorts, []uint16{443}) {
		t.Fatalf("defaults: addr %q, egress ports %v", c.HTTPAddr, c.EgressPorts)
	}
	// The admin API has its own loopback listener.
	if c.AdminAddr != "127.0.0.1:8081" || c.MandateTTL != time.Hour {
		t.Fatalf("defaults: admin addr %q, mandate TTL %s", c.AdminAddr, c.MandateTTL)
	}
	t.Setenv("EGRESS_PORTS", "443, 8443")
	if c, err := FromEnv(); err != nil || !slices.Equal(c.EgressPorts, []uint16{443, 8443}) {
		t.Fatalf("EGRESS_PORTS: %v, %v", c.EgressPorts, err)
	}
	t.Setenv("EGRESS_PORTS", "")
	if al := c.Allowlist(); len(al) != 1 || al[0].Network != PolygonAmoy {
		t.Fatalf("allowlist = %+v", al)
	}
	t.Setenv("RPC_URL", "https://rpc.example")
	if c, _ := FromEnv(); c.RPCURL != "https://rpc.example" {
		t.Fatalf("RPC_URL should win over AMOY_RPC: %q", c.RPCURL)
	}

	for k, v := range map[string]string{
		"MAX_TIMEOUT_SECONDS": "0", "POLL_INTERVAL": "soon", "MIGRATE_ON_START": "maybe", "FINALITY_DEPTH": "-1",
		"EGRESS_PORTS": "443,70000", "MANDATE_TTL": "-1h",
		"ADMIN_ADDR": "127.0.0.1:8080", // same listener as the agent API
	} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := FromEnv(); err == nil {
				t.Fatalf("%s=%s accepted", k, v)
			}
		})
	}
	t.Run("admin on the agent port via a wildcard", func(t *testing.T) {
		t.Setenv("ADMIN_ADDR", ":8080") // HTTP_ADDR defaults to 127.0.0.1:8080
		if _, err := FromEnv(); err == nil {
			t.Fatal("ADMIN_ADDR=:8080 accepted next to HTTP_ADDR=127.0.0.1:8080")
		}
	})
	t.Run("both key sources", func(t *testing.T) {
		t.Setenv("SIGNER_KEY_FILE", "/k")
		t.Setenv("SIGNER_KEYSTORE_FILE", "/ks")
		if _, err := FromEnv(); err == nil {
			t.Fatal("accepted two key sources")
		}
	})
	t.Run("keystore without password", func(t *testing.T) {
		t.Setenv("SIGNER_KEYSTORE_FILE", "/ks")
		if _, err := FromEnv(); err == nil {
			t.Fatal("accepted a keystore without a password file")
		}
	})
}

// METRICS_ADDR is optional and never shares a port with the agent or the
// admin listener.
func TestMetricsAddr(t *testing.T) {
	t.Setenv("AMOY_RPC", "https://amoy.example")
	t.Setenv("HTTP_ADDR", "127.0.0.1:8080")
	t.Setenv("ADMIN_ADDR", "127.0.0.1:8081")
	for addr, ok := range map[string]bool{
		"":               true,
		"127.0.0.1:9464": true,
		"0.0.0.0:9464":   true,
		":8080":          false,
		"127.0.0.1:8081": false,
		"9464":           false,
	} {
		t.Setenv("METRICS_ADDR", addr)
		c, err := FromEnv()
		if (err == nil) != ok {
			t.Errorf("METRICS_ADDR=%q: err = %v, want ok %v", addr, err, ok)
		}
		if err == nil && c.MetricsAddr != addr {
			t.Errorf("METRICS_ADDR=%q read as %q", addr, c.MetricsAddr)
		}
	}
}

// The admin and agent listeners must not overlap even when the strings
// differ: on some systems ":8080" and "127.0.0.1:8080" both bind, and the
// admin API would answer on the agent's port.
func TestSameListener(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"127.0.0.1:8080", "127.0.0.1:8080", true},
		{":8080", "127.0.0.1:8080", true},
		{"0.0.0.0:8080", "127.0.0.1:8080", true},
		{"[::]:8080", "127.0.0.1:8080", true},
		{"127.0.0.1:8080", ":8080", true},
		{"127.0.0.1:08080", "127.0.0.1:8080", true},
		{"LOCALHOST:8080", "localhost:8080", true},
		{"127.0.0.1:8081", "127.0.0.1:8080", false},
		{"127.0.0.1:8080", "10.0.0.1:8080", false},
		{":8081", ":8080", false},
	} {
		got, err := SameListener(c.a, c.b)
		if err != nil || got != c.want {
			t.Errorf("SameListener(%q, %q) = %v, %v; want %v", c.a, c.b, got, err, c.want)
		}
	}
	if _, err := SameListener("8080", ":8080"); err == nil {
		t.Error("an address without a port was accepted")
	}
	for addr, want := range map[string]bool{
		"127.0.0.1:8081": true, "[::1]:8081": true, "localhost:8081": true,
		":8081": false, "0.0.0.0:8081": false, "10.0.0.1:8081": false,
	} {
		if got := IsLoopback(addr); got != want {
			t.Errorf("IsLoopback(%q) = %v", addr, got)
		}
	}
}

func TestFromEnvIndexer(t *testing.T) {
	for _, k := range []string{"INDEXER_ENABLED", "INDEXER_RECORD_DEPOSITS", "INDEXER_STAGING", "INDEXER_INTERVAL",
		"INDEXER_STALL_AFTER", "INDEXER_MAX_RANGE", "INDEXER_STAGING_DEPTH", "INDEXER_START_BLOCK",
		"RECON_STUCK_MARGIN", "RECON_POST_GRACE", "RECON_MAX_CURSOR_LAG", "RPC_URL_QUORUM", "RPC_URL", "NETWORK", "ADMIN_ADDR", "HTTP_ADDR"} {
		t.Setenv(k, "")
	}
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	ix := c.Indexer
	if !ix.Enabled || !ix.RecordDeposits || ix.Staging || ix.Interval != 5*time.Second || ix.StallAfter != time.Minute ||
		ix.MaxRange != 500 || ix.StagingDepth != 64 || ix.StartBlock != nil ||
		c.ReconStuckMargin != 5*time.Minute || c.ReconPostGrace != time.Minute || c.ReconMaxCursorLag != 15*time.Minute ||
		c.QuorumRPCURL != "" {
		t.Fatalf("defaults = %+v, recon %s/%s", ix, c.ReconStuckMargin, c.ReconPostGrace)
	}
	t.Setenv("INDEXER_ENABLED", "false")
	t.Setenv("INDEXER_STAGING", "true")
	t.Setenv("INDEXER_START_BLOCK", "123")
	t.Setenv("INDEXER_STALL_AFTER", "30s")
	t.Setenv("RPC_URL", "https://a.example")
	t.Setenv("RPC_URL_QUORUM", "https://b.example")
	if c, err = FromEnv(); err != nil {
		t.Fatal(err)
	}
	if c.Indexer.Enabled || !c.Indexer.Staging || c.Indexer.StartBlock == nil || *c.Indexer.StartBlock != 123 ||
		c.Indexer.StallAfter != 30*time.Second || c.QuorumRPCURL != "https://b.example" {
		t.Fatalf("config = %+v", c.Indexer)
	}
	t.Setenv("INDEXER_MAX_RANGE", "10000")
	t.Setenv("INDEXER_STAGING_DEPTH", "1024")
	t.Setenv("RECON_MAX_CURSOR_LAG", "1h")
	if c, err = FromEnv(); err != nil {
		t.Fatal(err)
	}
	if c.Indexer.MaxRange != MaxIndexerRange || c.Indexer.StagingDepth != MaxStagingDepth || c.ReconMaxCursorLag != time.Hour {
		t.Fatalf("limits = %+v, lag %s", c.Indexer, c.ReconMaxCursorLag)
	}
	for _, kv := range [][2]string{
		{"INDEXER_MAX_RANGE", "0"}, {"INDEXER_MAX_RANGE", "10001"},
		// cursor + range would overflow uint64.
		{"INDEXER_MAX_RANGE", "18446744073709551615"},
		{"INDEXER_STAGING_DEPTH", "0"}, {"INDEXER_STAGING_DEPTH", "1025"},
		{"INDEXER_START_BLOCK", "-1"}, {"INDEXER_STALL_AFTER", "0s"}, {"RECON_MAX_CURSOR_LAG", "0s"},
		{"INDEXER_ENABLED", "sometimes"}, {"RPC_URL_QUORUM", "https://a.example"}, // the same RPC is no quorum
	} {
		k, v := kv[0], kv[1]
		t.Run(k+"="+v, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := FromEnv(); err == nil {
				t.Fatalf("%s=%s accepted", k, v)
			}
		})
	}
}

func TestFromEnvBatch(t *testing.T) {
	for _, k := range []string{"BATCH_SETTLEMENT_ENABLED", "BATCH_SETTLEMENT_VERIFY_CODE", "CHANNEL_LEASE_TIMEOUT",
		"CHANNEL_LEASE_WAIT", "INDEXER_ENABLED", "NETWORK", "AMOY_RPC", "RPC_URL"} {
		t.Setenv(k, "")
	}
	t.Setenv("AMOY_RPC", "https://amoy.example")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.Batch.Enabled || !c.Batch.VerifyCode || c.Batch.LeaseTimeout != time.Minute || c.Batch.LeaseWait != 2*time.Second {
		t.Fatalf("batch defaults = %+v", c.Batch)
	}

	// Channel money reaches the ledger from contract events only.
	t.Setenv("BATCH_SETTLEMENT_ENABLED", "true")
	t.Setenv("INDEXER_ENABLED", "false")
	if _, err := FromEnv(); err == nil {
		t.Fatal("BATCH_SETTLEMENT_ENABLED without INDEXER_ENABLED was accepted")
	}
	t.Setenv("INDEXER_ENABLED", "true")
	t.Setenv("BATCH_SETTLEMENT_VERIFY_CODE", "false")
	t.Setenv("CHANNEL_LEASE_TIMEOUT", "90s")
	t.Setenv("CHANNEL_LEASE_WAIT", "5s")
	if c, err = FromEnv(); err != nil {
		t.Fatal(err)
	}
	if !c.Batch.Enabled || c.Batch.VerifyCode || c.Batch.LeaseTimeout != 90*time.Second || c.Batch.LeaseWait != 5*time.Second {
		t.Fatalf("batch = %+v", c.Batch)
	}

	for _, tc := range []struct{ timeout, wait string }{
		{"0s", "1s"},     // no timeout
		{"10s", "-1s"},   // negative wait
		{"10s", "11s"},   // waits longer than a payment may take
		{"nope", "1s"},   // not a duration
		{"10s", "never"}, // not a duration
	} {
		t.Setenv("CHANNEL_LEASE_TIMEOUT", tc.timeout)
		t.Setenv("CHANNEL_LEASE_WAIT", tc.wait)
		if _, err := FromEnv(); err == nil {
			t.Errorf("CHANNEL_LEASE_TIMEOUT=%s CHANNEL_LEASE_WAIT=%s accepted", tc.timeout, tc.wait)
		}
	}
	t.Setenv("CHANNEL_LEASE_TIMEOUT", "")
	t.Setenv("CHANNEL_LEASE_WAIT", "")
	t.Setenv("BATCH_SETTLEMENT_ENABLED", "maybe")
	if _, err := FromEnv(); err == nil {
		t.Error("BATCH_SETTLEMENT_ENABLED=maybe accepted")
	}
}
