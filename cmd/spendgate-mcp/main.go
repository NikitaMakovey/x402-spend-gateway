// Command spendgate-mcp is an MCP server over stdio for agents (e.g. Claude
// Code) that pay through the spend gateway. It is a client of the gateway's
// agent API with one agent key; it never holds an admin key, and none of its
// tools (pay, get_budget, request_mandate) can approve a mandate.
//
//	spendgate-mcp [-gateway URL] [-key-file FILE] [-max-body N] [-allow-insecure-http]
//
// Environment (a flag wins over its variable):
//   - SPENDGATE_GATEWAY_URL, else GATEWAY_URL: agent API base URL, default
//     http://127.0.0.1:8080. Plain http is accepted for a loopback host only,
//     unless -allow-insecure-http.
//   - SPENDGATE_AGENT_KEY_FILE: file holding the agent key (mode 0600;
//     preferred), or
//   - SPENDGATE_AGENT_KEY: the agent key itself. It stays readable in the
//     process's initial environment (/proc/<pid>/environ, ps eww) for the
//     same user and root for as long as the server runs.
//
// The key is never printed. Stdout carries the MCP protocol; diagnostics go
// to stderr.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/mcpserver"
)

// DefaultGatewayURL is the gateway's default agent listener.
const DefaultGatewayURL = "http://127.0.0.1:8080"

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	srv, err := build(os.Args[1:], os.Getenv, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "spendgate-mcp:", err)
		os.Exit(2)
	}
	// The key is in the server now. Unsetenv only hides it from later
	// Getenv calls and from child processes (there are none): the initial
	// environment the kernel exposes (/proc/<pid>/environ, ps eww) keeps it
	// for the life of the process. Use SPENDGATE_AGENT_KEY_FILE instead.
	_ = os.Unsetenv("SPENDGATE_AGENT_KEY")
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "spendgate-mcp:", err)
		os.Exit(1)
	}
}

func build(args []string, getenv func(string) string, logger *slog.Logger) (*mcp.Server, error) {
	cfg, err := config(args, getenv)
	if err != nil {
		return nil, err
	}
	cfg.Log = logger
	return mcpserver.New(cfg)
}

// config reads the flags and the environment. A flag wins over its
// variable; SPENDGATE_GATEWAY_URL wins over GATEWAY_URL.
func config(args []string, getenv func(string) string) (mcpserver.Config, error) {
	fs := flag.NewFlagSet("spendgate-mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	gateway := fs.String("gateway", or(getenv("SPENDGATE_GATEWAY_URL"), getenv("GATEWAY_URL"), DefaultGatewayURL), "gateway agent API base URL")
	keyFile := fs.String("key-file", getenv("SPENDGATE_AGENT_KEY_FILE"), "file holding the agent API key")
	maxBody := fs.Int("max-body", mcpserver.DefaultMaxBodyBytes, "bytes of the seller's body shown in a pay result")
	insecure := fs.Bool("allow-insecure-http", false, "allow a plain-http gateway on a non-loopback host")
	if err := fs.Parse(args); err != nil {
		return mcpserver.Config{}, fmt.Errorf("%w (flags: -gateway, -key-file, -max-body, -allow-insecure-http)", err)
	}
	if fs.NArg() > 0 {
		return mcpserver.Config{}, fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	key, err := mcpserver.LoadAPIKey(*keyFile, getenv("SPENDGATE_AGENT_KEY"))
	if err != nil {
		return mcpserver.Config{}, err
	}
	return mcpserver.Config{
		GatewayURL: *gateway, APIKey: key, AllowInsecureHTTP: *insecure, MaxBodyBytes: *maxBody, Version: version,
	}, nil
}

func or(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
