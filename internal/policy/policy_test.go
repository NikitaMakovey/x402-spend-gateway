package policy_test

import (
	"encoding/json"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
)

const (
	network = "eip155:80002"
	usdc    = "0x41e94eb019c0762f9bfcf9fb1e58725bfb0e7582"
	other   = "0x3c499c542cef5e3811e1192ce70d8cc03d5c3359"
	payA    = "0x00000000000000000000000000000000000000a1"
	payB    = "0x00000000000000000000000000000000000000b2"
	payC    = "0x00000000000000000000000000000000000000c3"
)

const rulesJSON = `{
  "per_payment_max": "50000",
  "daily_max": "100000",
  "max_window_s": 60,
  "mandate_threshold": "20000",
  "allowed_assets": [{"network": "eip155:80002", "asset": "0x41E94EB019C0762F9BFCF9FB1E58725BFB0E7582"}],
  "origins": [
    {"origin": "HTTPS://API.Seller.Example:443", "pay_to": ["0x00000000000000000000000000000000000000A1", "0x00000000000000000000000000000000000000b2"],
     "daily_max": "60000", "url_prefixes": ["/v1/"]},
    {"origin": "https://open.example", "pay_to": ["0x00000000000000000000000000000000000000c3"]},
    {"origin": "http://plain.example", "pay_to": ["0x00000000000000000000000000000000000000c3"]},
    {"origin": "https://prefix.example", "pay_to": ["0x00000000000000000000000000000000000000c3"], "url_prefixes": ["/v1"]}
  ]
}`

