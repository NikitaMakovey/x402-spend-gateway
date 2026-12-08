package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const key = "sgk_MAINTESTmaintestMAINTESTmaintestMAINTEST00"

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestBuild(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	file := filepath.Join(t.TempDir(), "agent.key")
	if err := os.WriteFile(file, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args []string
		env  map[string]string
		ok   bool
	}{
		"env key, default URL":    {nil, map[string]string{"SPENDGATE_AGENT_KEY": key}, true},
		"key file from env":       {nil, map[string]string{"SPENDGATE_AGENT_KEY_FILE": file}, true},
		"key file flag":           {[]string{"-key-file", file}, nil, true},
		"admin key refused":       {nil, map[string]string{"SPENDGATE_AGENT_KEY": "sga_ADMINadminADMINadminADMIN0"}, false},
		"malformed key refused":   {nil, map[string]string{"SPENDGATE_AGENT_KEY": `"`}, false},
		"remote http refused":     {[]string{"-gateway", "http://gw.example:8080"}, map[string]string{"SPENDGATE_AGENT_KEY": key}, false},
		"remote http with opt-in": {[]string{"-gateway", "http://gw.example:8080", "-allow-insecure-http"}, map[string]string{"SPENDGATE_AGENT_KEY": key}, true},
		"no key":                  {nil, nil, false},
		"missing key file":        {[]string{"-key-file", file + ".nope"}, nil, false},
		"unknown flag":            {[]string{"-admin-key", key}, map[string]string{"SPENDGATE_AGENT_KEY": key}, false},
		"stray args":              {[]string{"approve"}, map[string]string{"SPENDGATE_AGENT_KEY": key}, false},
	} {
		srv, err := build(c.args, env(c.env), log)
		if (err == nil) != c.ok || (err == nil) != (srv != nil) {
			t.Errorf("%s: err = %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), key) {
			t.Errorf("%s: error leaks the key: %v", name, err)
		}
	}
}

// The gateway URL: -gateway, else SPENDGATE_GATEWAY_URL, else GATEWAY_URL,
// else the default.
func TestConfigGatewayURLPrecedence(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		env  map[string]string
		want string
	}{
		"default":               {nil, nil, DefaultGatewayURL},
		"GATEWAY_URL":           {nil, map[string]string{"GATEWAY_URL": "https://a.example"}, "https://a.example"},
		"SPENDGATE_ wins":       {nil, map[string]string{"GATEWAY_URL": "https://a.example", "SPENDGATE_GATEWAY_URL": "https://b.example"}, "https://b.example"},
		"flag wins over both":   {[]string{"-gateway", "https://c.example"}, map[string]string{"GATEWAY_URL": "https://a.example", "SPENDGATE_GATEWAY_URL": "https://b.example"}, "https://c.example"},
		"flag wins over legacy": {[]string{"-gateway", "https://c.example"}, map[string]string{"GATEWAY_URL": "https://a.example"}, "https://c.example"},
	} {
		env := map[string]string{"SPENDGATE_AGENT_KEY": key}
		for k, v := range c.env {
			env[k] = v
		}
		cfg, err := config(c.args, func(k string) string { return env[k] })
		if err != nil || cfg.GatewayURL != c.want || string(cfg.APIKey) != key {
			t.Errorf("%s: gateway %q, err %v; want %q", name, cfg.GatewayURL, err, c.want)
		}
	}
}
