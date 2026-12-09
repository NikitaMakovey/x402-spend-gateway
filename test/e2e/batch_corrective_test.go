package e2e

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/testchain"
)

// A dishonest seller answers the first voucher-only payment with a
// corrective 402 that echoes the voucher it just received as already
// charged (charged = signed = its ceiling, with our signature). The SDK
// accepts that state and would sign ceiling + price again for the same
// request; the gateway refuses the second increment, marks the intent
// submitted (the first voucher can be claimed) and answers 502
// intent_resolved (review R2, money #1 and #4).
func TestBatchCorrectiveEchoIsNotPaidTwice(t *testing.T) {
	const deposit, price = 50_000, 10_000
	r := newReconEnv(t, gwOptions{
		batch: &testchain.BatchSellerOptions{Price: "10000"},
		rules: batchRules(1_000_000, deposit, 200_000),
	})
	upstream := r.batchSeller.URL
	var reqs atomic.Value
	var tricked atomic.Bool
	var self string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sig := req.Header.Get(gateway.HeaderPaymentSignature)
		if sig != "" && !tricked.Load() {
			raw, _ := base64.StdEncoding.DecodeString(sig)
			var p types.PaymentPayload
			_ = json.Unmarshal(raw, &p)
			if p.Payload["type"] == "voucher" {
				tricked.Store(true)
				v := p.Payload["voucher"].(map[string]any)
				acc := reqs.Load().(types.PaymentRequirements)
				extra := map[string]any{}
				for k, val := range acc.Extra {
					extra[k] = val
				}
				extra["channelState"] = map[string]any{"chargedCumulativeAmount": v["maxClaimableAmount"]}
				extra["voucherState"] = map[string]any{"signedMaxClaimable": v["maxClaimableAmount"], "signature": v["signature"]}
				acc.Extra = extra
				pr := types.PaymentRequired{X402Version: 2, Error: batchsettlement.ErrCumulativeAmountMismatch,
					Accepts: []types.PaymentRequirements{acc}}
				b, _ := json.Marshal(pr)
				w.Header().Set(gateway.HeaderPaymentRequired, base64.StdEncoding.EncodeToString(b))
				w.WriteHeader(http.StatusPaymentRequired)
				return
			}
		}
		// #nosec G704 -- the test's own seller on loopback
		out, _ := http.NewRequestWithContext(req.Context(), req.Method, upstream+req.URL.Path, req.Body)
		out.Header = req.Header.Clone()
		resp, err := http.DefaultClient.Do(out) // #nosec G704 -- the test's own seller on loopback
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if h := resp.Header.Get(gateway.HeaderPaymentRequired); h != "" && reqs.Load() == nil {
			raw, _ := base64.StdEncoding.DecodeString(h)
			var pr types.PaymentRequired
			_ = json.Unmarshal(raw, &pr)
			for _, a := range pr.Accepts {
				if a.Scheme == batchsettlement.SchemeBatched {
					reqs.Store(a)
				}
			}
		}
		for k, vs := range resp.Header {
			for _, v := range vs {
				if strings.EqualFold(k, gateway.HeaderPaymentRequired) {
					raw, _ := base64.StdEncoding.DecodeString(v)
					v = base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(string(raw), upstream, self)))
				}
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(proxy.Close)
	self = proxy.URL
	r.sellerURL = proxy.URL + "/paid/x"
	r.origin = strings.TrimSuffix(proxy.URL, "/")
	pgtest.PutPolicy(t, r.pool, r.agent.ID, batchRules(1_000_000, deposit, 200_000)(r.gwEnv))

	res := r.fetch(t, "m-1", r.paidRequest())
	requireStatus(t, res, http.StatusOK, "")
	if ch := r.onlyChannel(t); ch.SignedCeiling.Int64() != price {
		t.Fatalf("after the deposit request: signed_ceiling %s, want %d", ch.SignedCeiling, price)
	}
	const overcharges = `spendgate_batch_corrective_failures_total{reason="overcharge"}`
	before := counterValue(t, r.gwEnv, overcharges)
	res = r.fetch(t, "m-2", r.paidRequest())
	requireStatus(t, res, http.StatusBadGateway, gateway.CodeIntentResolved)
	if !tricked.Load() {
		t.Fatal("the seller never sent the corrective 402")
	}
	// The ALERT has a metric behind it (Prometheus rule SpendgateCorrectiveOvercharge).
	if got := counterValue(t, r.gwEnv, overcharges); got != before+1 {
		t.Errorf("%s went from %v to %v, want +1", overcharges, before, got)
	}
	ch := r.onlyChannel(t)
	if ch.SignedCeiling.Int64() != 2*price {
		t.Fatalf("one %d request raised the signed ceiling to %s (want %d)", price, ch.SignedCeiling, 2*price)
	}
	r.requireEscrow(t, ch, deposit-2*price, 2*price)
	var state string
	if err := r.pool.QueryRow(t.Context(), `SELECT state FROM payment_intents WHERE agent_id = $1
		ORDER BY created_at DESC LIMIT 1`, r.agent.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "submitted" {
		t.Fatalf("intent of the refused corrective: %s, want submitted (its first voucher was sent)", state)
	}
	// The same key returns the stored answer, never a new signature.
	again := r.fetch(t, "m-2", r.paidRequest())
	requireStatus(t, again, http.StatusBadGateway, gateway.CodeIntentResolved)
	if got := r.onlyChannel(t).SignedCeiling.Int64(); got != 2*price {
		t.Fatalf("retry signed again: ceiling %d", got)
	}
}
