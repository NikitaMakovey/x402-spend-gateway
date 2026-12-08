# Threat model

Living document: each iteration adds the threats it closes, each linked to a test or ADR.

| Threat | Mitigation | Test / ADR | Iteration |
|---|---|---|---|
| Replay of a signed authorization | onchain: EIP-3009 nonce consumed (`authorizationState`); gateway: `UNIQUE(from, nonce)`, nonce persisted before signing | onchain: `test/e2e` `TestExactPaymentSettlesOnchain/replay_rejected`; gateway: pending (I2) | I1/I2 |
| Double settlement / double post | post only on `authorizationState@finalized`, unique `external_ref` | — | I2 |
| Seller sets a huge `maxTimeoutSeconds` (long-lived signature) | demo agent: `MaxTimeoutPolicy` refuses `maxTimeoutSeconds` > 300 s; gateway: policy `max_window` cap, gateway computes `validBefore` | `examples/agent` `TestMaxTimeoutPolicy`; gateway: pending (I2) | I1/I2 |
| Seller supplies a forged EIP-712 domain / asset | pinned `(network, asset, domain)` allowlist in `internal/config`; agent signs only when `extra.name/version` equal it | `config_test.go`, `examples/agent` `TestPinnedDomainPolicy`, `test/e2e` `TestAgentRefusesUnpinnedDomain` | I0/I1/I2 |
| Seller switches the transfer method (`extra.assetTransferMethod: "permit2"`, non-authorization `paymentFlow`) so the agent signs Permit2 / EIP-2612 / approve data outside the pinned domain | agent refuses any method other than EIP-3009 and any flow other than `authorization` | `examples/agent` `TestPinnedDomainPolicy` (permit2, upfront, escrow rows) | I1 |
| Payment payload altered in flight (value, payee, signer, validity, signature) | facilitator verification + onchain EIP-3009 checks | `test/e2e` `TestTamperedPaymentRejected`, `internal/testchain` `TestTransferWithAuthorizationRejections` | I1 |
| Limit bypass by rotating `payTo` | counterparty = resource origin, pinned `payTo` set per origin | — | I3 |
| Price changed after mandate approval | mandate binds `requirements_hash` | — | I3 |
| SSRF via egress proxy | HTTPS only, block private/link-local after resolve, no redirects | — | I2 |
| Agent key compromise | agent key cannot reach admin API, budgets bound blast radius | — | I3 |
| Finality stall (milestones halt) | cursor never regresses, alert on stalled `finalized` | — | I4 |
| Off-chain vs onchain enforcement | see ADR-0002 | ADR-0002 | I0 |
