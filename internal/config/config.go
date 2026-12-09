// Package config loads gateway configuration from the environment.
//
// EIP-712 domains for supported assets are pinned here rather than taken from
// the seller's PaymentRequirements.extra: a malicious seller must not be able
// to choose the domain the agent signs under.
package config

import (
	"errors"
	"fmt"
	"net"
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
	HTTPAddr string
	// AdminAddr is the admin API listen address (ADMIN_ADDR, default
	// 127.0.0.1:8081). It must differ from HTTPAddr: agent and admin APIs
	// never share a listener (I9).
	AdminAddr string
	// MetricsAddr (METRICS_ADDR, default empty) serves GET /metrics on a
	// listener of its own instead of the admin listener, so a scraper (e.g.
	// Prometheus in docker on Linux) can reach the metrics without reaching
	// the admin API. It must differ from HTTPAddr and AdminAddr; the
	// endpoint is unauthenticated.
	MetricsAddr    string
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
	// MandateTTL is how long a mandate waits for a decision and, once
	// approved, for the agent's retry (MANDATE_TTL, default 1h).
	MandateTTL time.Duration

	// QuorumRPCURL is an optional second RPC (RPC_URL_QUORUM): the indexer
	// halts unless both report the same finalized block hash.
	QuorumRPCURL string
	// Indexer settings (ADR-0006).
	Indexer IndexerConfig
	// Reconciler settings.
	ReconStuckMargin time.Duration // RECON_STUCK_MARGIN, default 5m
	ReconPostGrace   time.Duration // RECON_POST_GRACE, default 1m
	// ReconMaxCursorLag: a run whose indexer cursor block is older than this
	// (by wall clock) is stale, not clean (RECON_MAX_CURSOR_LAG, default 15m).
	ReconMaxCursorLag time.Duration
	// Batch-settlement channels (ADR-0007).
	Batch BatchConfig
}

// BatchConfig configures batch-settlement payments.
type BatchConfig struct {
	// Enabled accepts batch-settlement requirements at all
	// (BATCH_SETTLEMENT_ENABLED, default false); each agent's policy must
	// also enable them. It needs the indexer: deposits, claims and refunds
	// reach the ledger only from finalized contract events.
	Enabled bool
	// VerifyCode compares the contract and collector runtime code at the
	// canonical addresses with the pinned build at startup and refuses to
	// serve channel payments on a mismatch (BATCH_SETTLEMENT_VERIFY_CODE,
	// default true).
	VerifyCode bool
	// LeaseTimeout bounds one payment on a channel (CHANNEL_LEASE_TIMEOUT,
	// default 60s); LeaseWait is how long a payment waits for a busy channel
	// (CHANNEL_LEASE_WAIT, default 2s).
	LeaseTimeout time.Duration
	LeaseWait    time.Duration
}

// Upper bounds of the indexer's block counts.
const (
	MaxIndexerRange = 10_000
	MaxStagingDepth = 1_024
)

// IndexerConfig configures the chain indexer (internal/indexer).
type IndexerConfig struct {
	// Enabled runs the indexer inside `spendgate serve` (INDEXER_ENABLED,
	// default true).
	Enabled bool
	// Interval between ticks (INDEXER_INTERVAL, default 5s).
	Interval time.Duration
	// MaxRange is the most blocks per eth_getLogs (INDEXER_MAX_RANGE, default 500).
	MaxRange uint64
	// StartBlock is where a new cursor starts (INDEXER_START_BLOCK); nil:
	// the finalized head at the first run.
	StartBlock *uint64
	// RecordDeposits records finalized inbound transfers into agent wallets
	// as ledger deposits (INDEXER_RECORD_DEPOSITS, default true).
	RecordDeposits bool
	// Staging records unfinalized blocks to watch reorgs (INDEXER_STAGING,
	// default false), up to StagingDepth blocks (INDEXER_STAGING_DEPTH, 64).
	Staging      bool
	StagingDepth uint64
	// StallAfter: alert when the finalized head has not advanced for this
	// long (INDEXER_STALL_AFTER, default 60s).
	StallAfter time.Duration
}

