// Package config loads gateway configuration from the environment.
//
// EIP-712 domains for supported assets are pinned here rather than taken from
// the seller's PaymentRequirements.extra: a malicious seller must not be able
// to choose the domain the agent signs under.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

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

// Config is the runtime configuration of cmd/gateway.
type Config struct {
	// HTTPAddr is the agent API listen address. It defaults to loopback: the
	// API is plain HTTP with bearer keys, so expose it only behind a
	// TLS-terminating proxy.
	HTTPAddr       string
	DatabaseURL    string
	Network        x402.Network
	RPCURL         string
	FacilitatorURL string

	// The agents' signing key: a hex private key file (SIGNER_KEY_FILE), or a
	// go-ethereum keystore file and a file with its password. Never the key
	// itself in the environment.
	SignerKeyFile              string
	SignerKeystoreFile         string
	SignerKeystorePasswordFile string

	// MigrateOnStart applies the embedded migrations before serving.
	MigrateOnStart bool
	// MaxTimeout caps the seller's maxTimeoutSeconds and so the validity of
	// every authorization (I11).
	MaxTimeout time.Duration
	// PollInterval is the finality poller's interval.
	PollInterval time.Duration
	// RecoveryAfter is the age at which an unsigned hold is voided.
	RecoveryAfter time.Duration
	// FinalityDepth 0 reads the "finalized" block tag; N > 0 treats latest - N
	// as final (development chains without the tag only).
	FinalityDepth uint64
	// EgressPorts are the destination ports agents may fetch (EGRESS_PORTS,
	// comma-separated; default 443).
	EgressPorts []uint16
}

// FromEnv reads configuration from environment variables.
func FromEnv() (Config, error) {
	c := Config{
		HTTPAddr:                   getenv("HTTP_ADDR", "127.0.0.1:8080"),
		DatabaseURL:                os.Getenv("DATABASE_URL"),
		Network:                    x402.ParseNetwork(getenv("NETWORK", string(PolygonAmoy))),
		RPCURL:                     getenv("RPC_URL", os.Getenv("AMOY_RPC")),
		FacilitatorURL:             os.Getenv("FACILITATOR_URL"),
		SignerKeyFile:              os.Getenv("SIGNER_KEY_FILE"),
		SignerKeystoreFile:         os.Getenv("SIGNER_KEYSTORE_FILE"),
		SignerKeystorePasswordFile: os.Getenv("SIGNER_KEYSTORE_PASSWORD_FILE"),
	}
	if _, ok := LookupAsset(c.Network, ""); !ok {
		return Config{}, fmt.Errorf("config: unsupported network %q", c.Network)
	}
	var err error
	if c.MigrateOnStart, err = getbool("MIGRATE_ON_START"); err != nil {
		return Config{}, err
	}
	if c.MaxTimeout, err = getseconds("MAX_TIMEOUT_SECONDS", 300); err != nil {
		return Config{}, err
	}
	if c.PollInterval, err = getduration("POLL_INTERVAL", 5*time.Second); err != nil {
		return Config{}, err
	}
	if c.RecoveryAfter, err = getduration("RECOVERY_AFTER", 2*time.Minute); err != nil {
		return Config{}, err
	}
	if c.EgressPorts, err = getports("EGRESS_PORTS", "443"); err != nil {
		return Config{}, err
	}
	if v := os.Getenv("FINALITY_DEPTH"); v != "" {
		if c.FinalityDepth, err = strconv.ParseUint(v, 10, 64); err != nil {
			return Config{}, fmt.Errorf("config: FINALITY_DEPTH: %w", err)
		}
	}
	if c.SignerKeyFile != "" && c.SignerKeystoreFile != "" {
		return Config{}, errors.New("config: set SIGNER_KEY_FILE or SIGNER_KEYSTORE_FILE, not both")
	}
	if c.SignerKeystoreFile != "" && c.SignerKeystorePasswordFile == "" {
		return Config{}, errors.New("config: SIGNER_KEYSTORE_FILE needs SIGNER_KEYSTORE_PASSWORD_FILE")
	}
	return c, nil
}

// Allowlist returns the built-in assets of the configured network: the
// gateway pays on one network only.
func (c Config) Allowlist() Allowlist {
	var out Allowlist
	for _, a := range DefaultAssets {
		if a.Network == c.Network {
			out = append(out, a)
		}
	}
	return out
}

func getbool(key string) (bool, error) {
	v := os.Getenv(key)
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("config: %s: %w", key, err)
	}
	return b, nil
}

func getseconds(key string, def int) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return time.Duration(def) * time.Second, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 || n > 24*3600 {
		return 0, fmt.Errorf("config: %s must be a number of seconds in (0, 86400]", key)
	}
	return time.Duration(n) * time.Second, nil
}

func getports(key, def string) ([]uint16, error) {
	var out []uint16
	for f := range strings.SplitSeq(getenv(key, def), ",") {
		n, err := strconv.ParseUint(strings.TrimSpace(f), 10, 16)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("config: %s must be a comma-separated list of ports, got %q", key, f)
		}
		out = append(out, uint16(n))
	}
	return out, nil
}

func getduration(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("config: %s must be a positive duration like 5s", key)
	}
	return d, nil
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
