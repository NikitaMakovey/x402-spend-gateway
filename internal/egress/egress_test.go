package egress

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsBlocked(t *testing.T) {
	for _, tt := range []struct {
		ip      string
		blocked bool
	}{
		{"169.254.169.254", true}, // cloud metadata
		{"127.0.0.1", true},
		{"127.1.2.3", true},
		{"::1", true},
		{"::ffff:127.0.0.1", true}, // IPv4-mapped loopback
		{"::ffff:169.254.169.254", true},
		{"::ffff:10.0.0.1", true},
		{"10.0.0.1", true},
		{"172.16.5.4", true},
		{"192.168.1.1", true},
		{"fc00::1", true}, // unique local
		{"fd12:3456::1", true},
		{"fe80::1", true}, // link-local
		{"0.0.0.0", true},
		{"::", true},
		{"224.0.0.1", true}, // multicast
		{"ff02::1", true},
		{"100.64.0.1", true}, // CGNAT
		{"255.255.255.255", true},
		{"198.18.0.1", true},
		{"64:ff9b::a00:1", true},     // NAT64 of 10.0.0.1
		{"2002:a00:1::1", true},      // 6to4 of 10.0.0.1
		{"::127.0.0.1", true},        // IPv4-compatible
		{"2001:db8::1", true},        // documentation
		{"3fff::1", true},            // documentation (RFC 9637)
		{"5f00::1", true},            // SRv6 SIDs
		{"fec0::1", true},            // deprecated site-local
		{"::ffff:0:7f00:1", true},    // SIIT IPv4-translated 127.0.0.1
		{"::ffff:0:a9fe:a9fe", true}, // SIIT 169.254.169.254
		{"4000::1", true},            // outside global unicast 2000::/3
		{"8.8.8.8", false},           // public
		{"1.1.1.1", false},           // public
		{"2606:4700::1111", false},   // public IPv6
		{"::ffff:8.8.8.8", false},    // mapped public
	} {
		if got := IsBlocked(netip.MustParseAddr(tt.ip)); got != tt.blocked {
			t.Errorf("IsBlocked(%s) = %v, want %v", tt.ip, got, tt.blocked)
		}
	}
}

func TestCheckURL(t *testing.T) {
	strict := New(Options{})
	for _, tt := range []struct {
		url string
		ok  bool
	}{
		{"https://seller.example/paid", true},
		{"https://seller.example:443/paid?x=1", true},
		{"https://seller.example:8443/paid", false}, // port not allowed
		{"https://1.1.1.1:53/", false},              // port scanning / other services
		{"https://seller.example:22/", false},
		{"https://seller.example:99999/", false},
		{"http://seller.example/paid", false},
		{"ftp://seller.example/file", false},
		{"file:///etc/passwd", false},
		{"gopher://127.0.0.1:6379/_", false},
		{"https://user:pass@seller.example/", false},
		{"https:///no-host", false},
		{"https:opaque", false},
		{"//seller.example/x", false},
		{"seller.example/x", false},
		{"", false},
	} {
		_, err := strict.CheckURL(tt.url)
		if (err == nil) != tt.ok {
			t.Errorf("CheckURL(%q) err = %v, want ok=%v", tt.url, err, tt.ok)
		}
		if err != nil && !errors.Is(err, ErrURLNotAllowed) {
			t.Errorf("CheckURL(%q) err = %v, want ErrURLNotAllowed", tt.url, err)
		}
	}
	if _, err := New(Options{AllowHTTP: true, Ports: []uint16{80}}).CheckURL("http://seller.example/"); err != nil {
		t.Fatalf("AllowHTTP: %v", err)
	}
	if _, err := New(Options{Ports: []uint16{443, 8443}}).CheckURL("https://seller.example:8443/"); err != nil {
		t.Fatalf("configured port: %v", err)
	}
}

// The port is checked again at connect time, so a request that bypasses
// CheckURL still cannot reach another port.
func TestPortCheckedAtDial(t *testing.T) {
	c := New(Options{})
	if err := c.control("tcp", "1.1.1.1:53", nil); !errors.Is(err, ErrAddressBlocked) {
		t.Fatalf("dial 1.1.1.1:53: %v, want blocked", err)
	}
	if err := c.control("tcp", "1.1.1.1:443", nil); err != nil {
		t.Fatalf("dial 1.1.1.1:443: %v", err)
	}
}

// The gateway host's own addresses are blocked even when they are public:
// services bound to 0.0.0.0 (database, admin API) would answer on them.
func TestOwnInterfaceAddressesBlocked(t *testing.T) {
	orig := interfaceAddrs
	t.Cleanup(func() { interfaceAddrs = orig })
	interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("203.0.113.0").To4(), Mask: net.CIDRMask(24, 32)}, // documentation, blocked anyway
			&net.IPNet{IP: net.ParseIP("8.8.4.4"), Mask: net.CIDRMask(32, 32)},
			&net.IPAddr{IP: net.ParseIP("2606:4700::6810:1")},
		}, nil
	}
	c := New(Options{})
	for _, addr := range []string{"8.8.4.4:443", "[2606:4700::6810:1]:443", "[::ffff:8.8.4.4]:443"} {
		var be *BlockedError
		if err := c.control("tcp", addr, nil); !errors.As(err, &be) {
			t.Errorf("dial %s: %v, want blocked", addr, err)
		}
	}
	if err := c.control("tcp", "8.8.8.8:443", nil); err != nil {
		t.Fatalf("dial 8.8.8.8: %v", err)
	}
}

