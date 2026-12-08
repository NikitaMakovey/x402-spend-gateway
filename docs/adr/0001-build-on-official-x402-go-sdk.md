# ADR-0001: Build on the official x402 Go SDK

Status: accepted · 2026-12-08

## Context
`github.com/x402-foundation/x402/go/v2` already implements x402 v2 types, the HTTP transport (`PAYMENT-REQUIRED` / `PAYMENT-SIGNATURE` / `PAYMENT-RESPONSE`), the `exact` EVM scheme with EIP-3009 verification (EOA/1271/6492, balance and `authorizationState` checks, simulation), a facilitator, client hooks and an MCP package. Reimplementing the facilitator would duplicate upstream code.

## Decision
Depend on the SDK, pinned to an exact version (v2.33.0), and build what it lacks on the buyer side: multi-period and per-counterparty budgets, mandates, ledger, idempotency, reconciliation. Use a custom `exact` client on top of the SDK's EIP-712 helpers so nonce and validity window are generated and persisted by the gateway before signing. Contribute gaps upstream (e.g. Amoy default asset for v2).

## Consequences
- Upgrades are deliberate (SDK releases roughly weekly).
- An own facilitator is a stretch goal, not core scope.
