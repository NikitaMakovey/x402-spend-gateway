// Command seller runs the demo x402 resource server (GET /paid).
//
// Defaults target Polygon Amoy and the Polygon facilitator:
//
//	PAY_TO=0xYourAddress go run ./examples/seller/cmd/seller
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	x402http "github.com/x402-foundation/x402/go/v2/http"

	"github.com/NikitaMakovey/x402-spend-gateway/examples/seller"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("seller stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	addr := flag.String("addr", env("SELLER_ADDR", ":4021"), "listen address")
	network := flag.String("network", env("NETWORK", string(config.PolygonAmoy)), "CAIP-2 network")
	asset := flag.String("asset", env("ASSET", ""), "token address (default: first allowlisted asset on the network)")
	payTo := flag.String("pay-to", env("PAY_TO", ""), "recipient address (required)")
	amount := flag.String("amount", env("PRICE_UNITS", "10000"), "price in atomic units (10000 = 0.01 USDC)")
	facilitatorURL := flag.String("facilitator", env("FACILITATOR_URL", "https://x402-amoy.polygon.technology"), "facilitator base URL")
	flag.Parse()

	a, ok := config.LookupAsset(config.Network(*network), *asset)
	if !ok {
		return fmt.Errorf("asset %q on %s is not in the allowlist", *asset, *network)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	h, err := seller.NewHandler(initCtx, seller.Config{
		Asset:       a,
		PayTo:       *payTo,
		Amount:      *amount,
		Facilitator: x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: *facilitatorURL}),
	})
	if err != nil {
		return err
	}

	srv := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", *addr, "network", a.Network, "asset", a.Address, "price_units", *amount, "facilitator", *facilitatorURL)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	return srv.Shutdown(shutdownCtx)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