func mustRules(t *testing.T) policy.Rules {
	t.Helper()
	r, err := policy.Parse([]byte(rulesJSON))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestParseNormalizes(t *testing.T) {
	r := mustRules(t)
	if r.Origins[0].Origin != "https://api.seller.example" {
		t.Fatalf("origin = %s", r.Origins[0].Origin)
	}
	if r.Origins[0].PayTo[0] != payA || r.AllowedAssets[0].Asset != usdc {
		t.Fatalf("addresses not lower-cased: %+v %+v", r.Origins[0].PayTo, r.AllowedAssets)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate(Parse(x)) = %v", err)
	}
	// Round trip: the stored form parses to the same rules.
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := policy.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	raw2, _ := json.Marshal(r2)
	if string(raw) != string(raw2) {
		t.Fatalf("round trip differs:\n%s\n%s", raw, raw2)
	}
	if !strings.Contains(string(raw), `"per_payment_max":"50000"`) {
		t.Fatalf("amounts must be strings: %s", raw)
	}
}

func TestParseRejects(t *testing.T) {
	base := `"per_payment_max":"1","daily_max":"10","origins":[]`
	for name, body := range map[string]string{
		"unknown field (typo)":       `{` + base + `,"dialy_max":"5"}`,
		"missing per_payment_max":    `{"daily_max":"10","origins":[]}`,
		"missing daily_max":          `{"per_payment_max":"1","origins":[]}`,
		"zero daily_max":             `{"per_payment_max":"1","daily_max":"0","origins":[]}`,
		"number amount":              `{"per_payment_max":1,"daily_max":"10","origins":[]}`,
		"negative amount":            `{"per_payment_max":"-1","daily_max":"10","origins":[]}`,
		"leading zero":               `{"per_payment_max":"01","daily_max":"10","origins":[]}`,
		"fraction":                   `{"per_payment_max":"1.5","daily_max":"10","origins":[]}`,
		"above uint256":              `{"per_payment_max":"1","daily_max":"` + strings.Repeat("9", 80) + `","origins":[]}`,
		"window too short":           `{` + base + `,"max_window_s":5}`,
		"window too long":            `{` + base + `,"max_window_s":100000}`,
		"bad network":                `{` + base + `,"allowed_assets":[{"network":"polygon","asset":"` + usdc + `"}]}`,
		"bad asset":                  `{` + base + `,"allowed_assets":[{"network":"eip155:1","asset":"0x12"}]}`,
		"duplicate asset":            `{` + base + `,"allowed_assets":[{"network":"eip155:1","asset":"` + usdc + `"},{"network":"eip155:1","asset":"` + strings.ToUpper(usdc[2:]) + `"}]}`,
		"origin with path":           `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example/x","pay_to":["` + payA + `"]}]}`,
		"origin with query":          `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example?x=1","pay_to":["` + payA + `"]}]}`,
		"origin with userinfo":       `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://u:p@a.example","pay_to":["` + payA + `"]}]}`,
		"origin ftp":                 `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"ftp://a.example","pay_to":["` + payA + `"]}]}`,
		"duplicate origin":           `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"]},{"origin":"https://A.example:443","pay_to":["` + payA + `"]}]}`,
		"origin without pay_to":      `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":[]}]}`,
		"zero pay_to":                `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["0x0000000000000000000000000000000000000000"]}]}`,
		"duplicate pay_to":           `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `","` + strings.ToUpper(payA[2:]) + `"]}]}`,
		"zero origin daily_max":      `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"],"daily_max":"0"}]}`,
		"prefix without slash":       `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"],"url_prefixes":["v1/"]}]}`,
		"prefix with dot segment":    `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"],"url_prefixes":["/v1/../"]}]}`,
		"prefix with query":          `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"],"url_prefixes":["/v1?x"]}]}`,
		"trailing data":              `{` + base + `} {}`,
		"not an object":              `[]`,
		"null mandate threshold str": `{` + base + `,"mandate_threshold":""}`,
		// encoding/json would match these case-insensitively, the last
		// duplicate winning: a reviewer reading "daily_max":"1" would not
		// see the limit that is stored.
		"duplicate key":             `{"per_payment_max":"100","daily_max":"1","daily_max":"999999999","origins":[]}`,
		"key differing in case":     `{"per_payment_max":"100","daily_max":"1","DAILY_MAX":"999999999","origins":[]}`,
		"only case-variant keys":    `{"PER_PAYMENT_MAX":"100","Daily_Max":"1","origins":[]}`,
		"nested key in other case":  `{"per_payment_max":"1","daily_max":"10","origins":[{"Origin":"https://a.example","pay_to":["` + payA + `"]}]}`,
		"nested duplicate key":      `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"],"daily_max":"1","daily_max":"9"}]}`,
		"origin with empty query":   `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example?","pay_to":["` + payA + `"]}]}`,
		"origin with port 0":        `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example:0","pay_to":["` + payA + `"]}]}`,
		"origin with bad port":      `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example:99999","pay_to":["` + payA + `"]}]}`,
		"origin with invalid host":  `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a_b..example","pay_to":["` + payA + `"]}]}`,
		"duplicate by trailing dot": `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"]},{"origin":"https://a.example.","pay_to":["` + payA + `"]}]}`,
		"duplicate by padded port":  `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"]},{"origin":"https://a.example:0443","pay_to":["` + payA + `"]}]}`,
		"duplicate by punycode":     `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://bücher.example","pay_to":["` + payA + `"]},{"origin":"https://xn--bcher-kva.example","pay_to":["` + payA + `"]}]}`,
		"prefix with backslash":     `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"],"url_prefixes":["/v1\\x"]}]}`,
		"prefix with semicolon":     `{"per_payment_max":"1","daily_max":"10","origins":[{"origin":"https://a.example","pay_to":["` + payA + `"],"url_prefixes":["/v1;x"]}]}`,
	} {
		if _, err := policy.Parse([]byte(body)); err == nil {
			t.Errorf("%s: Parse accepted %s", name, body)
		}
	}
}

func TestValidateRequiresNormalized(t *testing.T) {
	r := mustRules(t)
	r.Origins[0].Origin = "HTTPS://API.SELLER.EXAMPLE"
	if err := r.Validate(); err == nil {
		t.Fatal("Validate accepted a non-normalized origin")
	}
}

func payment(rawURL, resource, payTo string, amount int64) policy.Payment {
	u, err := url.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	return policy.Payment{
		URL: u, ResourceURL: resource, Network: network, Asset: common.HexToAddress(usdc),
		PayTo: common.HexToAddress(payTo), Amount: big.NewInt(amount), Window: 120 * time.Second,
	}
}

func usage(daySpent, dayHeld, originSpent, originHeld int64) policy.Usage {
	return policy.Usage{
		DaySpent: big.NewInt(daySpent), DayHeld: big.NewInt(dayHeld),
		OriginSpent: big.NewInt(originSpent), OriginHeld: big.NewInt(originHeld),
	}
}

func TestEvaluate(t *testing.T) {
	r := mustRules(t)
	const (
		paid = "https://api.seller.example/v1/report"
		open = "https://open.example/anything?q=1"
	)
	type tc struct {
		name    string
		p       policy.Payment
		u       policy.Usage
		outcome policy.Outcome
		reason  policy.Reason
	}
	withAsset := func(p policy.Payment, net, asset string) policy.Payment {
		p.Network, p.Asset = net, common.HexToAddress(asset)
		return p
	}
	cases := []tc{
		{"allow under every limit", payment(paid, paid, payA, 10000), usage(0, 0, 0, 0), policy.Allow, ""},
		{"allow second pinned payTo", payment(paid, paid, payB, 10000), usage(0, 0, 0, 0), policy.Allow, ""},
		{"allow other origin, any path, query ignored", payment(open, "https://open.example/anything", payC, 10000), usage(0, 0, 0, 0), policy.Allow, ""},
		{"amount equal to per-payment max is not denied (needs mandate)", payment(paid, paid, payA, 50000), usage(0, 0, 0, 0), policy.NeedsMandate, policy.ReasonMandateThreshold},
		{"threshold is exclusive", payment(paid, paid, payA, 20000), usage(0, 0, 0, 0), policy.Allow, ""},
		{"above threshold", payment(paid, paid, payA, 20001), usage(0, 0, 0, 0), policy.NeedsMandate, policy.ReasonMandateThreshold},

		{"asset not allowed", withAsset(payment(paid, paid, payA, 1), network, other), usage(0, 0, 0, 0), policy.Deny, policy.ReasonAssetNotAllowed},
		{"network not allowed", withAsset(payment(paid, paid, payA, 1), "eip155:137", usdc), usage(0, 0, 0, 0), policy.Deny, policy.ReasonAssetNotAllowed},
		{"origin not allowed", payment("https://evil.example/v1/x", "https://evil.example/v1/x", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonOriginNotAllowed},
		{"origin differs by port", payment("https://api.seller.example:8443/v1/x", "https://api.seller.example:8443/v1/x", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonOriginNotAllowed},
		{"origin differs by scheme", payment("http://api.seller.example/v1/x", "http://api.seller.example/v1/x", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonOriginNotAllowed},
		{"subdomain is another origin", payment("https://x.api.seller.example/v1/x", "https://x.api.seller.example/v1/x", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonOriginNotAllowed},
		{"resource url missing", payment(paid, "", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonResourceURLMissing},
		{"resource url on another host", payment(paid, "https://other.example/v1/report", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonResourceURLMismatch},
		{"resource url other path", payment(paid, "https://api.seller.example/v1/other", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonResourceURLMismatch},
		{"resource url other port", payment(paid, "https://api.seller.example:8443/v1/report", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonResourceURLMismatch},
		{"resource url garbage", payment(paid, "::not a url", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonResourceURLMismatch},
		{"resource url http behind TLS proxy", payment(paid, "http://api.seller.example/v1/report", payA, 1), usage(0, 0, 0, 0), policy.Allow, ""},
		{"resource url https for http request", payment("http://plain.example/a", "https://plain.example/a", payC, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonResourceURLMismatch},
		{"resource url http for http request", payment("http://plain.example/a", "http://plain.example/a", payC, 1), usage(0, 0, 0, 0), policy.Allow, ""},
		{"trailing dot and padded port are the same origin", payment("https://API.seller.example.:0443/v1/report", paid, payA, 1), usage(0, 0, 0, 0), policy.Allow, ""},
		{"resource url default port spelled out", payment(paid, "https://API.seller.example:443/v1/report?x=1", payA, 1), usage(0, 0, 0, 0), policy.Allow, ""},
		{"path outside prefixes", payment("https://api.seller.example/admin", "https://api.seller.example/admin", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonURLNotAllowed},
		{"prefix escape with dot segments", payment("https://api.seller.example/v1/../admin", "https://api.seller.example/v1/../admin", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonURLNotAllowed},
		{"prefix escape with encoded dots", payment("https://api.seller.example/v1/%2e%2e/admin", "https://api.seller.example/v1/%2e%2e/admin", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonURLNotAllowed},
		{"prefix escape with an encoded backslash", payment("https://api.seller.example/v1/..%5Cadmin", "https://api.seller.example/v1/..%5Cadmin", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonURLNotAllowed},
		{"prefix escape with a path parameter", payment("https://api.seller.example/v1/..;/admin", "https://api.seller.example/v1/..;/admin", payA, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonURLNotAllowed},
		{"prefix without slash: exact path", payment("https://prefix.example/v1", "https://prefix.example/v1", payC, 1), usage(0, 0, 0, 0), policy.Allow, ""},
		{"prefix without slash: below it", payment("https://prefix.example/v1/x", "https://prefix.example/v1/x", payC, 1), usage(0, 0, 0, 0), policy.Allow, ""},
		{"prefix is segment-aware", payment("https://prefix.example/v1evil/x", "https://prefix.example/v1evil/x", payC, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonURLNotAllowed},
		{"prefix is segment-aware (dash)", payment("https://prefix.example/v1-admin", "https://prefix.example/v1-admin", payC, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonURLNotAllowed},
		{"payTo not pinned (rotation)", payment(paid, paid, payC, 1), usage(0, 0, 0, 0), policy.Deny, policy.ReasonPayToNotAllowed},
		{"above per-payment max", payment(paid, paid, payA, 50001), usage(0, 0, 0, 0), policy.Deny, policy.ReasonPerPaymentLimit},
		{"daily limit reached exactly", payment(open, "https://open.example/anything", payC, 10000), usage(60000, 30000, 0, 0), policy.Allow, ""},
		{"daily limit counts held", payment(open, "https://open.example/anything", payC, 10001), usage(60000, 30000, 0, 0), policy.Deny, policy.ReasonDailyLimit},
		{"daily limit counts spent", payment(open, "https://open.example/anything", payC, 1), usage(100000, 0, 0, 0), policy.Deny, policy.ReasonDailyLimit},
		{"origin limit reached exactly", payment(paid, paid, payB, 10000), usage(50000, 0, 30000, 20000), policy.Allow, ""},
		{"origin limit across payTo", payment(paid, paid, payB, 10001), usage(50000, 0, 30000, 20000), policy.Deny, policy.ReasonOriginDailyLimit},
		{"daily limit checked before threshold", payment(paid, paid, payA, 30000), usage(90000, 0, 0, 0), policy.Deny, policy.ReasonDailyLimit},
		{"origin limit checked before threshold", payment(paid, paid, payA, 30000), usage(0, 0, 40000, 0), policy.Deny, policy.ReasonOriginDailyLimit},
		{"zero amount", payment(paid, paid, payA, 0), usage(0, 0, 0, 0), policy.Deny, policy.ReasonInvalidPayment},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := policy.Evaluate(r, c.p, c.u)
			if d.Outcome != c.outcome || d.Reason != c.reason {
				t.Fatalf("Evaluate = %s/%s (%s), want %s/%s", d.Outcome, d.Reason, d.Detail, c.outcome, c.reason)
			}
			if d.Outcome != policy.Deny && d.Window != 60*time.Second {
				t.Fatalf("window = %s, want the policy's 60s cap", d.Window)
			}
			if d.Outcome == policy.Deny && d.Detail == "" {
				t.Fatal("deny without detail")
			}
		})
	}
}

func TestEvaluateDefaults(t *testing.T) {
	// No allowed_assets: any (gateway-allowlisted) asset. No max_window_s:
	// the seller's (gateway-capped) window. No threshold: never a mandate.
	r, err := policy.Parse([]byte(`{"per_payment_max":"100","daily_max":"1000",
		"origins":[{"origin":"https://a.example","pay_to":["` + payA + `"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := payment("https://a.example/x", "https://a.example/x", payA, 100)
	p.Asset = common.HexToAddress(other)
	d := policy.Evaluate(r, p, policy.Usage{})
	if d.Outcome != policy.Allow || d.Window != 120*time.Second {
		t.Fatalf("Evaluate = %+v", d)
	}
	// "0" threshold: every payment needs a mandate.
	zero := policy.AmountOf(0)
	r.MandateThreshold = &zero
	if d := policy.Evaluate(r, p, policy.Usage{}); d.Outcome != policy.NeedsMandate {
		t.Fatalf("threshold 0: %+v", d)
	}
	// An empty origin list allows nothing.
	r.Origins = nil
	if d := policy.Evaluate(r, p, policy.Usage{}); d.Reason != policy.ReasonOriginNotAllowed {
		t.Fatalf("no origins: %+v", d)
	}
}

func TestResourceMatches(t *testing.T) {
	for _, c := range []struct {
		requested, claimed string
		want               bool
	}{
		{"https://a.example/x", "https://a.example/x", true},
		{"https://a.example/x?q=1", "https://a.example/x", true},
		{"https://a.example", "https://a.example/", true},
		{"https://a.example/x", "https://a.example/x/", false},
		{"https://a.example/x", "https://a.example/X", false},
		{"https://a.example/x", "http://a.example/x", true},
		{"http://a.example/x", "https://a.example/x", false},
		{"http://127.0.0.1:4021/paid", "http://127.0.0.1:4021/paid", true},
		{"http://127.0.0.1:4021/paid", "http://127.0.0.1:4022/paid", false},
		{"https://a.example/x", "/x", false},
		{"https://a.example/x", "https://user@a.example/x", false},
		{"https://a.example/x", "https://A.example.:0443/x", true},
		{"https://bücher.example/x", "https://xn--bcher-kva.example/x", true},
	} {
		u, _ := url.Parse(c.requested)
		if got := policy.ResourceMatches(u, c.claimed); got != c.want {
			t.Errorf("ResourceMatches(%s, %s) = %v", c.requested, c.claimed, got)
		}
	}
}

func TestOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Seller.Example/paid?x=1":  "https://seller.example",
		"https://seller.example:443/paid":  "https://seller.example",
		"https://seller.example:8443/paid": "https://seller.example:8443",
		"http://127.0.0.1:4021/paid":       "http://127.0.0.1:4021",
		"http://seller.example:80/":        "http://seller.example",
		"https://[2606:4700::1111]/x":      "https://[2606:4700::1111]",
		"https://[2606:4700::1111]:8443/x": "https://[2606:4700::1111]:8443",
		// One server, one counterparty: the spellings the client dials
		// alike are the same origin.
		"https://seller.example./x":      "https://seller.example",
		"https://seller.example:0443/x":  "https://seller.example",
		"https://seller.example:08443/x": "https://seller.example:8443",
		"https://BÜCHER.example/x":       "https://xn--bcher-kva.example",
		"https://xn--bcher-kva.example/": "https://xn--bcher-kva.example",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := policy.Origin(u); got != want {
			t.Errorf("Origin(%s) = %s, want %s", raw, got, want)
		}
	}
}

func TestNormalizeOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"HTTPS://Seller.Example:443/": "https://seller.example",
		"https://seller.example.":     "https://seller.example",
		"https://seller.example:0443": "https://seller.example",
		"https://bücher.example":      "https://xn--bcher-kva.example",
		"https://[2606:4700::1111]":   "https://[2606:4700::1111]",
	} {
		if got, err := policy.NormalizeOrigin(in); err != nil || got != want {
			t.Errorf("NormalizeOrigin(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
