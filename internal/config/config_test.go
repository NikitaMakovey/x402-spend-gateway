package config

import "testing"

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
