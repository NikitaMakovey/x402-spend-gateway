// Package policy is the agent spend policy: versioned JSON rules per agent and
// a pure evaluation function.
//
// Rules (every amount is a decimal string in the token's atomic units, e.g.
// "10000" = 0.01 USDC; the gateway pays only allowlisted 6-decimal USD
// stablecoins, so the units of all allowed assets are comparable):
//
//	{
//	  "per_payment_max":   "50000",            // a single payment
//	  "daily_max":         "1000000",          // spent + held per UTC day
//	  "max_window_s":      120,                // optional: caps validBefore - now
//	  "mandate_threshold": "20000",            // optional: above it a human approves
//	  "allowed_assets": [{"network": "eip155:80002", "asset": "0x41e9..."}],
//	  "origins": [{
//	    "origin":       "https://api.seller.example",
//	    "pay_to":       ["0xSellerTreasury..."],
//	    "daily_max":    "300000",              // optional, per origin
//	    "url_prefixes": ["/v1/"]               // optional path allowlist
//	  }]
//	}
//
// The counterparty is the origin (scheme://host[:port]) of the URL the agent
// asked for, never the payTo address a seller names: a seller rotating payTo
// stays the same counterparty with the same daily limit, and a payTo that is
// not pinned for that origin is refused (review defect 4). The seller's
// resource.url must name the URL that was actually requested.
//
// Evaluate is a pure function of the rules, the payment and the current usage.
// It returns Allow, Deny with a reason code, or NeedsMandate (every rule but
// the mandate threshold passed). The caller reads the usage under the budget
// row locks (internal/budgets), so evaluation and the hold are one atomic step.
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/net/idna"
)

// MaxUint256 is the largest amount a rule may name.
var MaxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// Window bounds for max_window_s: the floor leaves the facilitator room
// (requirements.DefaultMinTimeout), the ceiling is one day.
const (
	MinWindowSeconds = 10
	MaxWindowSeconds = 86400
)

// Amount is a non-negative integer amount in atomic units. In JSON it is a
// decimal string: numbers would lose precision in most JSON tooling.
type Amount struct{ v *big.Int }

// NewAmount wraps v (copied).
func NewAmount(v *big.Int) Amount { return Amount{v: new(big.Int).Set(v)} }

// AmountOf returns an Amount of n.
func AmountOf(n int64) Amount { return Amount{v: big.NewInt(n)} }

// Int returns a copy of the value (zero for the zero Amount).
func (a Amount) Int() *big.Int {
	if a.v == nil {
		return new(big.Int)
	}
	return new(big.Int).Set(a.v)
}

// String is the decimal value.
func (a Amount) String() string { return a.Int().String() }

// MarshalJSON encodes the amount as a decimal string.
func (a Amount) MarshalJSON() ([]byte, error) { return json.Marshal(a.String()) }

// UnmarshalJSON accepts a decimal string without sign, exponent or leading
// zeros, at most 2^256 - 1.
func (a *Amount) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New("amount must be a decimal string of atomic units")
	}
	v, err := ParseAmount(s)
	if err != nil {
		return err
	}
	a.v = v
	return nil
}

