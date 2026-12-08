# ADR-0002: Buyer-side gateway; off-chain vs onchain spend enforcement

Status: accepted · 2026-12-08

## Context
In x402 the seller picks the facilitator, so policy enforced at a facilitator does not protect the buyer. Polygon OMS enforces agent limits onchain with a smart wallet. A custodial off-chain gateway holds the agent's signing key.

## Decision
Enforce policy on the buyer side, before signing, in a gateway that owns the agent's key (custodial, MVP). Treat the gateway as the accounting, reconciliation and audit layer plus fast off-chain policy. Record onchain enforcement (smart-account session keys, ERC-7710) as the complementary model, evaluated in ADR-0005 (policy, I3).

## Consequences
- Gateway key compromise is the main risk; mitigated by narrow signer API (`SignIntent(intentID)`), budgets, and a later KMS/separate-process signer.
- The ledger is independently checked against the chain (I4).
