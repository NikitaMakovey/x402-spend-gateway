// Package egress is the gateway's outbound HTTP client. Agents ask the gateway
// to fetch URLs on their behalf, so every outbound request is a potential SSRF
// vector: an agent (or a prompt-injected one) could point it at cloud metadata
// (169.254.169.254), the gateway's own database or admin port, or anything
// else on the internal network.
//
// The guard:
//
//   - accepts only https URLs without userinfo (Options.AllowHTTP is for tests
//     against httptest servers), to an allowed port (443 unless configured),
//     so the gateway cannot be used to reach other services on public hosts
//     or to scan ports;
//   - checks the IP address of every connection in a net.Dialer Control hook,
//     i.e. after DNS resolution and immediately before connect(2). A name that
//     resolves to a public address at one moment and a private one the next
//     (DNS rebinding) is checked at the moment that matters. Loopback,
//     private, link-local, multicast, unspecified, CGNAT, documentation and
//     other special-purpose ranges are blocked, for IPv4, IPv6 and IPv4-mapped
//     IPv6 (::ffff:127.0.0.1) alike; IPv6 outside global unicast (2000::/3)
//     is blocked; so are the addresses of the gateway host's own interfaces;
//   - ignores HTTP(S)_PROXY from the environment (a proxy would move the
//     connection, and so the check, elsewhere);
//   - never follows redirects (the 3xx is returned to the agent as is);
//   - bounds dial, TLS, header and total time, header size and body size.
package egress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

// Defaults for Options.
const (
	DefaultDialTimeout            = 5 * time.Second
	DefaultTLSHandshakeTimeout    = 5 * time.Second
	DefaultResponseHeaderTimeout  = 15 * time.Second
	DefaultTimeout                = 30 * time.Second
	DefaultMaxResponseBytes       = 1 << 20 // 1 MiB
	DefaultMaxResponseHeaderBytes = 64 << 10
)

// DefaultPorts are the destination ports allowed when Options.Ports is empty.
var DefaultPorts = []uint16{443}

// Errors.
var (
	// ErrURLNotAllowed: the URL is malformed or uses a refused scheme or form.
	ErrURLNotAllowed = errors.New("egress: url not allowed")
	// ErrAddressBlocked: the destination resolved to a blocked IP address.
	// Use errors.As with *BlockedError for the address.
	ErrAddressBlocked = errors.New("egress: destination address blocked")
	// ErrResponseTooLarge: the response body exceeds MaxResponseBytes.
	ErrResponseTooLarge = errors.New("egress: response body too large")
)

// BlockedError reports a connection refused by the address guard.
type BlockedError struct {
	Addr netip.Addr
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("egress: destination address %s is blocked", e.Addr)
}

// Unwrap makes errors.Is(err, ErrAddressBlocked) true.
func (e *BlockedError) Unwrap() error { return ErrAddressBlocked }

// Options configures a Client.
type Options struct {
	// AllowHTTP permits plain http URLs. Tests only (httptest servers).
	AllowHTTP bool
	// AllowPrefixes exempts these ranges from the blocklist. Tests only, e.g.
	// 127.0.0.0/8 for httptest servers. Never set it in production.
	AllowPrefixes []netip.Prefix
	// Ports are the allowed destination ports; empty means DefaultPorts.
	Ports []uint16
	// AllowAnyPort disables the port check. Tests only (httptest servers
	// listen on random ports).
	AllowAnyPort bool

	DialTimeout            time.Duration
	TLSHandshakeTimeout    time.Duration
	ResponseHeaderTimeout  time.Duration
	Timeout                time.Duration // whole request, body included
	MaxResponseBytes       int64
	MaxResponseHeaderBytes int64

	// Transport wraps the guarded transport (tests use it to observe
	// requests). It must not dial on its own.
	Transport func(http.RoundTripper) http.RoundTripper
}

// Client performs guarded outbound requests.
type Client struct {
	opts Options
	http *http.Client
	// base is the guarded transport under the tracing and test wrappers.
	base *http.Transport
	// local are the addresses of this host's interfaces, blocked on top of
	// IsBlocked (a public address of the gateway host may expose services
	// bound to 0.0.0.0, such as the database or the admin API).
	local []netip.Addr
}

// interfaceAddrs lists this host's addresses; a variable for tests.
var interfaceAddrs = net.InterfaceAddrs

