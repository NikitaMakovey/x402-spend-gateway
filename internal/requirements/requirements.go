// Package requirements normalizes and filters the payment requirements a
// seller offers in a 402 PAYMENT-REQUIRED response (x402 v2 accepts[]).
//
// Everything a requirement says is seller input. A requirement is acceptable
// only if the gateway can pay it with an EIP-3009 transferWithAuthorization
// signed under a domain it already knows:
//
//   - scheme is "exact";
//   - (network, asset) is in the allowlist, and extra.name/extra.version equal
//     the EIP-712 domain pinned for that asset (the domain the gateway signs
//     under comes from the allowlist, never from extra; a mismatch means the
//     seller and the gateway disagree about the token, so it is refused);
//   - extra.assetTransferMethod is absent or "eip3009" and extra.paymentFlow is
//     absent or "authorization" (Permit2, EIP-2612 and approve flows would
//     sign other typed data);
//   - amount is a positive uint256 and payTo a non-zero address;
//   - maxTimeoutSeconds is within [MinTimeout, MaxTimeout]: a seller asking
//     for a longer-lived authorization than the policy allows is refused, not
//     silently shortened.
//
// The same domain and timeout rules are exposed as SDK x402.PaymentPolicy
// values (PinnedDomain, MaxTimeout) for clients built on the SDK X402Client,
// such as examples/agent.
package requirements

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
)

// SchemeExact is the EIP-3009 one-shot scheme.
const SchemeExact = "exact"

// SchemeBatch is the batch-settlement (payment channel) scheme, paid only
// when Policy.BatchSettlement is set (ADR-0007, batch.go).
const SchemeBatch = "batch-settlement"

// Defaults for Policy.
const (
	// DefaultMaxTimeout caps the authorization validity window (I11). It is
	// the same cap as the demo agent's.
	DefaultMaxTimeout = 300 * time.Second
	// DefaultMinTimeout leaves room for the round trip to the seller: the SDK
	// facilitator rejects an authorization with validBefore < now + 6 s.
	DefaultMinTimeout = 10 * time.Second
)

// Policy decides which seller requirements the gateway may pay.
type Policy struct {
	Allowlist config.Allowlist
	// MaxTimeout refuses requirements with a longer maxTimeoutSeconds. Zero
	// means DefaultMaxTimeout.
	MaxTimeout time.Duration
	// MinTimeout refuses requirements with a shorter maxTimeoutSeconds. Zero
	// means DefaultMinTimeout.
	MinTimeout time.Duration
	// BatchSettlement accepts `batch-settlement` requirements
	// (BATCH_SETTLEMENT_ENABLED); the agent's policy must allow them too.
	BatchSettlement bool
}

// Choice is an accepted requirement with its parsed terms.
type Choice struct {
	// Requirement is the seller's requirement, unmodified. It is echoed back
	// as PaymentPayload.accepted, which the seller matches field by field.
	Requirement types.PaymentRequirements
	// Asset is the allowlist entry; its Domain is what the gateway signs under.
	Asset  config.Asset
	Token  common.Address
	PayTo  common.Address
	Amount *big.Int
	// Window is how long the authorization stays valid: validBefore = now +
	// Window. It is min(policy MaxTimeout, requirement maxTimeoutSeconds),
	// which after the MaxTimeout check is the requirement's own timeout.
	Window time.Duration
	// Batch holds the batch-settlement terms (Requirement.Scheme ==
	// SchemeBatch); nil for `exact`.
	Batch *BatchTerms
}

// Rejection explains why accepts[Index] was refused.
type Rejection struct {
	Index  int    `json:"index"`
	Reason string `json:"reason"`
}

// Acceptable returns every acceptable requirement, in the seller's order of
// preference, and the reasons the others were refused. The agent's spend
// policy then picks among them (payments.Reserve), so a seller that lists a
// payTo the policy does not pin first and a pinned one second is still paid
// at the pinned one.
func (p Policy) Acceptable(accepts []types.PaymentRequirements) ([]Choice, []Rejection) {
	var (
		ok       []Choice
		rejected []Rejection
	)
	for i, r := range accepts {
		c, err := p.Check(r)
		if err != nil {
			rejected = append(rejected, Rejection{Index: i, Reason: err.Error()})
			continue
		}
		ok = append(ok, c)
	}
	return ok, rejected
}

