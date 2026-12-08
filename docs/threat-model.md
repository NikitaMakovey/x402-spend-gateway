# Threat model

Living document: each iteration adds the threats it closes, each linked to a test or ADR.

| Threat | Mitigation | Test / ADR | Iteration |
|---|---|---|---|
| Replay of a signed authorization | `UNIQUE(from, nonce)`, nonce persisted before signing | — | I2 |
| Double settlement / double post | post only on `authorizationState@finalized`, unique `external_ref` | — | I2 |
| Seller sets a huge `maxTimeoutSeconds` (long-lived signature) | policy `max_window` cap; gateway computes `validBefore` | — | I2 |
| Seller supplies a forged EIP-712 domain / asset | pinned `(network, asset, domain)` allowlist in `internal/config` | `config_test.go` | I0/I2 |
| Limit bypass by rotating `payTo` | counterparty = resource origin, pinned `payTo` set per origin | — | I3 |
| Price changed after mandate approval | mandate binds `requirements_hash` | — | I3 |
| SSRF via egress proxy | HTTPS only, block private/link-local after resolve, no redirects | — | I2 |
| Agent key compromise | agent key cannot reach admin API, budgets bound blast radius | — | I3 |
| Finality stall (milestones halt) | cursor never regresses, alert on stalled `finalized` | — | I4 |
| Off-chain vs onchain enforcement | see ADR-0002 | ADR-0002 | I0 |