// Response is a fully read outbound response.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// New builds a Client.
func New(opts Options) *Client {
	opts.DialTimeout = orDefault(opts.DialTimeout, DefaultDialTimeout)
	opts.TLSHandshakeTimeout = orDefault(opts.TLSHandshakeTimeout, DefaultTLSHandshakeTimeout)
	opts.ResponseHeaderTimeout = orDefault(opts.ResponseHeaderTimeout, DefaultResponseHeaderTimeout)
	opts.Timeout = orDefault(opts.Timeout, DefaultTimeout)
	if opts.MaxResponseBytes <= 0 {
		opts.MaxResponseBytes = DefaultMaxResponseBytes
	}
	if opts.MaxResponseHeaderBytes <= 0 {
		opts.MaxResponseHeaderBytes = DefaultMaxResponseHeaderBytes
	}
	if len(opts.Ports) == 0 {
		opts.Ports = DefaultPorts
	}

	c := &Client{opts: opts, local: localAddrs()}
	dialer := &net.Dialer{
		Timeout: opts.DialTimeout,
		Control: c.control,
	}
	c.base = &http.Transport{
		Proxy:                  nil, // never HTTP(S)_PROXY: the check must see the real peer
		DialContext:            dialer.DialContext,
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    opts.TLSHandshakeTimeout,
		ResponseHeaderTimeout:  opts.ResponseHeaderTimeout,
		MaxResponseHeaderBytes: opts.MaxResponseHeaderBytes,
		MaxIdleConns:           100,
		// The default (2) reopens a TLS connection for almost every
		// concurrent request to one busy seller.
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	var rt http.RoundTripper = c.base
	if opts.Transport != nil {
		rt = opts.Transport(rt)
	}
	// Outermost: a client span per request (no trace headers to sellers,
	// no request or response headers recorded, url.full without query).
	rt = telemetry.Transport(rt)
	c.http = &http.Client{
		Transport: rt,
		Timeout:   opts.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return c
}

// localAddrs returns the host's interface addresses. An error leaves the
// list empty: IsBlocked still covers loopback and private ranges.
func localAddrs() []netip.Addr {
	addrs, err := interfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if addr, ok := netip.AddrFromSlice(ip); ok {
			out = append(out, addr.Unmap())
		}
	}
	return out
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// CheckURL parses and validates a destination URL.
func (c *Client) CheckURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrURLNotAllowed, err)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && c.opts.AllowHTTP:
	default:
		return nil, fmt.Errorf("%w: scheme %q (only https)", ErrURLNotAllowed, u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: missing host", ErrURLNotAllowed)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: userinfo in url", ErrURLNotAllowed)
	}
	if u.Opaque != "" {
		return nil, fmt.Errorf("%w: opaque url", ErrURLNotAllowed)
	}
	port := uint64(443)
	if u.Scheme == "http" {
		port = 80
	}
	if p := u.Port(); p != "" {
		if port, err = strconv.ParseUint(p, 10, 16); err != nil {
			return nil, fmt.Errorf("%w: port %q", ErrURLNotAllowed, p)
		}
	}
	if !c.portAllowed(uint16(port)) {
		return nil, fmt.Errorf("%w: port %d (allowed: %v)", ErrURLNotAllowed, port, c.opts.Ports)
	}
	return u, nil
}

func (c *Client) portAllowed(port uint16) bool {
	return c.opts.AllowAnyPort || slices.Contains(c.opts.Ports, port)
}

// Do sends req and reads the whole response, up to MaxResponseBytes.
func (c *Client) Do(req *http.Request) (*Response, error) {
	if _, err := c.CheckURL(req.URL.String()); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.opts.MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("egress: read body: %w", err)
	}
	if int64(len(body)) > c.opts.MaxResponseBytes {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, c.opts.MaxResponseBytes)
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

// NewRequest builds an outbound request after checking the URL.
func (c *Client) NewRequest(ctx context.Context, method, rawURL string, body []byte) (*http.Request, error) {
	u, err := c.CheckURL(rawURL)
	if err != nil {
		return nil, err
	}
	var r io.Reader
	if len(body) > 0 {
		r = bytes.NewReader(body)
	}
	return http.NewRequestWithContext(ctx, method, u.String(), r)
}

// control runs after name resolution, right before connect(2), for every
// address the dialer tries.
func (c *Client) control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: unparseable address %q", ErrAddressBlocked, address)
	}
	if !c.portAllowed(ap.Port()) {
		return fmt.Errorf("%w: port %d", ErrAddressBlocked, ap.Port())
	}
	ip := ap.Addr().Unmap()
	for _, p := range c.opts.AllowPrefixes {
		if p.Contains(ip) {
			return nil
		}
	}
	if IsBlocked(ip) || slices.Contains(c.local, ip) {
		return &BlockedError{Addr: ip}
	}
	return nil
}

// blockedPrefixes are special-purpose ranges (IANA IPv4/IPv6 special-purpose
// registries) that must never be reached from the gateway, on top of what
// netip's Is* predicates cover.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // shared address space (CGNAT)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, incl. 255.255.255.255
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64: may embed a private IPv4
	netip.MustParsePrefix("64:ff9b:1::/48"),  // local-use NAT64
	netip.MustParsePrefix("100::/64"),        // discard-only
	netip.MustParsePrefix("2001::/23"),       // IETF protocol assignments (incl. Teredo)
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("2002::/16"),       // 6to4: may embed a private IPv4
	netip.MustParsePrefix("3fff::/20"),       // documentation (RFC 9637)
	netip.MustParsePrefix("5f00::/16"),       // SRv6 SIDs
	netip.MustParsePrefix("::/96"),           // deprecated IPv4-compatible
}

// globalUnicast6 is the only IPv6 range the gateway may reach. Everything
// else (site-local fec0::/10, SIIT ::ffff:0:0:0/96, unique local, NAT64,
// discard, ...) is special-purpose.
var globalUnicast6 = netip.MustParsePrefix("2000::/3")

// IsBlocked reports whether the gateway refuses to connect to ip.
func IsBlocked(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() ||
		ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return true
	}
	if ip.Is6() && !globalUnicast6.Contains(ip) {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