// FromEnv reads configuration from environment variables.
func FromEnv() (Config, error) {
	c := Config{
		HTTPAddr:                   getenv("HTTP_ADDR", "127.0.0.1:8080"),
		AdminAddr:                  getenv("ADMIN_ADDR", "127.0.0.1:8081"),
		MetricsAddr:                os.Getenv("METRICS_ADDR"),
		DatabaseURL:                os.Getenv("DATABASE_URL"),
		Network:                    x402.ParseNetwork(getenv("NETWORK", string(PolygonAmoy))),
		RPCURL:                     getenv("RPC_URL", os.Getenv("AMOY_RPC")),
		FacilitatorURL:             os.Getenv("FACILITATOR_URL"),
		SignerKeyFile:              os.Getenv("SIGNER_KEY_FILE"),
		SignerKeystoreFile:         os.Getenv("SIGNER_KEYSTORE_FILE"),
		SignerKeystorePasswordFile: os.Getenv("SIGNER_KEYSTORE_PASSWORD_FILE"),
		QuorumRPCURL:               os.Getenv("RPC_URL_QUORUM"),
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
	if c.MandateTTL, err = getduration("MANDATE_TTL", time.Hour); err != nil {
		return Config{}, err
	}
	if same, err := SameListener(c.AdminAddr, c.HTTPAddr); err != nil {
		return Config{}, fmt.Errorf("config: ADMIN_ADDR / HTTP_ADDR: %w", err)
	} else if same {
		return Config{}, errors.New("config: ADMIN_ADDR must not share a port with HTTP_ADDR (the admin API needs its own listener)")
	}
	if c.MetricsAddr != "" {
		for name, other := range map[string]string{"HTTP_ADDR": c.HTTPAddr, "ADMIN_ADDR": c.AdminAddr} {
			if same, err := SameListener(c.MetricsAddr, other); err != nil {
				return Config{}, fmt.Errorf("config: METRICS_ADDR / %s: %w", name, err)
			} else if same {
				return Config{}, fmt.Errorf("config: METRICS_ADDR must not share a port with %s (metrics get their own listener)", name)
			}
		}
	}
	if v := os.Getenv("FINALITY_DEPTH"); v != "" {
		if c.FinalityDepth, err = strconv.ParseUint(v, 10, 64); err != nil {
			return Config{}, fmt.Errorf("config: FINALITY_DEPTH: %w", err)
		}
	}
	if err := c.readIndexer(); err != nil {
		return Config{}, err
	}
	if err := c.readBatch(); err != nil {
		return Config{}, err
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

func (c *Config) readIndexer() error {
	var err error
	ix := &c.Indexer
	if ix.Enabled, err = getboolDefault("INDEXER_ENABLED", true); err != nil {
		return err
	}
	if ix.RecordDeposits, err = getboolDefault("INDEXER_RECORD_DEPOSITS", true); err != nil {
		return err
	}
	if ix.Staging, err = getbool("INDEXER_STAGING"); err != nil {
		return err
	}
	if ix.Interval, err = getduration("INDEXER_INTERVAL", 5*time.Second); err != nil {
		return err
	}
	if ix.StallAfter, err = getduration("INDEXER_STALL_AFTER", time.Minute); err != nil {
		return err
	}
	if ix.MaxRange, err = getuint("INDEXER_MAX_RANGE", 500); err != nil {
		return err
	}
	if ix.StagingDepth, err = getuint("INDEXER_STAGING_DEPTH", 64); err != nil {
		return err
	}
	if ix.MaxRange == 0 || ix.MaxRange > MaxIndexerRange {
		return fmt.Errorf("config: INDEXER_MAX_RANGE must be between 1 and %d", MaxIndexerRange)
	}
	if ix.StagingDepth == 0 || ix.StagingDepth > MaxStagingDepth {
		return fmt.Errorf("config: INDEXER_STAGING_DEPTH must be between 1 and %d", MaxStagingDepth)
	}
	if v := os.Getenv("INDEXER_START_BLOCK"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return fmt.Errorf("config: INDEXER_START_BLOCK: %w", err)
		}
		ix.StartBlock = &n
	}
	if c.ReconStuckMargin, err = getduration("RECON_STUCK_MARGIN", 5*time.Minute); err != nil {
		return err
	}
	if c.ReconPostGrace, err = getduration("RECON_POST_GRACE", time.Minute); err != nil {
		return err
	}
	if c.ReconMaxCursorLag, err = getduration("RECON_MAX_CURSOR_LAG", 15*time.Minute); err != nil {
		return err
	}
	if c.QuorumRPCURL != "" && c.QuorumRPCURL == c.RPCURL {
		return errors.New("config: RPC_URL_QUORUM must be a different RPC than RPC_URL")
	}
	return nil
}

func getuint(key string, def uint64) (uint64, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("config: %s: %w", key, err)
	}
	return n, nil
}

func getboolDefault(key string, def bool) (bool, error) {
	if os.Getenv(key) == "" {
		return def, nil
	}
	return getbool(key)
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

// SameListener reports whether two listen addresses ("host:port") could
// accept the same connections: the same port, and the same host or a
// wildcard host on either side ("", 0.0.0.0, ::). Some systems let a
// wildcard and a specific address bind the same port side by side, so
// comparing the strings is not enough (":8080" and "127.0.0.1:8080").
func SameListener(a, b string) (bool, error) {
	ha, pa, err := splitListen(a)
	if err != nil {
		return false, err
	}
	hb, pb, err := splitListen(b)
	if err != nil {
		return false, err
	}
	if pa != pb {
		return false, nil
	}
	return ha == hb || wildcard(ha) || wildcard(hb), nil
}

// IsLoopback reports whether a listen address binds only to loopback.
func IsLoopback(addr string) bool {
	h, _, err := splitListen(addr)
	if err != nil {
		return false
	}
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func splitListen(addr string) (host string, port int, err error) {
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	n, err := net.LookupPort("tcp", p)
	if err != nil {
		return "", 0, err
	}
	h = strings.ToLower(h)
	if ip := net.ParseIP(h); ip != nil {
		h = ip.String()
	}
	return h, n, nil
}

func wildcard(h string) bool {
	if h == "" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsUnspecified()
}

func (c *Config) readBatch() error {
	var err error
	b := &c.Batch
	if b.Enabled, err = getbool("BATCH_SETTLEMENT_ENABLED"); err != nil {
		return err
	}
	if b.VerifyCode, err = getboolDefault("BATCH_SETTLEMENT_VERIFY_CODE", true); err != nil {
		return err
	}
	if b.LeaseTimeout, err = getduration("CHANNEL_LEASE_TIMEOUT", time.Minute); err != nil {
		return err
	}
	if b.LeaseWait, err = getduration("CHANNEL_LEASE_WAIT", 2*time.Second); err != nil {
		return err
	}
	if b.Enabled && !c.Indexer.Enabled {
		return errors.New("config: BATCH_SETTLEMENT_ENABLED needs INDEXER_ENABLED (channel money reaches the ledger from contract events)")
	}
	if b.LeaseTimeout <= 0 || b.LeaseWait < 0 || b.LeaseWait > b.LeaseTimeout {
		return errors.New("config: CHANNEL_LEASE_TIMEOUT must be positive and CHANNEL_LEASE_WAIT between 0 and it")
	}
	return nil
}
