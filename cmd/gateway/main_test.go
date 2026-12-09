package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/gateway"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/telemetry"
)

func TestHealthz(t *testing.T) {
	rec := httptest.NewRecorder()
	gateway.Healthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != `{"status":"ok"}` {
		t.Fatalf("body = %s", got)
	}
}

// The listeners `serve` starts: /metrics on the admin listener (or only on
// METRICS_ADDR when set), never on the agent listener; the admin API never
// on the agent or metrics listener.
func TestListenersServeMetricsOnAdminOnly(t *testing.T) {
	reg, err := telemetry.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	api := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, name) })
	}
	get := func(srv *http.Server, path string) (int, string) {
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code, rec.Body.String()
	}
	cfg := config.Config{HTTPAddr: "127.0.0.1:8080", AdminAddr: "127.0.0.1:8081"}
	for _, metricsAddr := range []string{"", "127.0.0.1:9464"} {
		cfg.MetricsAddr = metricsAddr
		servers := listeners(cfg, api("agent-api"), api("admin-api"), reg)
		byAddr := map[string]*http.Server{}
		for _, srv := range servers {
			byAddr[srv.Addr] = srv
		}
		agent, admin := byAddr[cfg.HTTPAddr], byAddr[cfg.AdminAddr]
		if agent == nil || admin == nil || len(byAddr) != len(servers) {
			t.Fatalf("METRICS_ADDR=%q: listeners %v", metricsAddr, byAddr)
		}
		if code, body := get(agent, "/metrics"); body != "agent-api" || code != http.StatusOK {
			t.Errorf("METRICS_ADDR=%q: agent GET /metrics = %d %q, want the agent API (which has no such route)", metricsAddr, code, body)
		}
		if _, body := get(admin, "/admin/v1/agents"); body != "admin-api" {
			t.Errorf("METRICS_ADDR=%q: admin listener does not serve the admin API", metricsAddr)
		}
		code, body := get(admin, "/metrics")
		if metricsAddr == "" {
			if code != http.StatusOK || !strings.Contains(body, "go_goroutines") {
				t.Errorf("admin GET /metrics = %d, want the metrics", code)
			}
			if len(servers) != 2 {
				t.Errorf("%d listeners, want 2", len(servers))
			}
			continue
		}
		if strings.Contains(body, "go_goroutines") {
			t.Error("METRICS_ADDR set: the admin listener still serves the metrics")
		}
		m := byAddr[metricsAddr]
		if m == nil || len(servers) != 3 {
			t.Fatalf("METRICS_ADDR set: listeners %v", byAddr)
		}
		if code, body := get(m, "/metrics"); code != http.StatusOK || !strings.Contains(body, "go_goroutines") {
			t.Errorf("metrics listener GET /metrics = %d", code)
		}
		if code, body := get(m, "/admin/v1/agents"); code != http.StatusNotFound || strings.Contains(body, "admin-api") {
			t.Errorf("metrics listener reaches the admin API: %d %q", code, body)
		}
	}
}

func TestRunRejectsBadInvocations(t *testing.T) {
	for _, k := range []string{"DATABASE_URL", "RPC_URL", "AMOY_RPC", "SIGNER_KEY_FILE", "SIGNER_KEYSTORE_FILE", "NETWORK"} {
		t.Setenv(k, "")
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"bogus"}, "unknown command"},
		{nil, "RPC_URL is required"},
		{[]string{"migrate"}, "DATABASE_URL is required"},
		{[]string{"agent-create"}, "-name is required"},
		{[]string{"admin-key-create"}, "-name is required"},
		{[]string{"admin-key-create", "-name", "ops"}, "DATABASE_URL is required"},
		{[]string{"admin-key-revoke"}, "-name is required"},
		{[]string{"admin-key-revoke", "-name", "ops"}, "DATABASE_URL is required"},
		{[]string{"admin-key-list"}, "DATABASE_URL is required"},
		{[]string{"budgets-reconcile"}, "DATABASE_URL is required"},
		{[]string{"agent-create", "-name", "bot"}, "SIGNER_KEY_FILE or SIGNER_KEYSTORE_FILE is required"},
		{[]string{"fund", "-amount", "0", "-ref", "x"}, "positive integer"},
		{[]string{"fund", "-amount", "10"}, "-ref is required"},
		{[]string{"indexer"}, "usage: spendgate indexer run"},
		{[]string{"indexer", "run"}, "RPC_URL is required"},
		{[]string{"recon"}, "usage: spendgate recon"},
		{[]string{"recon", "bogus"}, "unknown recon command"},
		{[]string{"recon", "run", "-from", "soon"}, "neither a block number"},
		{[]string{"recon", "run"}, "DATABASE_URL is required"},
		{[]string{"recon", "resolve"}, "-id is required"},
	} {
		err := run(tt.args, &bytes.Buffer{}, log)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("run(%q) = %v, want %q", tt.args, err, tt.want)
		}
	}
}

// RPC provider URLs carry API keys in the path or query, and net/http quotes
// the URL in its errors. Every error the gateway gets from the RPC client
// (and logs on every failed poller tick) has the URL reduced to its host.
func TestRPCErrorsDoNotLeakURL(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens: every call fails with a dial error
	const pathKey, queryKey = "s3cr3tPathKey", "s3cr3tQueryKey"
	rawURL := "http://" + addr + "/v2/" + pathKey + "?apikey=" + queryKey

	c, err := ethclient.DialContext(t.Context(), rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	r := &rpcClient{c: c, url: rawURL}
	_, err1 := r.HeaderByNumber(t.Context(), nil)
	_, err2 := r.CallContractAtHash(t.Context(), ethereum.CallMsg{}, common.Hash{})
	_, err3 := r.ChainID(t.Context())
	for _, err := range []error{err1, err2, err3} {
		if err == nil {
			t.Fatal("call to a closed port succeeded")
		}
		msg := fmt.Sprint(err, " ", fmt.Errorf("finality: %w", err))
		if strings.Contains(msg, pathKey) || strings.Contains(msg, queryKey) {
			t.Fatalf("RPC error leaks the URL: %s", msg)
		}
		if !strings.Contains(msg, addr) {
			t.Fatalf("RPC error lost the host: %s", msg)
		}
	}
	if !errors.As(err1, new(*url.Error)) {
		t.Fatalf("redacted error lost its cause: %T", err1)
	}
}

func TestParseWindow(t *testing.T) {
	w, err := parseWindow("10", "20")
	if err != nil || *w.FromBlock != 10 || *w.ToBlock != 20 || w.FromTime != nil {
		t.Fatalf("blocks: %+v, %v", w, err)
	}
	w, err = parseWindow("2026-12-01T00:00:00Z", "")
	if err != nil || w.FromTime == nil || w.ToTime != nil || w.FromBlock != nil {
		t.Fatalf("time: %+v, %v", w, err)
	}
	if w, err := parseWindow("", ""); err != nil || w.FromBlock != nil || w.FromTime != nil {
		t.Fatalf("empty: %+v, %v", w, err)
	}
	for _, c := range [][2]string{
		{"10", "2026-12-01T00:00:00Z"}, {"20", "10"}, {"yesterday", ""},
		{"2026-12-02T00:00:00Z", "2026-12-01T00:00:00Z"},
	} {
		if _, err := parseWindow(c[0], c[1]); err == nil {
			t.Errorf("parseWindow(%q, %q) accepted", c[0], c[1])
		}
	}
}