// Check validates one requirement.
func (p Policy) Check(r types.PaymentRequirements) (Choice, error) {
	if r.Scheme == SchemeBatch && p.BatchSettlement {
		return p.checkBatch(r)
	}
	if r.Scheme != SchemeExact {
		return Choice{}, fmt.Errorf("scheme %q is not supported (only %q)", r.Scheme, p.schemes())
	}
	asset, err := checkAssetAndDomain(p.Allowlist, r.Network, r.Asset, r.Extra)
	if err != nil {
		return Choice{}, err
	}
	amount, ok := evm.ParseUint256String(r.Amount)
	if !ok || amount.Sign() <= 0 || amount.String() != r.Amount {
		return Choice{}, fmt.Errorf("amount %q is not a positive integer", r.Amount)
	}
	if !common.IsHexAddress(r.PayTo) {
		return Choice{}, fmt.Errorf("payTo %q is not an address", r.PayTo)
	}
	payTo := common.HexToAddress(r.PayTo)
	if payTo == (common.Address{}) {
		return Choice{}, errors.New("payTo is the zero address")
	}
	// Compare in seconds first: a huge maxTimeoutSeconds overflows a Duration.
	if r.MaxTimeoutSeconds <= 0 || int64(r.MaxTimeoutSeconds) > int64(p.maxTimeout()/time.Second) {
		return Choice{}, fmt.Errorf("maxTimeoutSeconds %d is above the cap of %d", r.MaxTimeoutSeconds, int(p.maxTimeout()/time.Second))
	}
	timeout := time.Duration(r.MaxTimeoutSeconds) * time.Second
	if timeout < p.minTimeout() {
		return Choice{}, fmt.Errorf("maxTimeoutSeconds %d is below the minimum of %d", r.MaxTimeoutSeconds, int(p.minTimeout()/time.Second))
	}
	return Choice{
		Requirement: r,
		Asset:       asset,
		Token:       common.HexToAddress(r.Asset),
		PayTo:       payTo,
		Amount:      amount,
		Window:      min(timeout, p.maxTimeout()),
	}, nil
}

func (p Policy) maxTimeout() time.Duration {
	if p.MaxTimeout > 0 {
		return p.MaxTimeout
	}
	return DefaultMaxTimeout
}

func (p Policy) minTimeout() time.Duration {
	if p.MinTimeout > 0 {
		return p.MinTimeout
	}
	return DefaultMinTimeout
}

// checkAssetAndDomain enforces the allowlist, the pinned EIP-712 domain and
// the EIP-3009 authorization flow.
func checkAssetAndDomain(allow config.Allowlist, network, asset string, extra map[string]any) (config.Asset, error) {
	if !common.IsHexAddress(asset) { // also rejects "", which Lookup treats as a wildcard
		return config.Asset{}, fmt.Errorf("asset %q is not an address", asset)
	}
	a, ok := allow.Lookup(x402.Network(network), asset)
	if !ok {
		return config.Asset{}, fmt.Errorf("(network %s, asset %s) is not allowlisted", network, strings.ToLower(asset))
	}
	if !optionalStringIs(extra, "assetTransferMethod", string(evm.AssetTransferMethodEIP3009)) {
		return config.Asset{}, fmt.Errorf("assetTransferMethod %v is not eip3009", extra["assetTransferMethod"])
	}
	if !optionalStringIs(extra, "paymentFlow", string(x402.PaymentFlowAuthorization)) {
		return config.Asset{}, fmt.Errorf("paymentFlow %v is not authorization", extra["paymentFlow"])
	}
	name, _ := extra["name"].(string)
	version, _ := extra["version"].(string)
	if name != a.Domain.Name || version != a.Domain.Version {
		return config.Asset{}, fmt.Errorf("EIP-712 domain %q/%q does not match the pinned %q/%q",
			name, version, a.Domain.Name, a.Domain.Version)
	}
	return a, nil
}

// optionalStringIs reports whether extra[key] is absent or equal to want.
func optionalStringIs(extra map[string]any, key, want string) bool {
	v, ok := extra[key]
	if !ok || v == nil {
		return true
	}
	s, isString := v.(string)
	return isString && s == want
}

// PinnedDomain is an SDK payment policy that keeps only requirements the SDK
// will sign as an EIP-3009 authorization under the pinned domain:
// (network, asset) allowlisted, extra.name/extra.version equal to the pinned
// domain (the SDK signs with the values from extra), EIP-3009 transfer method
// and authorization flow.
func PinnedDomain(allow config.Allowlist) x402.PaymentPolicy {
	return func(reqs []x402.PaymentRequirementsView) []x402.PaymentRequirementsView {
		var out []x402.PaymentRequirementsView
		for _, r := range reqs {
			if _, err := checkAssetAndDomain(allow, r.GetNetwork(), r.GetAsset(), r.GetExtra()); err == nil {
				out = append(out, r)
			}
		}
		return out
	}
}

// MaxTimeout is an SDK payment policy that drops requirements whose
// maxTimeoutSeconds (the SDK signs validBefore = now + maxTimeoutSeconds) is
// not in (0, maxSeconds].
func MaxTimeout(maxSeconds int) x402.PaymentPolicy {
	return func(reqs []x402.PaymentRequirementsView) []x402.PaymentRequirementsView {
		var out []x402.PaymentRequirementsView
		for _, r := range reqs {
			if t := r.GetMaxTimeoutSeconds(); t > 0 && t <= maxSeconds {
				out = append(out, r)
			}
		}
		return out
	}
}
