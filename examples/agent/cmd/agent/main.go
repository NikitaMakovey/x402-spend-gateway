// Command agent fetches an x402-protected URL, paying with the EVM `exact`
// scheme, and prints the settlement from PAYMENT-RESPONSE.
//
// It pays only on -network (Polygon Amoy by default): the allowlist is cut
// down to that network, so a seller asking for mainnet USDC gets nothing
// unless -network eip155:137 is passed explicitly.
//
//	AGENT_PRIVATE_KEY=0x... go run ./examples/agent/cmd/agent -url http://localhost:4021/paid
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/NikitaMakovey/x402-spend-gateway/examples/agent"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "agent:", err)
		os.Exit(1)
	}
}

func run() error {
	url := flag.String("url", "http://localhost:4021/paid", "paid resource URL")
	maxUnits := flag.String("max", "10000", "per-payment cap in atomic units (10000 = 0.01 USDC)")
	timeout := flag.Duration("timeout", 2*time.Minute, "overall timeout")
	network := flag.String("network", string(config.PolygonAmoy), "the only CAIP-2 network the agent pays on")
	maxWindow := flag.Int("max-timeout", agent.DefaultMaxTimeoutSeconds, "longest signature validity (seller maxTimeoutSeconds) accepted, seconds")
	flag.Parse()

	var allow config.Allowlist
	for _, a := range config.DefaultAssets {
		if a.Network == config.Network(*network) {
			allow = append(allow, a)
		}
	}
	if len(allow) == 0 {
		return fmt.Errorf("network %q has no allowlisted asset", *network)
	}

	key := os.Getenv("AGENT_PRIVATE_KEY")
	if key == "" {
		return errors.New("AGENT_PRIVATE_KEY is not set")
	}
	a, err := agent.New(agent.Config{
		PrivateKey:          key,
		Allowlist:           allow,
		MaxAmountPerPayment: *maxUnits,
		MaxTimeoutSeconds:   *maxWindow,
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	res, err := a.Get(ctx, *url)
	if err != nil {
		return err
	}
	fmt.Printf("payer:  %s\nstatus: %d\nbody:   %s\n", a.Address, res.Status, res.Body)
	if res.Settlement == nil {
		return errors.New("no PAYMENT-RESPONSE header")
	}
	out, err := json.MarshalIndent(res.Settlement, "", "  ")
	if err != nil {
		return err
	}
	fmt.Printf("settlement:\n%s\n", out)
	if !res.Settlement.Success {
		return fmt.Errorf("settlement failed: %s", res.Settlement.ErrorReason)
	}
	return nil
}
