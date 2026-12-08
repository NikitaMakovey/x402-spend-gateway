// Package seller is a demo x402 resource server built on the SDK net/http
// middleware. It charges a fixed price for GET /paid in an explicitly named
// asset; the EIP-712 domain is sent in requirements.extra so clients do not
// depend on SDK default-asset tables (Amoy has no v2 default asset).
package seller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/ethereum/go-ethereum/common"
	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	"github.com/x402-foundation/x402/go/v2/http/nethttp"
	exactserver "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/server"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
)

// PaidPath is the protected route.
const PaidPath = "/paid"

// Config describes what the seller charges and who settles.
type Config struct {
	Asset       config.Asset
	PayTo       string
	Amount      string // atomic units, e.g. "10000" = 0.01 USDC
	Facilitator x402.FacilitatorClient
}

func (c Config) validate() error {
	switch {
	case c.Asset.Network == "" || c.Asset.Address == "":
		return errors.New("seller: asset network and address are required")
	case c.Asset.Domain.Name == "" || c.Asset.Domain.Version == "":
		return errors.New("seller: asset EIP-712 domain is required")
	case c.PayTo == "":
		return errors.New("seller: payTo is required")
	case !common.IsHexAddress(c.PayTo):
		return fmt.Errorf("seller: payTo %q is not a hex address", c.PayTo)
	case common.HexToAddress(c.PayTo) == (common.Address{}):
		return errors.New("seller: payTo is the zero address")
	case c.Amount == "":
		return errors.New("seller: amount is required")
	case c.Facilitator == nil:
		return errors.New("seller: facilitator is required")
	}
	return nil
}

// NewHandler returns the seller's HTTP handler. It contacts the facilitator
// (GET /supported) before returning, so a misconfigured network fails here
// rather than on the first paid request.
func NewHandler(ctx context.Context, cfg Config) (http.Handler, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	routes := x402http.RoutesConfig{
		"GET " + PaidPath: {
			Accepts: x402http.PaymentOptions{{
				Scheme:  "exact",
				Network: cfg.Asset.Network,
				PayTo:   cfg.PayTo,
				Price: map[string]any{
					"amount": cfg.Amount,
					"asset":  cfg.Asset.Address,
					"extra": map[string]any{
						"name":    cfg.Asset.Domain.Name,
						"version": cfg.Asset.Domain.Version,
					},
				},
				MaxTimeoutSeconds: 120,
			}},
			Description: "x402-spend-gateway demo resource",
			MimeType:    "application/json",
		},
	}

	resource := x402.Newx402ResourceServer(x402.WithFacilitatorClient(cfg.Facilitator)).
		Register(cfg.Asset.Network, exactserver.NewExactEvmScheme())
	server := x402http.Wrappedx402HTTPResourceServer(routes, resource)
	if err := server.Initialize(ctx); err != nil {
		return nil, fmt.Errorf("seller: initialize x402 server: %w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+PaidPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"data": "paid content"})
	})
	return nethttp.PaymentMiddlewareFromHTTPServer(server, nethttp.WithSyncFacilitatorOnStart(false))(mux), nil
}