// ParseAmount parses a canonical non-negative decimal integer.
func ParseAmount(s string) (*big.Int, error) {
	if s == "" || (len(s) > 1 && s[0] == '0') || strings.TrimLeft(s, "0123456789") != "" {
		return nil, fmt.Errorf("amount %q is not a canonical decimal integer", s)
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok || v.Cmp(MaxUint256) > 0 {
		return nil, fmt.Errorf("amount %q is out of range", s)
	}
	return v, nil
}

// AssetRef is an allowed (network, token) pair.
type AssetRef struct {
	Network string `json:"network"`
	Asset   string `json:"asset"`
}

// OriginRule is a counterparty the agent may pay.
type OriginRule struct {
	// Origin is scheme://host[:port], normalized (lower case, default port
	// dropped).
	Origin string `json:"origin"`
	// PayTo pins the addresses this origin may be paid at.
	PayTo []string `json:"pay_to"`
	// DailyMax optionally caps spent + held at this origin per UTC day.
	DailyMax *Amount `json:"daily_max,omitempty"`
	// URLPrefixes optionally restricts the paths that may be paid for
	// ("/v1/" matches /v1/anything). Empty means any path of the origin.
	URLPrefixes []string `json:"url_prefixes,omitempty"`
}

// Rules is one version of an agent's policy.
type Rules struct {
	PerPaymentMax Amount `json:"per_payment_max"`
	DailyMax      Amount `json:"daily_max"`
	// MaxWindowS caps the authorization validity (validBefore - now). Zero
	// means the gateway's cap (MAX_TIMEOUT_SECONDS) only.
	MaxWindowS int `json:"max_window_s,omitempty"`
	// MandateThreshold: a payment above it needs a human-approved mandate.
	// Absent means never; "0" means every payment.
	MandateThreshold *Amount `json:"mandate_threshold,omitempty"`
	// AllowedAssets narrows the gateway allowlist. Empty means every asset
	// the gateway allowlists (which already pins the EIP-712 domains).
	AllowedAssets []AssetRef   `json:"allowed_assets,omitempty"`
	Origins       []OriginRule `json:"origins"`
	// BatchSettlement allows paying `batch-settlement` requirements through
	// payment channels (ADR-0007). Absent: denied (batch_settlement_disabled).
	BatchSettlement *BatchSettlementRules `json:"batch_settlement,omitempty"`
}

// Parse decodes and validates rules. Unknown fields are an error (a typo such
// as "dialy_max" must not silently drop a limit), and so are keys that differ
// from a field name only in case and keys given twice: encoding/json would
// accept "DAILY_MAX" and let the last of two "daily_max" win, so a reviewer
// reading the first one would not see the limit that is stored. The returned
// rules are normalized: origins, addresses and networks in canonical form.
func Parse(raw []byte) (Rules, error) {
	if err := checkKeys(raw, reflect.TypeFor[Rules]()); err != nil {
		return Rules{}, fmt.Errorf("policy: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r Rules
	if err := dec.Decode(&r); err != nil {
		return Rules{}, fmt.Errorf("policy: %w", err)
	}
	if dec.More() {
		return Rules{}, errors.New("policy: trailing data after the rules object")
	}
	if err := r.normalize(); err != nil {
		return Rules{}, err
	}
	return r, nil
}

// Validate checks the rules without changing them; the rules must already be
// in normalized form (as returned by Parse).
func (r Rules) Validate() error {
	c := r.clone()
	if err := c.normalize(); err != nil {
		return err
	}
	a, _ := json.Marshal(r)
	b, _ := json.Marshal(c)
	if !bytes.Equal(a, b) {
		return errors.New("policy: rules are not normalized (use Parse)")
	}
	return nil
}

func (r Rules) clone() Rules {
	raw, _ := json.Marshal(r)
	var c Rules
	_ = json.Unmarshal(raw, &c)
	return c
}

func (r *Rules) normalize() error {
	if r.PerPaymentMax.v == nil || r.PerPaymentMax.v.Sign() <= 0 {
		return errors.New("policy: per_payment_max is required and must be positive")
	}
	if r.DailyMax.v == nil || r.DailyMax.v.Sign() <= 0 {
		return errors.New("policy: daily_max is required and must be positive")
	}
	if r.MaxWindowS != 0 && (r.MaxWindowS < MinWindowSeconds || r.MaxWindowS > MaxWindowSeconds) {
		return fmt.Errorf("policy: max_window_s must be between %d and %d", MinWindowSeconds, MaxWindowSeconds)
	}
	if r.MandateThreshold != nil && r.MandateThreshold.v == nil {
		return errors.New("policy: mandate_threshold must be an amount")
	}
	seenAsset := map[AssetRef]bool{}
	for i, a := range r.AllowedAssets {
		if !validNetwork(a.Network) {
			return fmt.Errorf("policy: allowed_assets[%d].network %q is not a CAIP-2 id", i, a.Network)
		}
		if !common.IsHexAddress(a.Asset) || common.HexToAddress(a.Asset) == (common.Address{}) {
			return fmt.Errorf("policy: allowed_assets[%d].asset %q is not an address", i, a.Asset)
		}
		a.Asset = strings.ToLower(common.HexToAddress(a.Asset).Hex())
		if seenAsset[a] {
			return fmt.Errorf("policy: allowed_assets[%d] is a duplicate", i)
		}
		seenAsset[a] = true
		r.AllowedAssets[i] = a
	}
	if r.Origins == nil {
		r.Origins = []OriginRule{}
	}
	seenOrigin := map[string]bool{}
	for i := range r.Origins {
		o := &r.Origins[i]
		norm, err := NormalizeOrigin(o.Origin)
		if err != nil {
			return fmt.Errorf("policy: origins[%d]: %w", i, err)
		}
		if seenOrigin[norm] {
			return fmt.Errorf("policy: origins[%d]: %s is listed twice", i, norm)
		}
		seenOrigin[norm] = true
		o.Origin = norm
		if len(o.PayTo) == 0 {
			return fmt.Errorf("policy: origins[%d] (%s): pay_to must pin at least one address", i, norm)
		}
		seenPayTo := map[string]bool{}
		for j, p := range o.PayTo {
			if !common.IsHexAddress(p) || common.HexToAddress(p) == (common.Address{}) {
				return fmt.Errorf("policy: origins[%d].pay_to[%d] %q is not a non-zero address", i, j, p)
			}
			p = strings.ToLower(common.HexToAddress(p).Hex())
			if seenPayTo[p] {
				return fmt.Errorf("policy: origins[%d].pay_to[%d] is a duplicate", i, j)
			}
			seenPayTo[p] = true
			o.PayTo[j] = p
		}
		if o.DailyMax != nil && (o.DailyMax.v == nil || o.DailyMax.v.Sign() <= 0) {
			return fmt.Errorf("policy: origins[%d].daily_max must be positive", i)
		}
		for j, p := range o.URLPrefixes {
			if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "?#;\\%") || hasDotSegment(p) {
				return fmt.Errorf("policy: origins[%d].url_prefixes[%d] %q must be a decoded path starting with / (no query, fragment, ';', '\\', '%%' or dot segments)", i, j, p)
			}
		}
	}
	if b := r.BatchSettlement; b != nil {
		if err := b.normalize(); err != nil {
			return err
		}
	}
	return nil
}

func validNetwork(n string) bool {
	ns, ref, ok := strings.Cut(n, ":")
	return ok && ns != "" && ref != "" && !strings.ContainsAny(n, " /")
}

// NormalizeOrigin parses an origin ("https://Host:443") into its canonical
// form ("https://host"). Paths other than "/", queries (an empty "?" too),
// fragments, userinfo, invalid ports and hosts that are not valid DNS names
// or IP addresses are refused.
func NormalizeOrigin(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("origin %q: %w", s, err)
	}
	switch scheme := strings.ToLower(u.Scheme); {
	case scheme != "https" && scheme != "http":
		return "", fmt.Errorf("origin %q: scheme must be https or http", s)
	case u.Hostname() == "":
		return "", fmt.Errorf("origin %q: host is missing", s)
	case u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Opaque != "":
		return "", fmt.Errorf("origin %q: only scheme://host[:port] is allowed", s)
	}
	if _, err := canonicalHost(u.Hostname()); err != nil {
		return "", fmt.Errorf("origin %q: %w", s, err)
	}
	if _, ok := canonicalPort(u.Port()); !ok {
		return "", fmt.Errorf("origin %q: invalid port", s)
	}
	return Origin(u), nil
}

// Origin is the counterparty of a URL: scheme://host[:port] in the form the
// HTTP client dials, so that every spelling of one server is one
// counterparty: scheme and host lower case, a trailing dot dropped, an
// internationalized host in its ASCII (punycode) form, the port as a plain
// number ("0443" is 443), and the scheme's default port dropped. A host that
// cannot be converted keeps its lower-case spelling; it matches no policy
// origin (NormalizeOrigin refuses such hosts), so it is denied.
func Origin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	return scheme + "://" + hostPort(scheme, u.Hostname(), u.Port())
}