// The guard runs at connect time, so it blocks literal IPs and names that
// resolve to blocked addresses (localhost) alike, even with http allowed.
func TestBlockedDestinations(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]

	c := New(Options{AllowHTTP: true, AllowAnyPort: true, DialTimeout: time.Second})
	for _, u := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:" + port + "/",
		"http://localhost:" + port + "/",
		"http://[::1]:" + port + "/",
		"http://[::ffff:127.0.0.1]:" + port + "/",
		"http://10.0.0.1/",
		"http://192.168.0.1/",
		"http://0.0.0.0:" + port + "/",
	} {
		t.Run(u, func(t *testing.T) {
			req, err := c.NewRequest(t.Context(), http.MethodGet, u, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Do(req)
			var be *BlockedError
			if !errors.Is(err, ErrAddressBlocked) || !errors.As(err, &be) {
				t.Fatalf("err = %v, want a blocked address", err)
			}
		})
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("loopback server was reached %d times", n)
	}
}

// Redirects are returned, never followed: a public server cannot bounce the
// gateway to an internal one.
func TestRedirectNotFollowed(t *testing.T) {
	var internalHits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { internalHits.Add(1) }))
	t.Cleanup(internal.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/secret", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	c := New(testOptions())
	req, err := c.NewRequest(t.Context(), http.MethodGet, redirector.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusFound || resp.Header.Get("Location") != internal.URL+"/secret" {
		t.Fatalf("status = %d, location = %q", resp.Status, resp.Header.Get("Location"))
	}
	if n := internalHits.Load(); n != 0 {
		t.Fatalf("redirect target was reached %d times", n)
	}
}

func TestResponseSizeCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 2048)))
	}))
	t.Cleanup(srv.Close)

	opts := testOptions()
	opts.MaxResponseBytes = 1024
	c := New(opts)
	req, _ := c.NewRequest(t.Context(), http.MethodGet, srv.URL, nil)
	if _, err := c.Do(req); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}

	opts.MaxResponseBytes = 2048
	c = New(opts)
	req, _ = c.NewRequest(t.Context(), http.MethodGet, srv.URL, nil)
	if resp, err := c.Do(req); err != nil || len(resp.Body) != 2048 {
		t.Fatalf("at the cap: %v", err)
	}
}

func TestTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })

	opts := testOptions()
	opts.Timeout = 200 * time.Millisecond
	c := New(opts)
	req, _ := c.NewRequest(t.Context(), http.MethodGet, srv.URL, nil)
	start := time.Now()
	if _, err := c.Do(req); err == nil {
		t.Fatal("expected a timeout")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
}

// The environment's proxy settings are ignored: the guard must see the real
// destination.
func TestIgnoresProxyEnvironment(t *testing.T) {
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxyHits.Add(1) }))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)

	c := New(Options{AllowHTTP: true, AllowAnyPort: true, DialTimeout: time.Second})
	req, err := c.NewRequest(t.Context(), http.MethodGet, "http://169.254.169.254/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(req); !errors.Is(err, ErrAddressBlocked) {
		t.Fatalf("err = %v, want blocked", err)
	}
	if proxyHits.Load() != 0 {
		t.Fatal("request went through the environment proxy")
	}
}

// http.ProxyFromEnvironment caches the environment on first use, so the test
// above could pass with a proxy function configured. Check the transport
// requests actually go through: the innermost round-tripper of the client's
// chain (under the tracing wrapper and the test hook) is the guarded
// transport, and it has no proxy function.
func TestTransportHasNoProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	var (
		inner http.RoundTripper
		trips atomic.Int32
	)
	opts := testOptions()
	opts.Transport = func(rt http.RoundTripper) http.RoundTripper {
		inner = rt
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			trips.Add(1)
			return rt.RoundTrip(r)
		})
	}
	c := New(opts)
	req, err := c.NewRequest(t.Context(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(req); err != nil {
		t.Fatal(err)
	}
	if trips.Load() != 1 {
		t.Fatalf("the request did not go through the wrapped chain (%d round trips)", trips.Load())
	}
	tr, ok := inner.(*http.Transport)
	if !ok || tr != c.base {
		t.Fatalf("the chain ends at %T, not at the guarded transport", inner)
	}
	if tr.Proxy != nil {
		t.Fatal("egress transport has a Proxy function")
	}
	if tr.DialContext == nil {
		t.Fatal("egress transport dials without the guard")
	}
	// Without a hook the guarded transport is the only one under tracing.
	if New(Options{}).base.Proxy != nil {
		t.Fatal("egress transport has a Proxy function")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testOptions() Options {
	return Options{
		AllowHTTP:     true,
		AllowAnyPort:  true,
		AllowPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
	}
}
