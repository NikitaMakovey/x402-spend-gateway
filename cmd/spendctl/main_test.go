package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type call struct {
	method, path, query, auth, body string
}

// fakeAdmin records the request and answers {}.
func fakeAdmin(t *testing.T, status int) (*httptest.Server, *[]call) {
	t.Helper()
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, call{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(b)})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status >= 300 {
			_, _ = w.Write([]byte(`{"error":"forbidden","message":"agent keys cannot use the admin API"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestCommandsMapToAdminAPI(t *testing.T) {
	const id = "8a0d4b9e-3c1f-4c55-9f5a-2b9a6f0c1d22"
	dir := t.TempDir()
	policyFile := filepath.Join(dir, "rules.json")
	if err := os.WriteFile(policyFile, []byte(`{"per_payment_max":"1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "admin.key")
	if err := os.WriteFile(keyFile, []byte("sga_fromfile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		args []string
		want call
	}{
		{[]string{"agent", "create", "-name", "bot", "-wallet", "0x00000000000000000000000000000000000000a1"},
			call{method: "POST", path: "/admin/v1/agents", body: `{"name":"bot","wallet":"0x00000000000000000000000000000000000000a1"}`}},
		{[]string{"agent", "rotate-key", "-id", id}, call{method: "POST", path: "/admin/v1/agents/" + id + "/rotate-key"}},
		{[]string{"policy", "set", "-agent", id, "-file", policyFile},
			call{method: "PUT", path: "/admin/v1/agents/" + id + "/policy", body: `{"per_payment_max":"1"}`}},
		{[]string{"policy", "get", "-agent", id}, call{method: "GET", path: "/admin/v1/agents/" + id + "/policy"}},
		{[]string{"policy", "history", "-agent", id}, call{method: "GET", path: "/admin/v1/agents/" + id + "/policies"}},
		{[]string{"budget", "-agent", id, "-date", "2026-12-09"},
			call{method: "GET", path: "/admin/v1/agents/" + id + "/budget", query: "date=2026-12-09"}},
		{[]string{"mandates", "list", "-status", "pending", "-agent", id},
			call{method: "GET", path: "/admin/v1/mandates", query: "agent_id=" + id + "&status=pending"}},
		{[]string{"mandates", "get", "-id", id}, call{method: "GET", path: "/admin/v1/mandates/" + id}},
		{[]string{"mandates", "approve", "-id", id, "-note", "ok"},
			call{method: "POST", path: "/admin/v1/mandates/" + id + "/approve", body: `{"note":"ok"}`}},
		{[]string{"mandates", "reject", "-id", id}, call{method: "POST", path: "/admin/v1/mandates/" + id + "/reject", body: `{}`}},
	} {
		srv, calls := fakeAdmin(t, http.StatusOK)
		env := map[string]string{"SPENDCTL_ADDR": srv.URL, "SPENDCTL_ADMIN_KEY": "sga_fromenv"}
		var out bytes.Buffer
		if err := run(t.Context(), tt.args, func(k string) string { return env[k] }, nil, &out); err != nil {
			t.Fatalf("%q: %v", tt.args, err)
		}
		if len(*calls) != 1 {
			t.Fatalf("%q: %d calls", tt.args, len(*calls))
		}
		got := (*calls)[0]
		tt.want.auth = "Bearer sga_fromenv"
		if got != tt.want {
			t.Errorf("%q:\n got %+v\nwant %+v", tt.args, got, tt.want)
		}
	}

	// -key-file wins over the environment; -addr over SPENDCTL_ADDR.
	srv, calls := fakeAdmin(t, http.StatusOK)
	env := map[string]string{"SPENDCTL_ADDR": "http://127.0.0.1:1", "SPENDCTL_ADMIN_KEY": "sga_fromenv"}
	if err := run(t.Context(), []string{"-addr", srv.URL, "-key-file", keyFile, "mandates", "list"},
		func(k string) string { return env[k] }, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if (*calls)[0].auth != "Bearer sga_fromfile" {
		t.Fatalf("auth = %q", (*calls)[0].auth)
	}

	// Policy from stdin.
	srv, calls = fakeAdmin(t, http.StatusOK)
	env = map[string]string{"SPENDCTL_ADDR": srv.URL, "SPENDCTL_ADMIN_KEY": "k"}
	if err := run(t.Context(), []string{"policy", "set", "-agent", id, "-file", "-"}, func(k string) string { return env[k] },
		strings.NewReader(`{"daily_max":"5"}`), io.Discard); err != nil {
		t.Fatal(err)
	}
	if (*calls)[0].body != `{"daily_max":"5"}` {
		t.Fatalf("stdin body = %q", (*calls)[0].body)
	}
}

func TestErrors(t *testing.T) {
	srv, _ := fakeAdmin(t, http.StatusForbidden)
	env := map[string]string{"SPENDCTL_ADDR": srv.URL, "SPENDCTL_ADMIN_KEY": "sgk_agentkey"}
	getenv := func(k string) string { return env[k] }
	err := run(t.Context(), []string{"mandates", "list"}, getenv, nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "403 forbidden") || strings.Contains(err.Error(), "sgk_agentkey") {
		t.Fatalf("403 err = %v", err)
	}
	for _, tt := range []struct {
		args []string
		env  map[string]string
		want string
	}{
		{nil, env, "usage"},
		{[]string{"mandates"}, env, "usage"},
		{[]string{"bogus"}, env, "unknown command"},
		{[]string{"mandates", "approve"}, env, "-id is required"},
		{[]string{"mandates", "approve", "-id", "x"}, env, "not a UUID"},
		{[]string{"agent", "create"}, env, "-name is required"},
		{[]string{"policy", "set", "-agent", "8a0d4b9e-3c1f-4c55-9f5a-2b9a6f0c1d22"}, env, "-file is required"},
		{[]string{"policy", "set", "-agent", "8a0d4b9e-3c1f-4c55-9f5a-2b9a6f0c1d22", "-file", "-"}, env, "not valid JSON"},
		{[]string{"budget", "-agent", "8a0d4b9e-3c1f-4c55-9f5a-2b9a6f0c1d22", "-date", "today"}, env, "YYYY-MM-DD"},
		{[]string{"mandates", "list"}, map[string]string{"SPENDCTL_ADDR": srv.URL}, "no admin key"},
		{[]string{"mandates", "list", "extra"}, env, "unexpected arguments"},
	} {
		err := run(t.Context(), tt.args, func(k string) string { return tt.env[k] }, strings.NewReader("{"), io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: err = %v, want %q", tt.args, err, tt.want)
		}
	}
}
