package testchain

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	x402 "github.com/x402-foundation/x402/go/v2"
	exactfacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/facilitator"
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
// GET /supported in the wire format the SDK's HTTPFacilitatorClient speaks.
// Verification and settlement failures are answered with 200 and
// isValid=false / success=false, as public facilitators do.
func FacilitatorHandler(f *x402.X402Facilitator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /supported", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, f.GetSupported())
	})
	mux.HandleFunc("POST /verify", func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeFacilitatorRequest(w, r)
		if !ok {
			return
		}
		resp, err := f.Verify(r.Context(), req.PaymentPayload, req.PaymentRequirements)
		var verr *x402.VerifyError
		switch {
		case errors.As(err, &verr):
			resp = &x402.VerifyResponse{InvalidReason: verr.InvalidReason, InvalidMessage: verr.InvalidMessage, Payer: verr.Payer}
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /settle", func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeFacilitatorRequest(w, r)
		if !ok {
			return
		}
		resp, err := f.Settle(r.Context(), req.PaymentPayload, req.PaymentRequirements)
		var serr *x402.SettleError
		switch {
		case errors.As(err, &serr):
			resp = &x402.SettleResponse{
				ErrorReason:  serr.ErrorReason,
				ErrorMessage: serr.ErrorMessage,
				Payer:        serr.Payer,
				Transaction:  serr.Transaction,
				Network:      serr.Network,
			}
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	return mux
}

type facilitatorRequest struct {
	PaymentPayload      json.RawMessage `json:"paymentPayload"`
	PaymentRequirements json.RawMessage `json:"paymentRequirements"`
}

func decodeFacilitatorRequest(w http.ResponseWriter, r *http.Request) (facilitatorRequest, bool) {
	var req facilitatorRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return req, false
	}
	if len(req.PaymentPayload) == 0 || len(req.PaymentRequirements) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "paymentPayload and paymentRequirements are required"})
		return req, false
	}
	return req, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
