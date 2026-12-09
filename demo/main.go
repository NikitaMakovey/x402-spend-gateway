// Command demo is the narrated money-invariants demo behind `make demo`
// (scripts/demo.sh starts the stack and runs it).
//
//	demo             run the four scenarios against the stack and print a PASS line per checked invariant
//	demo gateway     the spend gateway child process (started and kill -9'd by the narrator)
//
// The stack is deploy/e2e-batch (anvil with MockUSDC3009 and the official
// batch-settlement contracts, Postgres, the Rust hub), all on loopback, no
// public network. The narrator adds, in its own process, two exact sellers
// (examples/seller) and the x402 SDK exact facilitator with a local signer
// that settles on anvil, and runs the gateway as a separate process wired
// as `spendgate serve` wires it.
//
// Scenarios:
//
//  1. 100 concurrent paid requests against a budget for 5: 0 overspend.
//  2. kill -9 of the gateway with 20 payments in flight (at least 8 of them
//     signed), restart, retries with the same Idempotency-Keys: every key
//     gets a final answer that matches its intent; no duplicate intents,
//     holds, nonces or transfers; every intent ends settled or voided, a
//     signed one voided only after validBefore; a late seller replaying
//     every stored signature onchain gets a revert for each.
//  3. 1000 paid requests over batch-settlement to the Rust hub: one claim
//     transaction, books == hub == chain.
//  4. Recon is clean, then catches a transfer made with the agent key
//     outside the gateway, and a tampered balance projection.
//
// Environment: DEMO_RPC_URL, DEMO_DATABASE_URL (the stack's Postgres; a
// fresh database is created on it), DEMO_HUB_URL, DEMO_HUB_ADMIN_URL,
// DEMO_HUB_ADMIN_TOKEN, DEMO_GATEWAY_ADDR, DEMO_OUT (logs and the generated
// agent keys), DEMO_VOUCHERS (default 1000), DEMO_PACE (pause after each
// PASS, e.g. 1s for a recording).
//
// Demo only: the agent keys are generated per run and written to DEMO_OUT,
// egress allows plain HTTP to loopback, and the chain is a throwaway anvil.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "gateway" {
		if err := runGateway(); err != nil {
			fmt.Fprintln(os.Stderr, "demo gateway:", err)
			os.Exit(1)
		}
		return
	}
	os.Exit(runDemo())
}

func runDemo() (code int) {
	pace, err := time.ParseDuration(envOr("DEMO_PACE", "0s"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "demo: DEMO_PACE:", err)
		return 2
	}
	vouchers, err := strconv.Atoi(envOr("DEMO_VOUCHERS", "1000"))
	if err != nil || vouchers < 1 || int64(vouchers)*price > batchDeposit {
		fmt.Fprintf(os.Stderr, "demo: DEMO_VOUCHERS must be 1..%d\n", batchDeposit/price)
		return 2
	}
	u := newUI(pace)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s := &stack{u: u}
	defer s.close()
	defer func() {
		if r := recover(); r != nil {
			if r != errFailed { //nolint:errorlint // sentinel passed through panic, compared by identity
				panic(r)
			}
			fmt.Printf("\ndemo failed after %s; gateway log: %s/gateway.log\n", u.elapsed(), s.out)
			code = 1
		}
	}()

	u.banner("x402 spend gateway: the money invariants, live",
		"anvil + MockUSDC (EIP-3009) + official batch-settlement contracts + Rust hub, all local",
		"every PASS below is checked against Postgres and the chain, not just printed")
	fmt.Println()
	u.step("setting up")
	if err := s.setup(ctx); err != nil {
		return report(u, err)
	}
	if err := s.waitFunded(ctx); err != nil {
		return report(u, err)
	}
	u.step("gateway (pid %d) at %s: agent API, indexer, finality poller, recovery job; deposits indexed from the chain",
		s.gw.pid(), s.gw.url)
	u.info("(the gateway packages wired as `spendgate serve` wires them, with demo timeouts and loopback egress;")
	u.info(" a separate process of this binary, not the spendgate binary itself)")

	for _, sc := range []func(context.Context) error{
		s.scenarioBurst,
		s.scenarioCrash,
		func(ctx context.Context) error { return s.scenarioBatch(ctx, vouchers) },
		s.scenarioRecon,
	} {
		if err := sc(ctx); err != nil {
			return report(u, err)
		}
	}
	fmt.Println()
	u.banner(fmt.Sprintf("%d checks passed in %s", u.passes, u.elapsed()))
	return 0
}

func report(u *ui, err error) int {
	if errors.Is(err, context.Canceled) {
		fmt.Println("\ndemo interrupted")
		return 130
	}
	fmt.Printf("  %s %v\n", u.paint("1;31", "ERROR"), err)
	return 1
}