// hostPort is the canonical host[:port] of an authority for scheme, without
// the scheme's default port; IPv6 hosts are bracketed.
func hostPort(scheme, hostname, rawPort string) string {
	host, err := canonicalHost(hostname)
	if err != nil {
		host = strings.ToLower(hostname)
	}
	port, ok := canonicalPort(rawPort)
	if !ok {
		port = rawPort
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// canonicalHost lower-cases a host, drops one trailing dot and converts an
// internationalized name to ASCII (IDNA lookup profile, as the HTTP client
// does). IP literals are returned in their canonical text form.
func canonicalHost(h string) (string, error) {
	if ip := net.ParseIP(h); ip != nil {
		return ip.String(), nil
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return "", errors.New("host is empty")
	}
	a, err := idna.Lookup.ToASCII(h)
	if err != nil {
		return "", fmt.Errorf("host %q is not a valid DNS name: %w", h, err)
	}
	return strings.ToLower(a), nil
}

// canonicalPort renders a decimal port without leading zeros ("" stays "").
func canonicalPort(p string) (string, bool) {
	if p == "" {
		return "", true
	}
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil || n == 0 {
		return "", false
	}
	return strconv.FormatUint(n, 10), true
}

// Outcome of an evaluation.
type Outcome string

// Outcomes.
const (
	Allow        Outcome = "allow"
	Deny         Outcome = "deny"
	NeedsMandate Outcome = "needs_mandate"
)

// Reason is a machine-readable decision reason, returned to the agent.
type Reason string

// Reasons. ReasonNoPolicy and ReasonBackstop are decided by the caller.
// ReasonInvalidPayment: the payment has no URL or a non-positive amount.
const (
	ReasonNoPolicy            Reason = "no_policy"
	ReasonInvalidPayment      Reason = "invalid_payment"
	ReasonAssetNotAllowed     Reason = "asset_not_allowed"
	ReasonOriginNotAllowed    Reason = "origin_not_allowed"
	ReasonResourceURLMissing  Reason = "resource_url_missing"
	ReasonResourceURLMismatch Reason = "resource_url_mismatch"
	ReasonURLNotAllowed       Reason = "url_not_allowed"
	ReasonPayToNotAllowed     Reason = "pay_to_not_allowed"
	ReasonPerPaymentLimit     Reason = "per_payment_limit"
	ReasonDailyLimit          Reason = "daily_limit"
	ReasonOriginDailyLimit    Reason = "origin_daily_limit"
	ReasonMandateThreshold    Reason = "mandate_threshold"
	// ReasonBackstop is decided by the database (payments.Reserve): the hold
	// broke the active policy although the evaluation allowed it.
	ReasonBackstop Reason = "policy_backstop"
	// Batch-settlement reasons (BatchSettlementRules), decided by
	// payments.Reserve and the channel reservations.
	ReasonBatchDisabled      Reason = "batch_settlement_disabled"
	ReasonWithdrawDelay      Reason = "withdraw_delay_too_long"
	ReasonEscrowLimit        Reason = "escrow_limit"
	ReasonChannelLimit       Reason = "channel_limit"
	ReasonChannelUnderfunded Reason = "channel_underfunded"
)

// Payment is what the gateway is about to pay.
type Payment struct {
	// URL is the URL the agent asked the gateway to fetch (after egress
	// validation). Its origin is the counterparty.
	URL *url.URL
	// ResourceURL is resource.url from the seller's PAYMENT-REQUIRED.
	ResourceURL string
	Network     string
	Asset       common.Address
	PayTo       common.Address
	Amount      *big.Int
	// Window is the validity the seller asked for, already capped by the
	// gateway (requirements.Choice.Window).
	Window time.Duration
}

// Usage is the agent's usage in the current UTC day, read under the budget
// row locks. Nil fields count as zero.
type Usage struct {
	DaySpent, DayHeld       *big.Int
	OriginSpent, OriginHeld *big.Int
}

// Decision is the result of Evaluate.
type Decision struct {
	Outcome Outcome
	// Reason is the deny reason, or ReasonMandateThreshold for NeedsMandate.
	Reason Reason
	Detail string
	// Window is the authorization validity to use for Allow and
	// NeedsMandate: Payment.Window capped by max_window_s.
	Window time.Duration
}

func deny(reason Reason, format string, args ...any) Decision {
	return Decision{Outcome: Deny, Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// Evaluate decides a payment. Checks run in a fixed order, and the first
// failing rule is the reason: asset, origin, resource URL, URL prefix, payTo,
// per-payment limit, daily limit, origin daily limit, mandate threshold.
// NeedsMandate is returned only when every other rule passes, so a caller
// holding an approved mandate may treat it as Allow.
func Evaluate(r Rules, p Payment, u Usage) Decision {
	if p.URL == nil || p.Amount == nil || p.Amount.Sign() <= 0 {
		return deny(ReasonInvalidPayment, "the payment has no URL or a non-positive amount")
	}
	if !r.assetAllowed(p.Network, p.Asset) {
		return deny(ReasonAssetNotAllowed, "(%s, %s) is not in allowed_assets", p.Network, strings.ToLower(p.Asset.Hex()))
	}
	origin := Origin(p.URL)
	o := r.Origin(origin)
	if o == nil {
		return deny(ReasonOriginNotAllowed, "origin %s is not in the policy", origin)
	}
	if p.ResourceURL == "" {
		return deny(ReasonResourceURLMissing, "the seller's payment requirements name no resource URL")
	}
	if !ResourceMatches(p.URL, p.ResourceURL) {
		return deny(ReasonResourceURLMismatch, "the seller asks payment for %q, not for the requested URL", p.ResourceURL)
	}
	if !o.pathAllowed(p.URL) {
		return deny(ReasonURLNotAllowed, "path %q is not under the url_prefixes of %s", p.URL.EscapedPath(), origin)
	}
	if !o.payToAllowed(p.PayTo) {
		return deny(ReasonPayToNotAllowed, "payTo %s is not pinned for %s", strings.ToLower(p.PayTo.Hex()), origin)
	}
	if p.Amount.Cmp(r.PerPaymentMax.Int()) > 0 {
		return deny(ReasonPerPaymentLimit, "amount %s is above per_payment_max %s", p.Amount, r.PerPaymentMax)
	}
	day := sum(u.DaySpent, u.DayHeld, p.Amount)
	if day.Cmp(r.DailyMax.Int()) > 0 {
		return deny(ReasonDailyLimit, "spent %s + held %s + amount %s is above daily_max %s",
			orZero(u.DaySpent), orZero(u.DayHeld), p.Amount, r.DailyMax)
	}
	if o.DailyMax != nil {
		if at := sum(u.OriginSpent, u.OriginHeld, p.Amount); at.Cmp(o.DailyMax.Int()) > 0 {
			return deny(ReasonOriginDailyLimit, "spent %s + held %s + amount %s at %s is above its daily_max %s",
				orZero(u.OriginSpent), orZero(u.OriginHeld), p.Amount, origin, o.DailyMax)
		}
	}
	window := p.Window
	if r.MaxWindowS > 0 {
		window = min(window, time.Duration(r.MaxWindowS)*time.Second)
	}
	if r.MandateThreshold != nil && p.Amount.Cmp(r.MandateThreshold.Int()) > 0 {
		return Decision{Outcome: NeedsMandate, Reason: ReasonMandateThreshold, Window: window,
			Detail: fmt.Sprintf("amount %s is above mandate_threshold %s", p.Amount, r.MandateThreshold)}
	}
	return Decision{Outcome: Allow, Window: window}
}

// Origin returns the rule for a normalized origin, or nil.
func (r Rules) Origin(origin string) *OriginRule {
	for i := range r.Origins {
		if r.Origins[i].Origin == origin {
			return &r.Origins[i]
		}
	}
	return nil
}

func (r Rules) assetAllowed(network string, asset common.Address) bool {
	if len(r.AllowedAssets) == 0 {
		return true
	}
	want := AssetRef{Network: network, Asset: strings.ToLower(asset.Hex())}
	for _, a := range r.AllowedAssets {
		if a == want {
			return true
		}
	}
	return false
}

func (o *OriginRule) payToAllowed(a common.Address) bool {
	s := strings.ToLower(a.Hex())
	for _, p := range o.PayTo {
		if p == s {
			return true
		}
	}
	return false
}

// pathAllowed: no dot segments (a server would resolve "/v1/../admin" to
// "/admin"), then a prefix match on segment boundaries of the decoded path:
// "/v1" allows "/v1" and "/v1/x", not "/v1evil"; "/v1/" allows "/v1/x".
func (o *OriginRule) pathAllowed(u *url.URL) bool {
	if len(o.URLPrefixes) == 0 {
		return true
	}
	p := u.Path
	if p == "" {
		p = "/"
	}
	if hasDotSegment(p) {
		return false
	}
	for _, pre := range o.URLPrefixes {
		if underPrefix(p, pre) {
			return true
		}
	}
	return false
}

func underPrefix(p, pre string) bool {
	if !strings.HasPrefix(p, pre) {
		return false
	}
	return len(p) == len(pre) || strings.HasSuffix(pre, "/") || p[len(pre)] == '/'
}

// hasDotSegment reports a "." or ".." segment, splitting on "/" and on "\"
// (which some servers treat as a separator) and ignoring ";params" (which
// some servers strip from a segment before resolving it: "/..;/admin").
func hasDotSegment(p string) bool {
	for seg := range strings.FieldsFuncSeq(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		seg, _, _ = strings.Cut(seg, ";")
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// ResourceMatches reports whether the seller's resource.url names the
// requested URL: the same host (and explicit port) and the same path. The
// query is not compared (sellers often configure a static resource URL
// without it). The scheme must match, except that a seller behind a
// TLS-terminating proxy may report http for an https request.
func ResourceMatches(requested *url.URL, claimed string) bool {
	c, err := url.Parse(claimed)
	if err != nil || c.Host == "" || c.User != nil {
		return false
	}
	rs, cs := strings.ToLower(requested.Scheme), strings.ToLower(c.Scheme)
	if rs != cs && (rs != "https" || cs != "http") {
		return false
	}
	if hostPort(rs, requested.Hostname(), requested.Port()) != hostPort(cs, c.Hostname(), c.Port()) {
		return false
	}
	return pathOf(requested) == pathOf(c)
}

func pathOf(u *url.URL) string {
	if p := u.EscapedPath(); p != "" {
		return p
	}
	return "/"
}

func sum(xs ...*big.Int) *big.Int {
	s := new(big.Int)
	for _, x := range xs {
		if x != nil {
			s.Add(s, x)
		}
	}
	return s
}

func orZero(x *big.Int) *big.Int {
	if x == nil {
		return new(big.Int)
	}
	return x
}
