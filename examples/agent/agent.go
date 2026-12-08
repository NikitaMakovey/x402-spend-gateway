// Package agent is a demo x402 buyer built on the SDK X402Client with the EVM
// `exact` scheme. It pays only in allowlisted (network, asset) pairs, and only
// signs an EIP-3009 authorization when the seller's extra.name/extra.version
// equal the domain pinned in the allowlist (the SDK signs with the values from
// extra, so a mismatch is refused, not corrected). Requirements that would make
// the SDK sign anything else (Permit2, EIP-2612, ERC-20 approvals) or a
// long-lived authorization are refused before signing.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	exactclient "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/client"
	evmsigners "github.com/x402-foundation/x402/go/v2/signers/evm"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
)

const maxBodyBytes = 1 << 20

// DefaultMaxTimeoutSeconds bounds how long a signed authorization stays valid:
// the SDK sets validBefore = now + requirements.maxTimeoutSeconds.
const DefaultMaxTimeoutSeconds = 300

// Config configures an Agent.
type Config struct {
	PrivateKey string // hex, with or without 0x
	Allowlist  config.Allowlist
	// MaxAmountPerPayment is the per-payment cap in atomic units, applied to
	// every allowlisted asset. Required.
	MaxAmountPerPayment string
	// MaxTimeoutSeconds is the longest maxTimeoutSeconds (signature validity
	// window) the agent accepts. 0 means DefaultMaxTimeoutSeconds.
	MaxTimeoutSeconds int
	// Transport is the underlying round tripper (default http.DefaultTransport).
	Transport http.RoundTripper
}

// Agent fetches x402-protected resources, paying when challenged.
type Agent struct {
	Address string
	http    *http.Client
	x402    *x402http.HTTPClient
}

// Result is a fetched resource and, if a payment settled, its PAYMENT-RESPONSE.
type Result struct {
	Status     int
	Body       []byte
	Settlement *x402.SettleResponse
}

// New builds an Agent.
func New(cfg Config) (*Agent, error) {
	if cfg.MaxAmountPerPayment == "" {
		return nil, errors.New("agent: MaxAmountPerPayment is required")
	}
	if len(cfg.Allowlist) == 0 {
		return nil, errors.New("agent: empty allowlist")
	}
	signer, err := evmsigners.NewClientSignerFromPrivateKey(cfg.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}

	controls := x402.SpendControls{}
	for _, a := range cfg.Allowlist {
		controls.AllowedAssets = append(controls.AllowedAssets, x402.SpendControlAsset{
			Network:             a.Network,
			Asset:               a.Address,
			MaxAmountPerPayment: cfg.MaxAmountPerPayment,
		})
	}
	maxTimeout := cfg.MaxTimeoutSeconds
	if maxTimeout == 0 {
		maxTimeout = DefaultMaxTimeoutSeconds
	}
	if maxTimeout < 0 {
		return nil, errors.New("agent: negative MaxTimeoutSeconds")
	}
	client := x402.Newx402Client(
		x402.WithSpendControls(controls),
		x402.WithPolicy(PinnedDomainPolicy(cfg.Allowlist)),
		x402.WithPolicy(MaxTimeoutPolicy(maxTimeout)),
	).Register("eip155:*", exactclient.NewExactEvmScheme(signer, nil))

	hc := x402http.Newx402HTTPClient(client)
	return &Agent{
		Address: signer.Address(),
		http:    x402http.WrapHTTPClientWithPayment(&http.Client{Transport: cfg.Transport}, hc),
		x402:    hc,
	}, nil
}

// Get fetches url, paying if the server answers 402.
func (a *Agent) Get(ctx context.Context, url string) (*Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	res := &Result{Status: resp.StatusCode, Body: body}
	if resp.Header.Get("PAYMENT-RESPONSE") != "" {
		res.Settlement, err = a.x402.GetPaymentSettleResponse(map[string]string{
			"PAYMENT-RESPONSE": resp.Header.Get("PAYMENT-RESPONSE"),
		})
		if err != nil {
			return res, fmt.Errorf("agent: decode PAYMENT-RESPONSE: %w", err)
		}
	}
	return res, nil
}

// PinnedDomainPolicy keeps only requirements that make the SDK sign an
// EIP-3009 authorization under the pinned domain: (network, asset) is in allow,
// extra.name/extra.version equal the pinned EIP-712 domain, the transfer method
// is EIP-3009 (extra.assetTransferMethod absent or "eip3009"; "permit2" would
// sign Permit2 typed data under another domain) and the payment flow is the
// plain authorization flow.
func PinnedDomainPolicy(allow config.Allowlist) x402.PaymentPolicy {
	return func(reqs []x402.PaymentRequirementsView) []x402.PaymentRequirementsView {
		var out []x402.PaymentRequirementsView
		for _, r := range reqs {
			if r.GetAsset() == "" { // Lookup treats "" as a wildcard
				continue
			}
			a, ok := allow.Lookup(x402.Network(r.GetNetwork()), r.GetAsset())
			if !ok {
				continue
			}
			extra := r.GetExtra()
			if !optionalStringIs(extra, "assetTransferMethod", string(evm.AssetTransferMethodEIP3009)) ||
				!optionalStringIs(extra, "paymentFlow", string(x402.PaymentFlowAuthorization)) {
				continue
			}
			name, _ := extra["name"].(string)
			version, _ := extra["version"].(string)
			if name == a.Domain.Name && version == a.Domain.Version {
				out = append(out, r)
			}
		}
		return out
	}
}

// MaxTimeoutPolicy drops requirements whose maxTimeoutSeconds (and so the
// signature's validBefore - now) exceeds maxSeconds.
func MaxTimeoutPolicy(maxSeconds int) x402.PaymentPolicy {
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

// optionalStringIs reports whether extra[key] is absent or equal to want.
func optionalStringIs(extra map[string]any, key, want string) bool {
	v, ok := extra[key]
	if !ok || v == nil {
		return true
	}
	s, isString := v.(string)
	return isString && s == want
}
