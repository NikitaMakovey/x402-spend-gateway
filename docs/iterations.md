# x402 Spend Gateway: plan review, architecture, iterations, repository name

English translation of the original plan, condensed where the original was verbose (deliberate changes of meaning are marked "update"), with the current status of every iteration. The original (Russian) is kept unchanged in [docs/ru/iterations.md](ru/iterations.md); where the two differ in detail, the code, the ADRs and the CHANGELOG are authoritative.

Date of the plan: 2026-12-08. Protocol facts were checked against the official repository `x402-foundation/x402` (commit `0e6e8c5`, 2026-10-15). Polygon facts were checked with live requests to RPC endpoints and facilitators. Anything that could not be checked is marked **(unverified)**.

**Status (2026-12-09):** I0–I7, R1 and R2 are released (gateway [v0.0.1](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.1)–[v0.0.8](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.8), Rust [v0.0.1](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.1)–[v0.0.2](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.2)); I8 is implemented and becomes v0.1.0. See [§5](#5-iteration-plan) for each iteration.

---

## 1. Verdict

- **Keep the topic, change the framing.** x402 on Polygon is a real, live product. But the plan's centrepiece, "write a Go facilitator: v2 verification, EIP-3009, nonces, gas", already exists in the official Go SDK `github.com/x402-foundation/x402/go/v2`. Rewriting it would duplicate finished code, and a reviewer would notice.
- **New framing: a buyer-side Agent Spend Gateway.** Spending policy, mandates, a double-entry ledger, exactly-once and ledger↔chain reconciliation on top of the SDK. Today the SDK only limits a single payment (`SpendControls`, a $1 cap). It has no daily limits, no per-counterparty limits, no mandates, no ledger and no reconciliation: that is the niche.
- **Policy cannot live in our own facilitator.** The seller chooses the facilitator, so the agent's limits must live on the buyer side, before signing.
- **Rust: implement the official `batch-settlement` scheme, not a home-made channel.** Polygon is hiring a Senior Rust Engineer "Agglayer + paychannels", applications close **2027-01-05**. Hence: apply this week, and run Rust in parallel with Go instead of in weeks 6–10.
- **Cut:** our own facilitator (moved to stretch), MCP as the centre of the demo (kept as a thin layer), the aggkit PR (explicitly deferred).
- **The schedule is realistic at 15–20 h/week** if every iteration is budgeted at about twice a "full week" and nothing large is planned for the 24 Dec – 2 Jan holidays.

---

## 2. What the original plan got right, and what to fix

### Right
- The topic matches Polygon's product. Facilitators `https://x402.polygon.technology` (`eip155:137`) and `https://x402-amoy.polygon.technology` (`eip155:80002`) are live. There is an Agent CLI with `x402-pay`. OMS spend controls were announced on 2026-10-21 (secondary source).
- A ledger, idempotency, chain reconciliation and observability show ETL and backend experience better than "yet another contract".
- A threat model and p50/p99 measurements set the project apart from pet projects.
- "Check the official Go code first" was correct, and the Go implementation was indeed there.

### Fix (facts)

| Plan's claim | Reality | Decision |
|---|---|---|
| "A Coinbase and Cloudflare protocol" | The repository moved to `github.com/x402-foundation/x402` (Linux Foundation, Apache-2.0); `coinbase/x402` is now a dev fork. | Reference the foundation. |
| Write a Go facilitator: verify v2, EIP-3009, nonces, gas | The SDK already has it: `X402Facilitator`, `mechanisms/evm/exact/facilitator/eip3009.go` (EOA/1271/6492, Multicall `authorizationState`+`balanceOf`, simulation), `PendingSettlementStore`, hooks with `Abort`. | Build **on top of** the SDK at a pinned version. Our own facilitator goes to stretch. |
| "MCP is your AI angle" | `go/mcp` exists in the SDK (checked: `client.go`, `server.go`). It is seller-side (paid MCP tools) and auto-payment. | Keep only a thin wallet/budget tool layer (`pay`, `get_budget`, `request_mandate`), not the focus of the demo. |
| Agent limits as a novelty | `SpendControls{MaxAmountPerPayment, AllowedAssets}` acts on one payment only. The client has `BeforePaymentCreationHook` with `Abort/Reason` (checked). | Build daily, per-counterparty, allowlist and mandate limits ourselves. Drop the upstream "SpendPolicy interface" idea: the hook exists. |
| "A post on reorgs on Polygon PoS" | Since Heimdall v2 milestones, finality takes 2–5 s; in a spot check `finalized` trailed by one block. The real failure mode is a milestone stall (September 2025, 10–15 minutes, then a hard fork). | Post: "Finality, milestone stalls and ledger↔chain reconciliation on Polygon PoS", with **our own data** from a read-only mainnet indexer. (Update: the data comes from the read-only `cmd/finality-probe`.) |
| OMS "agent payments with limits" | In OMS the limits are enforced **onchain** by a smart wallet and the agent cannot raise them (secondary source, stablecoininsider). | ADR-0002 compares off-chain and onchain enforcement. The gateway is positioned as the accounting, reconciliation and audit layer plus fast off-chain policy. |
| A Rust payment channel "of our own design" | The foundation's repository already has the `batch-settlement` scheme: spec, `x402BatchSettlement.sol`, Go code. The contract address is a CREATE2 constant `0x4020074e9dF2ce1deE5A9C1b5c3f541D02a10003` (checked in `constants.go`). | Rust implements the **official** spec; compatibility is checked with test vectors from the Go client. |
| 12-week plan, Rust in weeks 6–10 | The paychannels role closes 2027-01-05. | Apply before 15 Dec; R1 runs in parallel with I1–I2. |

### Design holes found in review (all accepted)
1. **The seller sets the `validBefore` window.** The SDK computes `validBefore = now + requirements.MaxTimeoutSeconds` (`exact/client/scheme.go:264`, checked); with `maxTimeoutSeconds` = 30 days the signature lives a month. Fix: a hard cap of 120–300 s in policy, the window computed by us, respecting the facilitator's minimum `validBefore ≥ now+6s`.
2. **The SDK generates the nonce** (`evm.CreateNonce()`), and `PaymentCreationContext` only exposes `SelectedRequirements` (checked), so the nonce cannot be written in the same transaction as the hold through `X402Client`. Fix: our own `exact` client (`SchemeNetworkClient`) on the SDK's EIP-712 helpers; typed data built from the intent row, nonce written **before** signing.
3. **The seller sends the signing parameters** (`asset`, `extra.name/version`, `network`). Fix: an allowlist of `(network, asset)` and the EIP-712 domain from our config (Amoy `"USDC"/"2"`, mainnet `"USD Coin"/"2"`); a mismatch is refused.
4. **A per-`payTo` limit is bypassed by changing the address.** The counterparty is the resource's `origin`; each allowlisted origin pins its allowed `payTo` list, and `resource.url` must equal the URL actually requested.
5. **SSRF and MITM in the egress proxy.** Refuse private and link-local addresses after resolution, HTTPS only, no redirects (or re-check every hop), admin API on a separate listener.
6. **The ledger conflated the limit with money, and post was modelled as `payable`.** Post TigerBeetle-style: `held → expense:{origin}`. The ledger models funds; the budget is a projection. Added the `wallet_balance_drift` discrepancy.
7. **A temporary "post on `PAYMENT-RESPONSE`" in I2** contradicted the invariants. Fix: a small `authorizationState(from, nonce)` poller on the `finalized` block from the start.
8. **Void condition:** `finalized.timestamp ≥ validBefore` **and** `authorizationState == false`, plus `cancelAuthorization` for early cancellation (state `cancelling`).
9. **A mandate approves normalized requirements:** hash, `max_amount`, `origin`, `payTo`, `expires_at`. If the seller changes terms after approval, a new mandate is needed. Only the admin API can approve; MCP cannot.
10. **Batch-settlement breaks "hold = price".** A separate ADR on channel accounting before R2 (§4).

### Rejected or softened
- **"All of MCP to stretch."** Rejected: MCP is the candidate's AI angle and costs 1–2 days (stdio, 3 tools), but the demo is built on the money invariants.
- **"Smart-account session keys already in I3."** Rejected on scope: an ADR comparison in I3, ERC-7710/session keys in stretch.
- **"Signer as a separate process from day one."** Softened: in the MVP a `signer` package with a narrow `SignIntent(intentID)` API that re-reads the intent from the DB. A separate process is stretch; the interface boundary is ready.
- **"Rust is the core of the project."** Rejected as a priority inversion: Go Payments stays the main target, the Rust role is a bonus, R1 and R2 run in parallel.

---

## 3. Go and Rust

| Component | Language | Why |
|---|---|---|
| Spend gateway (egress proxy, intents, state machine) | **Go** | Official SDK, the payment backend's language, the candidate's strength |
| Policy engine and mandates | **Go** | On the hot path, one Postgres transaction with the ledger |
| Ledger (double-entry) and idempotency | **Go** (pgx v5, goose) | Transactions, constraints, regulated-domain experience |
| Finality poller, indexer, reconciliation | **Go** (go-ethereum) | A direct continuation of ETL experience |
| MCP (thin layer) | **Go** (`modelcontextprotocol/go-sdk` v1.x) | One binary over the gateway API |
| **batch-settlement verifier and hub** | **Rust** (alloy 2.x, axum, tokio) | Matches the paychannels role: off-chain verification, balance accounting, onchain settlement, proptest, fuzzing, benchmarks. x402-rs has only `exact`, so this is a real gap and an upstream candidate |
| Contract | **No Solidity of our own** | The official `x402BatchSettlement.sol` at its CREATE2 address |

Go and Rust talk **through the x402 protocol**, no custom gRPC: the Go gateway is a `batch-settlement` client through the Go SDK, the Rust hub is the seller and facilitator. Two independent implementations interoperating is a strong argument. Not done in Rust: a verifier through cgo/FFI, or a copy of x402-rs's `exact`.

**Repositories.** Rust lives in a **separate** repository (created in R1) with its own README, CI badge, benchmarks and x402-rs-compatible naming, so the Rust signal is not buried in a Go project. The two are tied by an e2e test through the hub's docker image.

---

## 4. Architecture

### Diagram
```
            ┌──────────────── buyer side (this product) ───────────────┐
 Agent ───► │ MCP (stdio) ──┐                                           │
 (Claude)   │ HTTP egress ──┴► Spend Gateway                            │
            │   ├ authn: agent API key  (admin API: own port/key)       │
            │   ├ egress guard: HTTPS-only, anti-SSRF, no redirects     │
            │   ├ Policy engine ── Mandates (human approve via admin)   │
            │   ├ Intent state machine + Idempotency-Key                │
            │   ├ exact client (ours, on the SDK's EIP-712 helpers)     │
            │   ├ batch-settlement client (SDK) ── channel accounting   │
            │   ├ Signer.SignIntent(intent_id) (keystore → KMS iface)   │
            │   └ Ledger (Postgres, double-entry, hold/post/void)       │
            │ Finality poller (authorizationState@finalized) → post/void│
            │ Indexer (finalized) ─► Reconciler ─► recon_discrepancies  │
            └───────────────────────┬───────────────────────────────────┘
                                    │ PAYMENT-SIGNATURE (x402 v2)
 Resource server (demo seller, SDK http/nethttp middleware)
                                    │ /verify /settle
 Facilitator: Polygon Amoy (exact) │ Rust hub (batch-settlement, own repo)
                                    │
 Polygon Amoy / anvil: USDC FiatToken v2 (EIP-3009), x402BatchSettlement
```

### The `exact` flow
1. The agent sends `GET https://seller/x` to the gateway with its agent key and an `Idempotency-Key`.
2. The egress guard checks the scheme, the IP after resolution and the origin allowlist.
3. The seller answers `402` + `PAYMENT-REQUIRED`. The gateway normalizes `accepts[]` and drops everything outside the `(network, asset)` allowlist, with an EIP-712 domain different from the config, a `maxTimeoutSeconds` above the cap, or a `payTo` not pinned for the origin.
4. **One database transaction** (lock order: budget → counterparty): `SELECT … FOR UPDATE` the budget row `(agent, UTC day)`; evaluate the policy (per payment, per day, per origin, URL allowlist, mandate threshold); above the threshold create a pending mandate and answer `409 approval_required`; otherwise write the intent (`authorized`, period, policy version), the ledger **hold** and the authorization (`from`, `nonce`, `valid_after`, `valid_before`). **We** generate the nonce and the window.
5. `Signer.SignIntent(intent_id)` re-reads the intent, checks the typed data (`to`, `value`, `verifyingContract`, `chainId`, domain), signs and stores the signature.
6. The gateway retries with `PAYMENT-SIGNATURE`, the intent becomes `submitted`, the response is stored under the idempotency key.
7. The **finality poller** reads `authorizationState(from, nonce)` at `finalized`: `true` → **post** (`held → expense:{origin}`), intent `settled`; `false` and `finalized.timestamp ≥ validBefore` → **void**, intent `voided`.
8. A cancelled mandate or a seller error → `cancelAuthorization`, intent `cancelling`; void once `AuthorizationCanceled` is final. (Not implemented yet, see I3.)
9. The indexer (I4) records `AuthorizationUsed`/`Transfer`; the reconciler looks for `onchain_no_intent`, `posted_not_onchain`, `stuck_submitted`, `wallet_balance_drift` and, for channels, `channel_overclaim`.

### Batch-settlement accounting (ADR-0007, before R2)
- **Deposit:** `wallet → escrow:{channel}`. Not a spend: a separate escrow limit; the daily limit is not reduced.
- **Voucher:** the gateway keeps its own high-water mark of the signed ceiling `max_claimable` per channel and does not trust the seller's `chargedCumulativeAmount`. The hold is the increase of the ceiling; the daily limit counts increases.
- **Claim/settle onchain:** post `escrow → expense:{origin}` for `totalClaimed`.
- **Refund and withdraw** return the rest; the `withdrawDelay` window goes into the threat model.
- **Invariant:** `claimed ≤ signed_ceiling`.

### Invariants (each closed by a test)
| # | Invariant |
|---|---|
| I1 | Every `ledger_transaction` balances **per `(asset, network)`**. Entries are append-only (UPDATE/DELETE revoked; update: implemented as triggers that refuse them, since revoking from `PUBLIC` revokes nothing, ADR-0004) |
| I2 | `spent + held ≤ limit` for every budget, also with 100 concurrent requests |
| I3 | No signature without a hold and a recorded nonce: the nonce is in the DB before the signature |
| I4 | `UNIQUE(from, nonce)`. A retry with the same `Idempotency-Key` returns the same signature; another `request_hash` → 422; a retry after `validBefore` → `expired` |
| I5 | Post only on finalized chain state. `external_ref` is unique |
| I6 | Void only when execution is impossible (`finalized.ts ≥ validBefore` ∧ `authorizationState=false`) or after a finalized cancel |
| I7 | Intent transitions only along the state machine (`UPDATE … WHERE state=$expected`) |
| I8 | The finalized cursor never decreases. The stored finalized block's hash matches the node, or the indexer halts. A finalized head that stalls longer than N seconds raises an alert |
| I9 | An agent key gives no access to the admin API (403). An agent cannot change its own policy |
| I10 | The signed typed data equals the intent in the DB (`to`, `value`, `asset`, `chainId`, domain) |
| I11 | `validBefore − now ≤ policy.max_window` |
| I12 | An intent is never both posted and voided |
| I13 | A channel's ceiling never decreases. The channel's hold equals `ceiling − claimed` |

### Postgres schema (sketch)
The original sketch (tables `agents`, `admin_keys`, `policies`, `budgets`, `counterparty_usage`, `mandates`, `idempotency_keys`, `payment_intents`, `authorizations`, `ledger_accounts`, `ledger_transactions`, `ledger_entries`, `channels`, `chain_blocks`, `chain_events`, `indexer_cursor`, `recon_runs`, `recon_discrepancies`) is in [docs/ru/iterations.md](ru/iterations.md#схема-postgres-набросок). The schema that was built is in `internal/store/migrations` (00001–00008); the deviations from the sketch are listed in ADR-0004, ADR-0006 and ADR-0007. Tables appear in the iteration that needs them.

---

## 5. Iteration plan

Time budget **15–20 h/week**; 24 Dec – 2 Jan counts as half a week. The "can be shown" threshold is after I3 plus MCP, around mid-January. (In practice the iterations were done much faster than this schedule: all of I0–I7, R1 and R2 landed on 2026-12-08/09.)

| Iteration | Planned | Goal | Key DoD | Status |
|---|---|---|---|---|
| **I0** Bootstrap + application | 8–10 Dec | Live repository, application sent | `make test` green in CI, `/healthz`, ADR-0001/0002 | done · [v0.0.1](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.1) |
| **I1** Walking skeleton + upstream | 11–20 Dec | First e2e payment on the SDK | e2e on a local chain: 0.01 USDC agent → seller; draft upstream PR | [~] released · [v0.0.2](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.2); DoD not closed: the draft upstream PR is prepared but not opened |
| **R1** Rust verifier (min) | 11 Dec – 4 Jan, in parallel | Paychannels core | Go client vectors pass the Rust verifier, proptest green | done · [rs v0.0.1](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.1) |
| **I2** Gateway core | 21 Dec – 6 Jan | Proxy, intents, ledger, exactly-once | Idempotency; I1/I3/I4/I5/I6/I10/I11 tested | done · [v0.0.3](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.3) |
| **I3** Policy + mandates | 7–17 Jan | Limits and human approval | 100-goroutine race test with no overspend; "price rose after approve → refused"; 403 on admin | done · [v0.0.4](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.4) |
| **I5** MCP (thin) | 18–20 Jan | The agent pays through the gateway | `InMemoryTransport` test; manual run in Claude Code | done · [v0.0.5](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.5) (manual run pending) |
| **I4** Indexer + reconciliation | 21–31 Jan | Independent check against the chain | 5 discrepancy kinds, unfinalized-staging rollback test, finality-stall test | done · [v0.0.6](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.6) |
| **R2** Rust hub (reduced) | Feb, weeks 1–2 | The fast path | 1000 vouchers → 1 claim tx on anvil, ledger matches | done · [v0.0.7](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.7) + [rs v0.0.2](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.2) |
| **I7** Observability + load + threat model | Feb, week 3 | Numbers | p50/p99 for "many agents" and "one agent", reproduction command | done · [v0.0.8](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.8) |
| **I8** Publication | Feb, week 4 | Packaging | `make demo` offline on anvil from a fresh clone in ≤ 5 min, `v0.1.0`, posts | released [v0.1.0](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.1.0) |

Our own facilitator (former I6) was removed from the main plan and moved to stretch.

### I0. Bootstrap and application (8–10 Dec)
- **Goal.** A live minimal repository and the applications sent.
- **Scope:** `git init -b main`, signed commits (SSH), Apache-2.0; `go.mod` with the SDK pinned (check `go list -m -versions` first; v2.33.x expected, unverified); `cmd/gateway` with `/healthz`; `docker-compose.yml` with Postgres only; Go-only CI (lint and test); ADR-0001 (build on the SDK), ADR-0002 (buyer side, off-chain vs onchain enforcement); a README with a status block and no placeholder directories.
- **Outside the code:** apply for Senior Rust (paychannels) emphasizing Go, ETL and the regulated domain, linking the repository and the plan; list Polygon's open Go/Payments roles in a private `hiring-map`; check `eth_getCode(0x4020074e…0003)` on Amoy; open an issue in x402-rs about implementing `batch-settlement`.
- **DoD.** CI green, `curl /healthz` answers 200, application sent. **Demo.** CI badge. **Risk.** The urge to create "the whole layout at once": directories only arrive with code.
- **Status: done** ([v0.0.1](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.1)). The x402-rs issue was not opened (no upstream issue or PR is opened without the owner's explicit approval).

### I1. Walking skeleton and the first upstream contribution (11–20 Dec)
- **Goal.** An `exact` payment end to end on the SDK.
- **Scope:** `examples/seller` on the SDK's `http/nethttp` with an explicit asset and `extra{name:"USDC",version:"2"}`; `examples/agent` on `X402Client`; CI on a clean local chain with an EIP-3009 token `"USDC"/"2"` and an SDK mock facilitator; a nightly job on an Amoy fork (4 h timebox); a read-only `finalized`/`latest` collector on Polygon mainnet for the post; **upstream:** a draft PR adding the v2 default asset for `eip155:80002` with a test that checks every default asset's `name()/version()` against the chain.
- **DoD.** The local-chain e2e moves 0.01 USDC and checks balances; the PR is open as a draft. Accepted deviations: the local chain is the go-ethereum simulated backend instead of anvil (ADR-0003); no changie fragment (the v2 Amoy entry is already on upstream `main`, and the PR only changes tests, which upstream `go/CONTRIBUTING.md` exempts).
- **Demo (non-blocking).** A manual run on Amoy through the Polygon facilitator, tx hash in the README. **Risk.** Amoy faucet or RPC down; use `polygon-amoy-bor-rpc.publicnode.com` (`rpc-amoy.polygon.technology` does not serve `eth_call`). **Post 1 (devlog).** "Amoy USDC's EIP-712 domain is "USDC", mainnet's is "USD Coin": why your x402 on Amoy silently fails".
- **Status: released ([v0.0.2](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.2)), DoD not closed** (the draft upstream PR has not been opened):
  - [x] `examples/seller`, `examples/agent` on the SDK; the agent signs only EIP-3009 (Permit2 refused), only with the pinned domain, window ≤ 300 s, on one network (Amoy by default).
  - [x] Local chain in CI: simulated backend + EIP-3009 mock + SDK facilitator (ADR-0003); e2e moves 0.01 USDC, checks balances, `authorizationState`, events, replay and tamper refusals; every onchain refusal of the mock is covered by direct contract calls.
  - [x] `cmd/finality-probe` (CSV, `eth_chainId` check).
  - [ ] Nightly on an Amoy fork: deferred (ADR-0003).
  - [~] Upstream: the v2 `eip155:80002` entry is already on the foundation's `main` (after v2.33.0). The onchain `name()/version()` test is prepared locally (branch `test/evm-default-assets-eip712-onchain`). **The draft PR has not been opened, so I1's DoD is not closed.** A person opens it after a manual run; see [docs/upstream.md](upstream.md).
  - [ ] Amoy demo with a tx hash in the README.

### R1. Rust: batch-settlement verifier, minimal (11 Dec – 4 Jan, 3–5 h/week)
- **Scope:** a separate repository, crates in x402-rs style; alloy `sol!` voucher types exactly per `scheme_batch_settlement_evm.md`; EIP-712 hashing and recovery; per-channel high-water mark, ceiling, monotonicity and replay checks; test vectors signed by the official Go `batch-settlement/client`; proptest on monotonicity.
- **DoD.** All Go vectors pass, proptest with 10k cases green, a README. **Later (after 5 Jan):** cargo-fuzz on the decoder, criterion with a per-core figure, CPU description and command, without a direct comparison to Polygon's 533k.
- **Status: done** — [x402-batch-settlement-rs v0.0.1](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.1): 65 payload vectors + 4 sessions from Go SDK v2.33.0 (sessions checked against the Go resource server), 11 documented divergences, proptest 10k green, CI green.

### I2. Gateway core (21 Dec – 6 Jan)
- **Goal.** An egress proxy with correct money accounting.
- **Scope:** agent API key; egress guard (HTTPS, anti-SSRF, no redirects); requirement normalization and allowlist; `payment_intents` and the state machine; `idempotency_keys` (422 on another hash, `expired` after `validBefore`); our own `exact` client (our nonce and window, nonce written before signing); `signer.SignIntent` with a keystore; ledger hold/post/void with a per-asset balance trigger; the `authorizationState@finalized` poller for post and void; a recovery job for intents with a hold and no signature (sign with the same nonce, or void); threat model updates.
- **DoD:** a property test that a retry with the same key creates no new nonce and no second hold; an unbalanced insert is refused; `maxTimeoutSeconds` above the cap; a foreign domain or asset; SSRF to `169.254.169.254` and localhost; "crashed after hold"; ADR-0004.
- **Status: done** ([v0.0.3](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.3)):
  - [x] Agent key (`Authorization: Bearer` or `X-Agent-Key`, SHA-256, constant-time compare), disabled agent → 403.
  - [x] Egress guard (`internal/egress`): HTTPS on port 443 only (`EGRESS_PORTS`); the IP is checked in `net.Dialer.Control` after resolution (DNS rebinding closed); loopback/private/link-local/metadata/IPv4-mapped and IPv6 outside `2000::/3` blocked; no redirects; timeouts and a body limit; errors without addresses or DNS/TLS details. Instead of a CONNECT proxy, a JSON API `POST /v1/fetch`: through a TLS tunnel the gateway could not see the 402 (README, ADR-0004).
  - [x] Requirement normalization (`internal/requirements`): `exact` only, EIP-3009, pinned domain, `maxTimeoutSeconds` ≤ cap.
  - [x] Intents, state machine, idempotency keys (422 on another hash, 409 in progress; after `validBefore`: `410 authorization_expired` if unsigned, `409 payment_pending` until the poller decides if signed).
  - [x] Own `exact` client: intent + hold + nonce/window + accepted requirement in one transaction, then the signature (I3); the x402 v2 payload is built from the DB with SDK types.
  - [x] `signer.SignIntent` from a key file or keystore (`Key` interface for a KMS); typed data from the DB and the pinned domain (I10); byte-for-byte equal to the SDK's signature.
  - [x] Ledger hold/post/void with database triggers binding them to intents at COMMIT; money transactions in READ COMMITTED (`store.InTx`).
  - [x] Finality poller (`internal/finality`): `eth_call` at the finalized block hash (EIP-1898); post with `external_ref = eip3009:{chainId}:{from}:{nonce}` (I5); void at `finalized.ts ≥ validBefore` (I6).
  - [x] Recovery job: an unsigned hold older than `RECOVERY_AFTER` is voided (void chosen over signing, ADR-0004); it also deletes expired idempotency keys.
  - [x] DoD tests: `TestGatewayRetriesProperty` (rapid), `TestGatewayConcurrentRetriesPayOnce`, `TestGatewayRefusesMaxTimeoutAboveCap`, `TestGatewayRefusesForeignDomainOrAsset`, `TestGatewayEgressGuard`, `TestGatewayCrashAfterHoldResumes`, `TestGatewayCrashAfterHoldRecoveryVoids` and the rest of ADR-0004's crash table; ADR-0004.
  - Not done: per-agent request rate limit on `/v1/fetch`; `cancelAuthorization` and the `cancelling` state; a real paid Amoy demo.

### I3. Policy and mandates (7–17 Jan)
- **Scope:** JSON rules (per payment, per UTC day, per origin with pinned `payTo`, URL allowlist, `max_window`, mandate threshold); policy versions; admin API on a separate port, approve/reject through a CLI; the mandate stores `requirements_hash`, and the policy is re-evaluated on the retry after approval; ADR-0005 (off-chain policy vs session keys and ERC-7710).
- **DoD:** race test with 100 goroutines and 0 overspend; table tests of the rules; "above threshold → pending → approve → payment goes through"; "price rose after approval → new mandate"; "agent key on the admin API → 403"; "changing payTo does not bypass the origin limit". **Risk.** The temptation to write a DSL: stay on JSON.
- **Status: done** ([v0.0.4](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.4)):
  - [x] JSON rules (`internal/policy`) with strict parsing (unknown, differently-cased and repeated keys are errors); the counterparty is the canonical origin of the requested URL; `payTo` must be pinned to the origin; `resource.url` must equal the requested URL; `url_prefixes` match on segment boundaries; no policy → denied.
  - [x] Append-only policy versions, one active. Migration `00005`: policies, budgets, counterparty usage, mandates, admin keys.
  - [x] Budgets are a ledger projection maintained by a trigger in the same transaction (hold → held, post → held to spent, void → release); `CHECK (spent + held <= limit)`; the trigger also re-checks every hold against the active policy (database backstop of I2); `spendgate budgets-reconcile` compares the projection with the ledger.
  - [x] `payments.Reserve`: agent row `FOR SHARE`, budget and counterparty rows `FOR UPDATE`, then the active policy; deny → `403 policy_denied {reason}`; above the threshold → `409 approval_required {mandate_id}` without a hold.
  - [x] Retry after approval with the same `Idempotency-Key`: requirements re-normalized and re-hashed (method and request hash included), amount ≤ `max_amount`, not expired, still allowed; otherwise the mandate is `superseded`. Mandates expire (`MANDATE_TTL`).
  - [x] Admin API on its own listener (`ADMIN_ADDR`); `sga_…` keys stored hashed; agent key → 403 (I9); CLI `cmd/spendctl`; ADR-0005.
  - [x] DoD tests: `TestConcurrentReservationsNeverOverspend` (two waves of 100 on a 104-connection pool), `TestGatewayConcurrentFetchesRespectDailyLimit` (100 concurrent `/v1/fetch`, exactly 5 paid), `TestEvaluate`, `TestGatewayMandateApproveThenPays`, `TestGatewayPriceIncreaseAfterApprove`, `TestGatewayAgentKeyOnAdminAPI`, `TestGatewayPayToRotationDoesNotBypassOriginLimit`, `TestBudgetFollowsHoldPostVoid`, `TestReconcileDetectsDrift`.
  - Not done: the demo GIF (superseded by `make demo`); request rate limit; `cancelAuthorization`; budgets only per UTC day and per asset; operator notifications for new mandates; no per-origin daily approval threshold; on the UTC day of the upgrade to I3, spending made before the upgrade (intents without `period_start`) does not count toward that day's budget (also in the threat model).

### I5. MCP, thin layer (18–20 Jan)
- **Scope.** Tools `pay` (fetch through the gateway), `get_budget`, `request_mandate` (cannot approve), stdio transport, pinned go-sdk. **DoD.** An `InMemoryTransport` test; a manual run in Claude Code where the agent hits the limit and asks for a mandate. **Risk.** Scope creep: Streamable HTTP to stretch.
- **Status: done** ([v0.0.5](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.5)):
  - [x] `cmd/spendgate-mcp` (stdio, go-sdk v1.9.1), a client of the agent API with one agent key, no admin key; typed input/output schemas; `pay` idempotent by a key derived from the request; structured errors (`policy_denied`, `approval_required`, `payment_pending`, …) and `payment_sent` yes/no/maybe; seller content treated as untrusted (control, bidi and tag characters stripped); the API key never appears in results or errors.
  - [x] Tests: in-memory MCP transport against an `httptest` gateway; e2e `TestMCPPayThroughGateway` against the real gateway; `TestGatewayAgentReadEndpoints`.
  - Not done: the manual Claude Code run and GIF; Streamable HTTP; the key file is readable by any process of the same user (residual risk in the threat model).

### I4. Indexer and reconciliation (21–31 Jan)
- **Scope:** an indexer of `AuthorizationUsed`, `AuthorizationCanceled`, `Transfer`; a cursor that only grows and checks the stored finalized block's hash; a two-RPC quorum (nice to have); staging of unfinalized blocks with `parent_hash` checks; a reconciler with `wallet_balance_drift` (`balanceOf@finalized`); JSON report and CLI; ADR-0006 (finality via the `finalized` tag).
- **DoD:** only unfinalized staging is rolled back on a reorg, the ledger does not change; a finality stall through a fake `HeadSource`; one test per discrepancy kind, including an injected one. **Post 2.** Finality and milestone stalls on Polygon PoS, on the probe's data.
- **Status: done** ([v0.0.6](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.6)):
  - [x] Indexer (`internal/indexer`): finalized only, range by range in one transaction each (events, blocks, deposits, intent tx hashes, compare-and-set cursor); log/header hash checks; ranges split on provider refusal.
  - [x] I8: monotonic cursor (database triggers), hash check of the cursor block on every tick (halt on mismatch until restart), the poller follows the indexer's verified cursor, stall and behind alerts (`INDEXER_STALL_AFTER`).
  - [x] Two-RPC quorum (`RPC_URL_QUORUM`); staging of unfinalized blocks (`INDEXER_STAGING`), never read by the ledger.
  - [x] Deposits recorded by the indexer (`ledger.Fund`, `external_ref = chain:{chainId}:{tx}:{logIndex}`).
  - [x] Reconciler (`internal/recon`): `onchain_no_intent`, `posted_not_onchain`, `stuck_submitted`, `amount_mismatch`, `unrecorded_inflow`, `wallet_balance_drift` (`balanceOf@cursor = wallet + held − in_transit + posted_ahead`, ADR-0006); `spendgate recon run|resolve`, `spendgate indexer run`; every run recorded.
  - [x] DoD tests: `TestIndexerStagingReorg` (simulated-backend `Fork` instead of `anvil_reorg`), `TestIndexerDetectsFinalityStall`, `TestIndexerHaltsOnFinalizedHashMismatch`, `TestIndexerQuorum`, `TestCursorMonotonicInDatabase`, and `TestReconcileOnchainNoIntent`, `TestReconcilePostedNotOnchain`, `TestReconcileStuckSubmitted`, `TestReconcileAmountMismatch`, `TestReconcileWalletBalanceDrift`, `TestReconcileUnrecordedInflow`, `TestReconcileGatewayPaymentsClean`.
  - Not done: a one-day reconciliation report on Amoy; logs read from the primary RPC only (the quorum protects heads and the cursor, not log completeness); no re-indexing below the cursor when tokens or agents change; balances by one `eth_call` per wallet (no Multicall3); `cancelAuthorization`. Post 2's probe data: collected in I8 (`docs/blog/finality-draft.md`).

### R2. Rust hub, reduced (February, weeks 1–2)
- **Preconditions.** R1 done, ADR-0007 written. **Scope:** an axum hub as `batch-settlement` seller and facilitator; high-water mark in Postgres, atomic claim with a channel lock; claim through the official contract on anvil (Amoy only if the CREATE2 address has code); the gateway picks `batch-settlement` when offered; `channels` table and deposit/claim/refund postings.
- **DoD:** 1000 vouchers through the gateway → 1 claim tx, the ledger matches, `claimed ≤ signed_ceiling`; proptest on a hub restart between accepting a voucher and the claim. **Stretch:** settle, refund, Amoy, upstream crate in x402-rs. **Risk.** The live Amoy facilitator only announces `exact`, so the e2e runs only with our hub.
- **Status: done** ([v0.0.7](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.7) + [rs v0.0.2](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.2)):
  - [x] The gateway picks `batch-settlement` through the official SDK client when `BATCH_SETTLEMENT_ENABLED` and the agent's policy allow it; reservation (deposit or voucher ceiling) before signing (I3); the whole payload checked against the DB (I10) and stored append-only; one corrective 402 handled; a per-channel lease.
  - [x] Migration `00007`: channels, deposits, vouchers, payloads, channel events; postings deposit/deposit_void/channel_hold/claim/release/refund; triggers for monotonicity, signing within the ceiling, channel/ledger consistency at COMMIT (I13), budget projection and `escrow_max`.
  - [x] Holds on the voucher ceiling increase, not the seller's claimed charge; claims booked only from finalized `Claimed`; separate `escrow_max`, `max_withdraw_delay_s`, `max_channels_per_origin`.
  - [x] Indexer for 6 contract events; recon `channel_overclaim`, `channel_balance_drift`, `channel_unknown_deposit`; contract code check at start.
  - [x] Tests: the official contract on the simulated backend with SDK seller/facilitator, `TestBatchSettlementChannelThroughGateway`, `TestChannelAccountingModel` (rapid), channel and `exact` race against one daily limit, `TestChannelGuards`.
  - [x] Rust hub (`x402-batch-settlement-hub`) and the cross-repo e2e `make e2e-batch`: `TestBatch1000VouchersOneClaim` (1000 paid requests, hub restart after the 500th, exactly 1 claim tx; expense = hub claimed = onchain delta = 10 USDC; recon clean), `TestBatchCorrective402`, `TestHubAsFacilitatorForGoServer`.
  - [x] Review fixes (money, protocol, engineering) with regression tests on both sides.
  - Not done:
    - MCP view of channels;
    - automatic withdraw (initiate/finalize) and on-demand refund;
    - recon does not check `channel_overcharge` (a reported charge above the ceiling); the schema accepts the kind since `00007`, but nothing produces it yet;
    - the `e2e-batch` CI job depends on the `v0.0.2` tag of x402-batch-settlement-rs;
    - hub: a reverted transaction after a reorg is not tracked; **requests served under a deposit that a reorg removed are paid only if the resubmitted deposit is mined again** (while its ERC-3009 window is still open); the reorg handling is checked only on a FakeChain, not on anvil.

### I7. Observability, load, threat model (February, week 3)
- **Scope:** OTel (otelhttp, otelpgx); Prometheus metrics (intents by state, policy denials, finalized lag, discrepancies); Grafana in `deploy/`; k6 against the **gateway** with a mock seller and facilitator in two scenarios (many agents; one agent, the cost of `FOR UPDATE`); a separate ledger throughput figure; a final threat-model pass.
- **DoD.** Both figures in the README with the hardware, the reproduction command and a "mock facilitator" label; every threat references a test or an ADR.
- **Status: done** ([v0.0.8](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.8)):
  - [x] OTel tracing (off by default, standard `OTEL_*`), with span redaction (URLs reduced, queries and fragments removed, no headers) and no trace propagation to sellers.
  - [x] Prometheus `/metrics` on the admin listener (or `METRICS_ADDR`), closed label sets, DB metrics refreshed at most every 10 s.
  - [x] `deploy/observability` (`make obs-up`, `make obs-check`): collector → Jaeger, Prometheus with alert rules for every `ALERT`, Grafana dashboard.
  - [x] Load: `internal/mockfacilitator`, `loadtest/loadenv`, k6 `many`/`one`, `loadtest/ledgerbench`; numbers in the README (M1 Pro laptop, Postgres in Docker Desktop on tmpfs, mock facilitator).
  - [x] Threat model final review, with `test/docs` `TestThreatModelReferencesExist` checking that every cited test exists.
  - Not done: the hold summed the wallet's whole history (363 → 52 postings/s from 0 to 300k deposits) — **fixed in I8**; batch-settlement, finality, indexer and recon not measured under load; no Linux/bare-metal/fsync numbers; `/metrics` unauthenticated (loopback by default); DB metrics are whole-table `GROUP BY`s.

### I8. Publication (February, week 4)
- **Scope:** in the first 10 lines of the README: one sentence about the project, 5 invariants linked to their tests, 2 numbers, links to upstream PR and issue; a 2-minute video on the money invariants (100 concurrent requests and 0 overspend, `kill -9` of the gateway without duplicate postings, the reconciler catching an injected discrepancy, 1000 vouchers and 1 claim); tag `v0.1.0`; everything public in English.
- **DoD.** `make demo` comes up offline on anvil from a fresh clone in ≤ 5 min.
- **Status: released** as [v0.1.0](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.1.0):
  - [x] `make demo` (`scripts/demo.sh`, `demo/`): the narrated demo on anvil + MockUSDC + the official batch-settlement contracts + the Rust hub, the x402 SDK exact facilitator with a local signer, the gateway as a separate process. Four scenarios, 13 PASS lines checked against Postgres and the chain: 100 concurrent requests against a budget for 5 (exactly 5 paid, seller delta = expense); `kill -9` with 20 payments in flight (at least 8 signed), restart and retries (every key answered consistently with its intent; no duplicate intents, holds, nonces or transfers; one post or void per intent; signed intents voided only past `validBefore` on the chain; a late seller's replay of every stored signature reverts); 1000 vouchers → 1 claim transaction (books == hub == chain); recon clean, then catching a transfer made with the agent key outside the gateway and a tampered balance projection. `make demo-down`; `DEMO_OFFLINE=1` enforces no downloads; `docs/demo.tape` for vhs. Measured from a fresh clone: see the README and CHANGELOG.
  - [x] Account balance projection (the I7 deferral): migration `00008`, `ledger_account_balances` maintained by triggers, read by holds and the channel rebalance under the existing locks; overdraft backstop at COMMIT; recon `ledger_projection_drift`.
  - [x] Review hardening: the projection and budget functions run as the owner with `EXECUTE` revoked from `PUBLIC`, their guards refuse writes from another role's trigger (this also closed a pre-existing I3 hole: a role with `UPDATE` on `budgets` could reset spent/held from a temporary table's trigger), every trigger function pins `search_path`; role-based tests; projection rows in the lock order, deadlock victims on the request path retried.
  - [x] README top; this English plan (original in `docs/ru/`); `docs/upstream.md` (prepared, not opened); finality numbers in `docs/blog/finality-draft.md`.
  - [ ] Video: the demo is recording-ready (`DEMO_PACE`, vhs tape); not recorded.
  - [ ] Upstream PR and x402-rs issue: not opened (owner's decision).

**Stretch:** our own facilitator (Postgres `PendingSettlementStore` via write-ahead raw tx, a nonce manager, our own `FacilitatorEvmSigner`), the upstream `storetest.Run` conformance suite for the store interface, the signer as a separate process, KMS, ERC-7710 and session keys, MCP Streamable HTTP, an aggkit PR.

---

## 6. Repository name

| Candidate | Pros | Cons |
|---|---|---|
| `x402-spend-gateway` | Found by "x402", the purpose is obvious, descriptive use like x402-rs | Longish; needs a "not affiliated with the x402 Foundation" disclaimer |
| `x402-agent-gateway` | Has "x402" and "agent" | Sounds like a generic proxy, not spending and accounting |
| `spendgate` | Short, memorable | Not found by x402; availability unchecked |
| `paywarden` | Memorable | Meaning unclear, no x402 |
| `agentledger` | Stresses the ledger | No payment meaning, probably taken |

**Chosen: `x402-spend-gateway`** for the Go repository, binary `spendgate`. Description: "Buyer-side spend gateway for x402 agents: policies, mandates, double-entry ledger, onchain reconciliation (Polygon)". Topics: `x402, polygon, agentic-payments, eip-3009, ledger, golang`. The Rust repository is `x402-batch-settlement-rs`. No "Polygon" or "Coinbase" in the names.

---

## 7. Repository layout at I0

Principle: I0 creates only what works; every other directory arrives with its code and tests. The I0 tree (`go.mod`, `Makefile`, `docker-compose.yml`, `.env.example`, `.golangci.yml`, `LICENSE`, `README.md`, `CONTRIBUTING.md`, CI workflow, `cmd/gateway` with `/healthz`, `internal/config` with the per-network EIP-712 domains, `docs/` with this plan, the threat model and ADR-0001/0002) grew into today's layout: `internal/{gateway,policy,ledger,idempotency,signer,finality,…}` in I2–I3, `examples/` and `test/e2e` in I1, `internal/{indexer,recon}` in I4, `cmd/spendgate-mcp` + `internal/mcpserver` in I5, `deploy/` and `loadtest/` in I7, `demo/` and `scripts/` in I8.

---

## 8. Open questions and risks

| Risk or question | Impact | Mitigation |
|---|---|---|
| Paychannels deadline 2027-01-05 while Rust is still being learned | High | Apply before 15 Dec on the Go experience, R1 in parallel, follow up afterwards. The Rust role is a bonus |
| Is there an open Go/Payments role at Polygon | High | Checked in I0; if not, focus on Payments roles at Polygon and similar companies |
| A custodial off-chain gateway goes against OMS's onchain model | Medium | ADR-0002/0005; positioned as the accounting and reconciliation layer; session keys in stretch |
| The SDK ships about weekly; versions in sources disagree (2.13/2.28/2.33) | Medium | Pin with `go list -m -versions`, upgrade deliberately |
| Amoy instability (RPC, faucet, facilitator) | Medium | CI on a clean local chain; Amoy only for nightly and demos |
| ~~Is `x402BatchSettlement` deployed on Amoy~~ | Closed | Checked 2026-12-08: `eth_getCode` on Amoy returns code |
| Upstream review is out of our hands; the foundation has an AI policy | Low | Draft first, AI disclosure, a CV links the PR, never "merged" |
| 15–20 h/week and holidays | High | Iterations ×2; show after I3+I5 |
| Unverified | — | Agent CLI npm name, OMS details (primary source), whether Polygon's facilitator serves `upto`/`batch-settlement` (`/supported` shows only `exact`), POL faucet, EIP-3009 on mainnet USDC (inferred), anvil `--slots-in-an-epoch` (since verified: with 1, `finalized` = latest − 2 on foundry v1.10.1), alloy 2.x and x402-rs versions |
| The aggkit PR from the original plan | Low | Explicitly deferred |

---

## 9. Sources
- x402 Foundation: https://github.com/x402-foundation/x402 (local clone `0e6e8c5`: `go/client_hooks.go`, `go/mechanisms/evm/exact/client/scheme.go:264`, `go/mechanisms/evm/utils.go:177,333`, `go/mechanisms/evm/default_assets.go:128`, `go/mechanisms/evm/batch-settlement/constants.go:14`, `go/mcp/`, `specs/x402-specification-v2.md`, `specs/schemes/batch-settlement/scheme_batch_settlement_evm.md`)
- https://github.com/coinbase/x402 (dev fork) · https://pkg.go.dev/github.com/x402-foundation/x402/go/v2 · https://github.com/x402-rs/x402-rs
- Polygon x402: https://docs.polygon.technology/payment-services/agentic-payments/x402/intro , …/guides/how-it-works , …/guides/using-polygon-facilitator
- Polygon Agent CLI: https://docs.polygon.technology/payment-services/agentic-payments/polygon-agent-cli
- OMS: https://docs.polygon.technology/oms/overview , https://stablecoininsider.org/polygon-agent-spend-controls/ (secondary)
- Finality: https://docs.polygon.technology/pos/concepts/finality/finality.md , https://docs.polygon.technology/pos/architecture/heimdall_v2/milestones , https://www.theblock.co/news/ecosystems/2025-09-10-polygon-hard-fork-address-finality-bug-transaction-delays-370249
- Amoy USDC: https://developers.circle.com/stablecoins/migrate-from-mumbai-to-amoy-testnet , https://amoy.polygonscan.com/address/0x41e94eb019c0762f9bfcf9fb1e58725bfb0e7582 , https://faucet.circle.com
- Commercial facilitator: https://www.coinbase.com/developer-platform/discover/launches/x402facilitator-polygon
- Polygon pay channels: https://polygon.technology/blog/polygon-11-million-agent-payments-per-second
- Role: https://ecosystemjobs.polygon.technology/companies/polygon-labs/jobs/49901866-senior-rust-engineer-agglayer
- Stack: go-ethereum, modelcontextprotocol/go-sdk, pgx, goose, testcontainers-go, opentelemetry-go, k6, foundry, alloy (GitHub)
- Ledger and idempotency: https://docs.tigerbeetle.com , https://github.com/pgr0ss/pgledger , https://github.com/formancehq/ledger , https://brandur.org/idempotency-keys , https://stripe.com/blog/idempotency
- Live RPC and `/supported` checks of 2026-12-08 (results in §2)
