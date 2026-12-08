// Package config loads gateway configuration from the environment.
//
// EIP-712 domains for supported assets are pinned here rather than taken from
// the seller's PaymentRequirements.extra: a malicious seller must not be able
// to choose the domain the agent signs under.
package config

import (
	"fmt"
	"os"
	"strings"

	x402 "github.com/x402-foundation/x402/go/v2"
)

// EIP712Domain is the token domain the agent signs EIP-3009 authorizations under.
type EIP712Domain struct {
	Name    string
	Version string
}

// Asset is an allowlisted (network, token) pair.
type Asset struct {
	Network  x402.Network
	Address  string // lower-case hex, 0x-prefixed
	Decimals int
	Domain   EIP712Domain
}

// Known networks (CAIP-2).
const (
	PolygonMainnet x402.Network = "eip155:137"
	PolygonAmoy    x402.Network = "eip155:80002"
)

// Allowlist is a set of (network, asset) pairs with pinned EIP-712 domains.
type Allowlist []Asset

// DefaultAssets is the built-in production allowlist. Note the domain name
// differs between Amoy ("USDC") and mainnet ("USD Coin"). Tests that need a
// local token build their own Allowlist instead of mutating this one.
var DefaultAssets = Allowlist{
	{
		Network:  PolygonAmoy,
		Address:  "0x41e94eb019c0762f9bfcf9fb1e58725bfb0e7582",
		Decimals: 6,
		Domain:   EIP712Domain{Name: "USDC", Version: "2"},
	},
	{
		Network:  PolygonMainnet,
		Address:  "0x3c499c542cef5e3811e1192ce70d8cc03d5c3359",
		Decimals: 6,
		Domain:   EIP712Domain{Name: "USD Coin", Version: "2"},
	},
}

// Config is the runtime configuration.
type Config struct {
	HTTPAddr       string
	DatabaseURL    string
	Network        x402.Network
	RPCURL         string
	FacilitatorURL string
}

// FromEnv reads configuration from environment variables.
func FromEnv() (Config, error) {
	c := Config{
		HTTPAddr:       getenv("HTTP_ADDR", ":8080"),
		DatabaseURL:    os.Getenv("DATABASE_URL"),
		Network:        x402.ParseNetwork(getenv("NETWORK", string(PolygonAmoy))),
		RPCURL:         os.Getenv("AMOY_RPC"),
		FacilitatorURL: os.Getenv("FACILITATOR_URL"),
	}
	if _, ok := LookupAsset(c.Network, ""); !ok {
		return Config{}, fmt.Errorf("config: unsupported network %q", c.Network)
	}
	return c, nil
}

// LookupAsset finds an asset in DefaultAssets. An empty address matches any
// asset on the network.
func LookupAsset(network x402.Network, address string) (Asset, bool) {
	return DefaultAssets.Lookup(network, address)
}

// Lookup finds an allowlisted asset. An empty address matches any asset on
// the network. Address comparison is case-insensitive.
func (l Allowlist) Lookup(network x402.Network, address string) (Asset, bool) {
	address = strings.ToLower(address)
	for _, a := range l {
		if a.Network == network && (address == "" || a.Address == address) {
			return a, true
		}
	}
	return Asset{}, false
}

func getenv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// Network converts a string to a CAIP-2 network identifier.
func Network(s string) x402.Network { return x402.ParseNetwork(s) }
