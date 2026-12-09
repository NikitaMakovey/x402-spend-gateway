package testchain

import (
	"net/http"
	"net/http/httptest"
	"testing"

	x402 "github.com/x402-foundation/x402/go/v2"
	exactfacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/facilitator"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/mockfacilitator"
)

// NewFacilitator returns an SDK facilitator with the EVM `exact` scheme for
// the chain's network, settling from the Facilitator account.
func (c *Chain) NewFacilitator() *x402.X402Facilitator {
	signer := NewFacilitatorSigner(c.Client, c.Facilitator.Key, c.ChainID)
	return x402.Newx402Facilitator().
		Register([]x402.Network{c.Network}, exactfacilitator.NewExactEvmScheme(signer, nil))
}

// StartFacilitator serves NewFacilitator over HTTP until the test ends and
// returns its base URL.
func (c *Chain) StartFacilitator(tb testing.TB) string {
	tb.Helper()
	srv := httptest.NewServer(FacilitatorHandler(c.NewFacilitator()))
	tb.Cleanup(srv.Close)
	return srv.URL
}

// FacilitatorHandler exposes f as POST /verify, POST /settle and
// GET /supported in the wire format the SDK's HTTPFacilitatorClient speaks
// (mockfacilitator.Handler).
func FacilitatorHandler(f *x402.X402Facilitator) http.Handler { return mockfacilitator.Handler(f) }
