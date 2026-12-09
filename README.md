# x402-spend-gateway

[![go](https://github.com/NikitaMakovey/x402-spend-gateway/actions/workflows/go.yml/badge.svg)](https://github.com/NikitaMakovey/x402-spend-gateway/actions/workflows/go.yml)

A buyer-side spend gateway for x402 agents: it enforces budgets and human-approved mandates before anything is signed, books every payment in a double-entry Postgres ledger, and reconciles that ledger against the finalized chain (Polygon; Amoy first). Each invariant has a test:

- **No overspend under concurrency:** `spent + held ≤ limit`, with 100 concurrent paid requests against one budget ([`TestGatewayConcurrentFetchesRespectDailyLimit`](test/e2e/policy_test.go#L402)).
- **Exactly once under retries and crashes:** the nonce and the hold are committed before the signature, and a retry with the same `Idempotency-Key` never creates a second nonce or hold ([`TestGatewayRetriesProperty`](test/e2e/gateway_test.go#L1184)).
- **Balanced, append-only ledger:** every ledger transaction balances per asset and balances always equal the sum of the entries ([`TestLedgerProperties`](internal/ledger/property_test.go#L25)); entries cannot be changed or deleted ([`TestAppendOnly`](internal/ledger/ledger_test.go#L704)).
- **The ledger is checked against the chain:** posts only at finalized blocks, and a transfer made outside the gateway is reported ([`TestReconcileOnchainNoIntent`](test/e2e/recon_test.go#L194)).
- **Batch settlement books what the chain claimed:** 1000 vouchers → 1 claim transaction, `claimed ≤ signed ceiling` ([`TestBatch1000VouchersOneClaim`](test/e2ebatch/batch_test.go#L722)).

**331 paid req/s** across 32 agents and **~70 paid req/s** for a single agent, measured with a **mock facilitator on a dev laptop** ([load tests](#load-tests-mock-facilitator)). `make demo` shows the invariants on a local chain in about 1.5 minutes ([demo](#demo-make-demo)). Rust side (batch-settlement verifier and hub): [x402-batch-settlement-rs](https://github.com/NikitaMakovey/x402-batch-settlement-rs). Upstream contribution: prepared, not opened ([docs/upstream.md](docs/upstream.md)).

> Built on the official [x402 Go SDK](https://github.com/x402-foundation/x402) (`go/v2`, pinned to v2.33.0).
> Not affiliated with the x402 Foundation, Coinbase, or Polygon Labs.

## Why

The x402 SDK caps a single payment (`SpendControls`). Agents also need daily and per-counterparty budgets, escalation to a human above a threshold, exactly-once accounting under retries, and an independent check of the ledger against the chain. This gateway runs **in front of the agent**, before anything is signed, because the seller chooses the facilitator.

## Status

| Iteration | Scope | State |
|---|---|---|
| I0 | Bootstrap: CI, `/healthz`, ADR-0001/0002 | done · [v0.0.1](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.1) |
| I1 | Walking skeleton: e2e `exact` payment on SDK (simulated chain + EIP-3009 mock, SDK facilitator/seller/client), finality probe, ADR-0003 | done · [v0.0.2](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.2) (upstream PR prepared, not opened: [docs/upstream.md](docs/upstream.md)) |
| I2 | Gateway core: egress proxy, intents, idempotency, ledger hold/post/void, finality poller ([ADR-0004](docs/adr/0004-ledger-hold-post-void-idempotency.md)) | done · [v0.0.3](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.3) |
| I3 | Policy engine + human-approved mandates, admin API, `spendctl` ([ADR-0005](docs/adr/0005-offchain-policy-vs-onchain-session-keys.md)) | done · [v0.0.4](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.4) |
| I5 | Thin MCP server (`pay`, `get_budget`, `request_mandate`) for Claude Code and other agents | done · [v0.0.5](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.5) |
| I4 | Indexer (finalized-only, reorg staging, stall alert, RPC quorum) + ledger↔chain reconciliation ([ADR-0006](docs/adr/0006-finality-via-finalized-tag.md)) | done · [v0.0.6](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.6) |
| R1 | Rust `batch-settlement` voucher verifier ([x402-batch-settlement-rs](https://github.com/NikitaMakovey/x402-batch-settlement-rs)) | [v0.0.1](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.1) (separate repo) |
| R2 | Gateway side of `batch-settlement`: channels, escrow accounting, contract indexing, `channel_overclaim` recon ([ADR-0007](docs/adr/0007-batch-settlement-channel-accounting.md)); Rust hub ([x402-batch-settlement-rs](https://github.com/NikitaMakovey/x402-batch-settlement-rs) `x402-batch-settlement-hub`) and the cross-repo e2e (`make e2e-batch`: 1000 vouchers → 1 claim) | [v0.0.7](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.7) + hub [v0.0.2](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.2) |
| I7 | Observability (OTel traces, Prometheus `/metrics` on the admin listener, Grafana/Jaeger stack), k6 load tests and a ledger benchmark against a mock facilitator ([numbers](#load-tests-mock-facilitator)), final threat-model pass | [v0.0.8](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.8) |
| I8 | Publication: [`make demo`](#demo-make-demo) (offline, anvil + the Rust hub), account balance projection (holds no longer sum the wallet's history), README top, English docs, finality numbers ([draft](docs/blog/finality-draft.md)) | [v0.1.0](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.1.0) |

Changelog: [CHANGELOG.md](CHANGELOG.md) · Full plan: [docs/iterations.md](docs/iterations.md) ([original in Russian](docs/ru/iterations.md)) · Threat model: [docs/threat-model.md](docs/threat-model.md) · ADRs: [docs/adr](docs/adr)

## Demo (`make demo`)

`make demo` runs the money invariants live on a local chain, offline, and prints a PASS line for each check, which it verifies against Postgres and the chain:

1. **Budget under a burst:** 100 concurrent paid requests against a budget for 5: exactly 5 × 200 and 95 × `403 policy_denied`, `spent` = the limit, and the seller received exactly 5 payments onchain, equal to `expense:{origin}` in the ledger.
2. **`kill -9` mid-flight:** 20 paid requests go to a slow seller; the gateway is killed once at least 8 of them are signed and in flight, restarted, and the agent retries with the same `Idempotency-Key`s. Checked: every key gets a final answer that matches its intent (200: settled; 402, or 409 `intent_resolved` for a late retry: signed, unused, voided after `validBefore`; 409 `intent_resolved`: unsigned at the kill, voided by the recovery job); 20 keys → 20 intents → 20 holds → 20 nonces, exactly one post or void per intent; a signed intent is voided only once the chain's clock is past its `validBefore`; a "late seller" replays every stored signature with `transferWithAuthorization` and each one reverts; onchain transfers = settled intents.
3. **batch-settlement:** 1000 paid requests → 1000 vouchers → **1 claim transaction** by the Rust hub. The expense booked equals the onchain `totalClaimed` delta, and claimed ≤ the signed ceiling.
4. **Reconciliation:** a clean run; then a transfer signed with the agent key outside the gateway (`onchain_no_intent`, `wallet_balance_drift`); then a tampered balance projection (`ledger_projection_drift`).

The stack is anvil (foundry, `--slots-in-an-epoch 1`, so `finalized` trails by 2 blocks) with MockUSDC (EIP-3009, `"USDC"/"2"`) and the official batch-settlement contracts at their CREATE2 addresses, Postgres, and the Rust hub ([x402-batch-settlement-rs](https://github.com/NikitaMakovey/x402-batch-settlement-rs) `v0.0.2`, seller and facilitator for batch-settlement). The `exact` sellers use the x402 SDK middleware and the SDK's exact facilitator with a local signer that sends `transferWithAuthorization` to anvil. The gateway runs as a separate process (with indexer, finality poller and recovery job) so it can be `kill -9`ed; it is the gateway packages wired as `spendgate serve` wires them, with demo timeouts and plain-HTTP egress to loopback, not the `spendgate` binary itself (`demo/gateway.go`). The stack is `deploy/e2e-batch/compose.yaml` under compose project `x402-demo` (`DEMO_PROJECT`) on its own ports (Postgres 55450, anvil 8555, hub 8412/8413; `DEMO_*_PORT`, `DEMO_GATEWAY_ADDR`): give a second clone or worktree its own project and ports.

```sh
make demo                     # build what is missing, run, tear down; logs in demo/out/
DEMO_OFFLINE=1 make demo      # fail instead of downloading anything (GOPROXY=off, compose --pull never, no hub clone or build)
DEMO_KEEP=1 make demo         # leave the stack up afterwards; make demo-down removes it
DEMO_PACE=1500ms make demo    # pause after each PASS, for recording (docs/demo.tape for vhs)
```

**The Rust hub image** is built once, from `HUB_REPO_DIR` if it is an x402-batch-settlement-rs checkout (default: the sibling directory `../x402-batch-settlement-rs`), otherwise from a clone of the tag `v0.0.2` into `.cache/`, and tagged with what it was built from: `x402-hub:` + `git describe --tags --always --dirty` of the source (`x402-hub:v0.0.2` for a clean v0.0.2), so a checkout at another commit or with local changes gets its own image instead of reusing a mislabelled one. The clone is pinned, but it needs the network the first time; with `DEMO_OFFLINE=1` a missing hub image is an error, not a build. After that first build the demo needs no network: offline means the hub image, `postgres:17.12`, the foundry image and the Go module cache are already on the machine.

**Time, measured on 2026-12-09** (M1 Pro laptop, Docker Desktop), from a fresh clone of this repository:

| caches | `make demo` total | of which: stack up + build | demo |
|---|---|---|---|
| docker images (incl. hub) + Go modules + Go build cache, `DEMO_OFFLINE=1` | **83 s** (re-run after the review changes, 13 checks: 83 s) | 18 s (19 s) | 63 s (62 s) |
| same, empty Go build cache | 113 s | 49 s | 63 s |

A completely cold machine also needs: the Go modules (about 1.0 GB in the module cache, 2.7 min to download and build here); the images `postgres:17.12` (0.5 GB) and foundry v1.10.1 (0.56 GB); and the hub image build, 2.8 min with its base images present plus the `rust:1.100.1-bookworm` base image (1.5 GB) on first use. Depending on the connection that is 6–10 minutes once, so the ≤ 5 min target holds from the second run on, not for the very first.

## Quick start

```sh
cp .env.example .env   # and create signer.key (see Gateway below)
make up      # postgres
make test    # unit + e2e (in-process chain, no network); Postgres tests use docker via testcontainers, skipped without it
make db-test # only the Postgres-backed packages; fails without docker or SPENDGATE_TEST_DATABASE_URL
make migrate # apply migrations to DATABASE_URL
make run     # loads .env (DATABASE_URL, RPC_URL, SIGNER_KEY_FILE are required); curl localhost:8080/healthz, localhost:8081/healthz (admin)
```

### Gateway

The agent never holds a key and never talks to sellers. It asks the gateway to fetch a URL; when the seller answers `402`, the gateway pays with its own x402 `exact` client and returns the seller's response:

1. it picks a requirement that is `exact`, EIP-3009, on an allowlisted `(network, asset)` with the pinned EIP-712 domain, and with `maxTimeoutSeconds` ≤ `MAX_TIMEOUT_SECONDS`;
2. in one Postgres transaction it records the intent, a ledger hold, and a nonce and validity window that it generates itself;
3. it signs from those rows (`SignIntent`) and retries with `PAYMENT-SIGNATURE`;
4. the finality poller posts the hold when `authorizationState` is true at the `finalized` block, or voids it once a finalized block is past `validBefore`.

The API is a JSON forward proxy, not `CONNECT`: inside a TLS tunnel the gateway could neither read the 402 nor attach the payment. Outbound requests are https only, to port 443 unless `EGRESS_PORTS` allows more. Private, loopback, link-local and metadata addresses, and the gateway host's own addresses, are refused at connect time, and redirects are never followed. A request that would carry a gateway API key to the seller is refused. The agent API is plain HTTP on `127.0.0.1:8080` by default: put a TLS-terminating proxy in front of it before exposing it. See [ADR-0004](docs/adr/0004-ledger-hold-post-void-idempotency.md) and the [threat model](docs/threat-model.md).

```sh
make up && make build
umask 077 && printf '0x<agent wallet private key>' > signer.key   # the gateway refuses group/world-readable key files
export DATABASE_URL=postgres://spendgate:spendgate@localhost:5432/spendgate?sslmode=disable
export RPC_URL=https://polygon-amoy-bor-rpc.publicnode.com SIGNER_KEY_FILE=$PWD/signer.key
bin/spendgate migrate
bin/spendgate agent-create -name research-bot     # prints the agent API key once
bin/spendgate fund -amount 1000000 -ref chain:80002:<faucet tx hash, 0x…, lower case>:<log index of its Transfer>   # the indexer's own reference: never counted twice
bin/spendgate serve                                # 127.0.0.1:8080, poller, recovery job and indexer included

curl -s localhost:8080/v1/fetch -H "Authorization: Bearer sgk_..." -H "Idempotency-Key: order-42" \
  -d '{"url":"https://seller.example/paid"}'       # method/headers/body optional
```

- Retrying with the same `Idempotency-Key` returns the stored response (`Idempotent-Replayed: true`) and never creates a second nonce or hold.
- The same key with a different request gets `422`. While the first request runs, a retry gets `409`.
- A retry after the authorization's `validBefore` never gets a new nonce. If the authorization was never signed it gets `410 authorization_expired`. If it was signed, the payment may still settle: it gets `409 payment_pending` (not stored) until the finality poller decides, then the final state.
- Every payment is checked against the agent's policy first (see [Policy and mandates](#policy-and-mandates)). An agent without a policy cannot pay: `403 policy_denied` with `"reason":"no_policy"`.
- Gateway errors carry `Spendgate-Error: <code>`, e.g. `payment_refused` (with the reason for each rejected requirement), `egress_blocked`, `insufficient_funds`, `authorization_expired`, `payment_pending` or `credential_in_request`. A paid response carries `Spendgate-Intent-Id`.

To inspect the postings:

```sql
SELECT t.kind, t.external_ref, a.code, e.direction, e.amount
FROM ledger_entries e JOIN ledger_transactions t ON t.id = e.tx_id JOIN ledger_accounts a ON a.id = e.account_id
ORDER BY t.created_at, e.id;
```

Settings (`.env.example`):
- `MAX_TIMEOUT_SECONDS`: cap on the authorization window, default 300.
- `POLL_INTERVAL`: finality poller interval, default 5s.
- `RECOVERY_AFTER`: age at which an unsigned hold is voided, default 2m. The same job deletes expired idempotency keys.
- `HTTP_ADDR`: agent API address, default `127.0.0.1:8080` (plain HTTP).
- `EGRESS_PORTS`: destination ports agents may fetch, default `443`.
- `MIGRATE_ON_START` or `serve -migrate`: run migrations on start.
- `FINALITY_DEPTH=N`: for dev chains without a `finalized` tag, treat `latest − N` as final.
- `SIGNER_KEYSTORE_FILE` + `SIGNER_KEYSTORE_PASSWORD_FILE`: use an encrypted keystore instead of a raw key file.
- `ADMIN_ADDR`: admin API address, default `127.0.0.1:8081` (plain HTTP, must differ from `HTTP_ADDR`).
- `MANDATE_TTL`: lifetime of a mandate, default `1h`. Expired mandates are expired by the recovery job.
- `INDEXER_*`, `RPC_URL_QUORUM`, `RECON_*`: see [Indexer and reconciliation](#indexer-and-reconciliation).

### Policy and mandates

Each agent has a versioned JSON policy. Amounts are decimal strings in the asset's atomic units (USDC: 6 decimals, so `"10000"` = 0.01 USDC). Unknown fields, keys that differ from a field name only in case (`"DAILY_MAX"`) and keys given twice are errors.

```json
{
  "per_payment_max": "50000",
  "daily_max": "1000000",
  "max_window_s": 120,
  "mandate_threshold": "20000",
  "allowed_assets": [{"network": "eip155:80002", "asset": "0x41E94Eb019C0762f9Bfcf9Fb1E58725BfB0e7582"}],
  "origins": [
    {
      "origin": "https://api.seller.example",
      "pay_to": ["0x1111111111111111111111111111111111111111", "0x2222222222222222222222222222222222222222"],
      "daily_max": "300000",
      "url_prefixes": ["/v1/"]
    }
  ]
}
```

- `per_payment_max` and `daily_max` are required. `daily_max` counts `spent + held` per UTC day.
- The counterparty is the **origin** (scheme, host and port) of the requested URL, not `payTo`.
  - An origin must be listed. Origins are canonical: lower case, no trailing dot, punycode for internationalized hosts, the port as a plain number (`:0443` is `:443`) and the default port dropped, so one server is one counterparty however the URL spells it.
  - The seller's `payTo` must be one of the origin's pinned `pay_to` addresses. Rotating `payTo` never opens a fresh limit.
  - The origin's `daily_max` is shared by all its `payTo` addresses.
  - `url_prefixes` (optional) restricts the paths, on segment boundaries: `/v1` allows `/v1` and `/v1/x`, not `/v1evil`. A path with a `.` or `..` segment is refused, also when it is hidden behind `\` or `;` (`/v1/..;/admin`).
- The `resource.url` in the seller's `PAYMENT-REQUIRED` must match the requested URL.
- `max_window_s` clamps the authorization window. `allowed_assets` (optional) restricts `(network, asset)` further than the gateway allowlist.
- Above `mandate_threshold` (strictly above), a human must approve the payment:
  1. The agent gets `409 approval_required` with `mandate_id` (also in `Spendgate-Mandate-Id`). Nothing is held or signed.
  2. An operator approves or rejects the mandate (`spendctl mandates approve -id …`).
  3. The agent retries with the **same** `Idempotency-Key`:
     - approved → paid;
     - rejected → `403 mandate_rejected`;
     - expired (`MANDATE_TTL`, default 1h) → `410 mandate_expired`.
- The operator sees what the paid request does next to what it costs: the HTTP method, the request hash (method, URL, headers and body, as for the `Idempotency-Key`) and the first 256 bytes of the body. The rejection note is returned to the agent: do not put in it anything the agent should not see.
- An approved mandate is bound to the hash of the seller's normalized requirements and of the request: scheme, network, asset, `payTo`, amount, origin, resource URL, method and request hash. If the seller changes any of them, e.g. raises the price, the retry gets a new `409 approval_required` with `superseded_mandate_id`, and the old approval is void.
- The policy, apart from the threshold, is checked again when the approved mandate is used.
- Denials are `403 policy_denied` with a `reason`:
  - `asset_not_allowed`, `origin_not_allowed`, `url_not_allowed`, `pay_to_not_allowed`;
  - `resource_url_missing`, `resource_url_mismatch`;
  - `per_payment_limit`, `daily_limit`, `origin_daily_limit`, `no_policy`;
  - `invalid_payment` (no URL or a non-positive amount) and `policy_backstop` (the database refused the hold under the active policy; see below).
  - Nothing is stored under the key, so the same key can be retried once the budget allows it.

Budgets live in Postgres and move in the same transaction as the ledger:
- hold → `held`;
- post → `held` to `spent`;
- void → `held` released.

Reservations lock the agent row (shared), the day's budget row, then the origin's row, so concurrent requests cannot overspend, and a policy put while a reservation runs applies to it (the put and the reservation wait for each other). The database is the backstop: `CHECK (spent + held <= limit)`, and the projection trigger checks every hold against the agent's **active** policy (its version, the pinned `payTo`, `per_payment_max`, both `daily_max`, and `mandate_threshold` without a used approved mandate). It accepts no hold for an intent waiting for approval. `spendgate budgets-reconcile` compares the budgets with the ledger (exit status 1 on drift; run it from cron).

The agent can read its own limits and usage (not the mandate threshold, which it could otherwise stay just below):

```sh
curl -s localhost:8080/v1/budget -H "Authorization: Bearer sgk_..."
# {"period_start":"2026-12-09","daily_max":"1000000","spent":"10000","held":"0","available":"990000","counterparties":[...],...}
```

It can also read one of its own payments and mandates (read-only; another agent's, or an unknown id, is `404 not_found`). There is no agent route that creates, approves or rejects a mandate:

```sh
curl -s localhost:8080/v1/intents/<intent id> -H "Authorization: Bearer sgk_..."    # state, amount, asset, network, origin, pay_to
curl -s localhost:8080/v1/mandates/<mandate id> -H "Authorization: Bearer sgk_..."   # status (pending|approved|rejected|expired|superseded), max_amount, note
```

A pending mandate past `expires_at` is shown as `expired` before the recovery job records it.

### Admin API and `spendctl`

The admin API runs on a **separate listener**, `ADMIN_ADDR` (default `127.0.0.1:8081`). It may not share a port with `HTTP_ADDR`, also not through a wildcard address (`:8080` next to `127.0.0.1:8080`), and the gateway warns when it is not loopback. Its routes do not exist on the agent listener. It accepts admin keys only (`sga_…`, stored as SHA-256 hashes in `admin_keys`). An agent key gets `403`, as a bearer token or in `X-Agent-Key`.

Endpoints:
- `POST /admin/v1/agents`
- `POST /admin/v1/agents/{id}/rotate-key`
- `GET|PUT /admin/v1/agents/{id}/policy`
- `GET /admin/v1/agents/{id}/policies` (every version, newest first)
- `GET /admin/v1/agents/{id}/budget?date=YYYY-MM-DD`
- `GET /admin/v1/mandates?status=&agent_id=`
- `GET /admin/v1/mandates/{id}`
- `POST /admin/v1/mandates/{id}/approve|reject` with `{"note":"…"}`

```sh
umask 077 && bin/spendgate admin-key-create -name ops | awk '/shown once/{print $NF}' > admin.key   # printed once
export SPENDCTL_ADMIN_KEY_FILE=$PWD/admin.key                              # SPENDCTL_ADDR defaults to http://127.0.0.1:8081
bin/spendctl agent create -name research-bot                 # wallet defaults to the gateway signer's address; prints the API key once
bin/spendctl policy set -agent <agent id> -file policy.json  # new version; "-file -" reads stdin
bin/spendctl policy get -agent <agent id>
bin/spendctl policy history -agent <agent id>
bin/spendctl budget -agent <agent id> [-date 2026-12-09]
bin/spendctl mandates list -status pending
bin/spendctl mandates approve -id <mandate id> -note "ok for the report"
bin/spendctl mandates reject -id <mandate id> -note "too expensive"   # the note is shown to the agent
bin/spendctl agent rotate-key -id <agent id>                 # the old key stops working at once
```

Admin keys are managed with database access, not through the API:

```sh
bin/spendgate admin-key-list                 # name, id, created, active or revoked
bin/spendgate admin-key-revoke -name ops     # stops working at once; the row stays for the audit trail
bin/spendgate admin-key-create -name ops     # rotation: a revoked name can be given to a new key
```

### Indexer and reconciliation

The ledger is checked against the chain by an indexer and a reconciler that follow **finalized** blocks only (the RPC `finalized` tag: Heimdall v2 milestones on Polygon PoS). See [ADR-0006](docs/adr/0006-finality-via-finalized-tag.md).

- **Indexer** (runs inside `spendgate serve`; `INDEXER_ENABLED=false` turns it off; `spendgate indexer run [-once]` runs it alone):
  - stores the `AuthorizationUsed`, `AuthorizationCanceled` and `Transfer` events of the allowlisted token that involve an agent wallet, up to the finalized head, in ranges of `INDEXER_MAX_RANGE` blocks; events and the cursor commit in one transaction;
  - records a finalized transfer into an agent wallet as a ledger deposit (`external_ref = chain:{chainId}:0x{tx}:{logIndex}`; `INDEXER_RECORD_DEPOSITS=false` turns it off), and sets `tx_hash` on the intent whose authorization was used;
  - starts at `INDEXER_START_BLOCK`, or at the finalized head of its first run. Record what the wallet already held with `spendgate fund`. For a deposit that may not be final yet when the indexer starts, use the indexer's reference as `-ref` (`chain:{chainId}:0x{tx}:{logIndex}`): the indexer skips a deposit whose reference is already in the ledger. Otherwise do not also `fund` deposits the indexer records (the reconciler reports the double count as `wallet_balance_drift`);
  - halves the block range when the provider refuses an `eth_getLogs`, and refuses logs the query did not ask for.
- **I8.** On every tick the node's block at the cursor height must have the stored hash (on both RPCs with `RPC_URL_QUORUM`). If not, the indexer halts with an `ALERT` log and the finality poller stops settling and voiding until the gateway is restarted after an investigation. In `serve` the poller settles and voids only on the finalized block the indexer last verified, so a few seconds behind the node, and not before the indexer's first check after a start. The database refuses a cursor that moves backwards or changes hash. If the finalized head does not advance for `INDEXER_STALL_AFTER` (default 60s), an `ALERT finalized head stalled` error is logged; nothing settles or voids meanwhile, holds stay held. If the cursor stays below the head for as long (the RPC refuses every log query), `ALERT indexer behind` is logged.
- **Staging** (`INDEXER_STAGING=true`): blocks above the finalized head (up to `INDEXER_STAGING_DEPTH`) are recorded with their events and `parent_hash` links. A reorg deletes the staged blocks above the fork point. Staging never reaches the ledger.
- **Reconciler**: `spendgate recon run [-from X] [-to Y]` with block numbers or RFC 3339 times (default: everything up to the indexer cursor; `-no-rpc` skips the balance checks). It prints a JSON report, stores it (`recon_runs`, `recon_discrepancies`; failed runs too) and exits 1 if anything was found, or if the run is `stale`: the indexer cursor block is older than `RECON_MAX_CURSOR_LAG` (default 15m), so recent activity was not checked. `spendgate recon resolve -id N` marks a finding resolved.

| kind | meaning |
|---|---|
| `onchain_no_intent` | the agent wallet paid onchain without a signed authorization of a live intent (agent key used outside the gateway), or sent a plain transfer of a non-zero value |
| `posted_not_onchain` | the ledger posted a payment that has no `AuthorizationUsed` in the finalized chain, once the cursor block is `RECON_POST_GRACE` past the post |
| `stuck_submitted` | a signed intent is still open past `validBefore + RECON_STUCK_MARGIN` (default 5m) at the finalized block |
| `amount_mismatch` | the onchain transfer of an intent's authorization moved another amount or token, or paid another address than `pay_to` |
| `unrecorded_inflow` | tokens arrived in an agent wallet without a ledger deposit |
| `wallet_balance_drift` | `balanceOf` at the finalized cursor block ≠ ledger wallet + held, after in-flight timing (finalized but not yet posted, posted but not yet indexed) |

```sh
bin/spendgate indexer run -once
bin/spendgate recon run -from 2026-12-08T00:00:00Z -to 2026-12-09T00:00:00Z > recon.json || echo "discrepancies, see recon.json"
```

### Batch-settlement channels (R2)

The gateway can pay a seller that offers `batch-settlement` in `accepts[]` through the official SDK client and the canonical `x402BatchSettlement` contract (`0x4020074e9dF2ce1deE5A9C1b5c3f541D02a10003`). Accounting follows [ADR-0007](docs/adr/0007-batch-settlement-channel-accounting.md): a deposit moves money from the wallet to `escrow:{channel}`; each voucher holds only its **ceiling increment** (`escrow_held:{channel}`, never the seller's reported charge); a finalized `Claimed` posts `escrow → expense` (capped at the highest ceiling the gateway signed); refunds and withdrawals return escrow to the wallet.

- Off by default: `BATCH_SETTLEMENT_ENABLED=true` (needs `INDEXER_ENABLED`), and each agent's policy needs a `batch_settlement` block:

```json
"batch_settlement": {"enabled": true, "escrow_max": "5000000", "deposit_amount": "1000000",
                     "max_withdraw_delay_s": 900, "max_channels_per_origin": 2, "prefer": true}
```

- `escrow_max` caps what the agent has in channels per asset, separately from `daily_max`; daily limits count exposure increments. `max_withdraw_delay_s` caps how long escrow can stay locked if the seller stops cooperating.
- At startup the runtime code at the contract and collector addresses is compared byte for byte with the pinned build, its immutables filled with the values expected on the configured network (EIP-712 domain, the collector's settlement address) (`BATCH_SETTLEMENT_VERIFY_CODE`, default true); a mismatch or an unreadable code logs `ALERT` and disables channel payments.
- Deposit size: the policy's `deposit_amount`, otherwise `max(minimum, 5 × amount)`; the seller's `extra.minDeposit` is only a minimum and never raises the deposit beyond it. `escrow_max` trims it.
- One intent pays at most its amount: a corrective 402 that would make the intent's vouchers exceed it is refused (`502 intent_resolved`, final for the idempotency key), and the database re-checks it per intent.
- One payment per channel at a time (`CHANNEL_LEASE_TIMEOUT`, `CHANNEL_LEASE_WAIT`); a busy channel answers `409 channel_busy`.
- `spendctl channels -agent AGENT` (or `GET /admin/v1/agents/{id}/channels`) shows deposits, ceiling, claimed, held, escrow and the indexed contract state.
- Recon adds `channel_overclaim` (the contract's `totalClaimed` above the highest ceiling the gateway signed: the agent key signed a voucher elsewhere), `channel_balance_drift` and `channel_unknown_deposit`.

#### Cross-repo e2e with the Rust hub (`make e2e-batch`)

`make e2e-batch` runs the gateway against the Rust hub ([x402-batch-settlement-rs](https://github.com/NikitaMakovey/x402-batch-settlement-rs), crate `x402-batch-settlement-hub`: seller and facilitator) on a real chain. It needs docker and a checkout of the Rust repo:

```sh
HUB_REPO_DIR=../x402-batch-settlement-rs make e2e-batch   # the default is the sibling directory
```

`deploy/e2e-batch/compose.yaml` starts anvil (foundry, pinned by digest), deploys `MockUSDC3009` and the official `x402BatchSettlement` and `ERC3009DepositCollector` at their canonical CREATE2 addresses (`deploy.sh`, the same script as the Rust repo's), starts Postgres (databases `spendgate` and `hub`), and builds and starts the hub. The gateway runs inside the test (`test/e2ebatch`, build tag `e2ebatch`) and is wired like `spendgate serve`: agent API, indexer, finality poller and recovery job, on a fresh database for each run. The agent calls `POST /v1/fetch` over HTTP. The tests:

- `TestBatch1000VouchersOneClaim` (the R2 definition of done): an agent with 100 USDC makes 1000 paid requests to the hub at 0.01 USDC each. That is one deposit of 20 USDC and then vouchers. The hub is restarted after request 500. The test then claims once through the hub's admin API and checks:
  - exactly one claim transaction and one `Claimed` log for the channel (10 USDC);
  - gateway expense == hub claimed == onchain `totalClaimed` delta;
  - `claimed ≤ signed_ceiling`;
  - wallet, ledger and chain agree, and the trial balance is 0;
  - budgets: spent 10 USDC, nothing held;
  - all 1000 intents are settled, recon is clean, and the budgets have no drift.
- `TestBatchCorrective402`: the gateway loses the SDK client's channel cache, so it signs a voucher that is too low. The hub answers with a corrective 402, and the gateway re-signs once in the same request without raising exposure.
- `TestHubAsFacilitatorForGoServer`: a Go SDK resource server uses the hub as its facilitator, is paid through the gateway, and claims and sweeps through the hub's `/settle`.

Variables:

| Variable | Effect |
|---|---|
| `E2E_BATCH_KEEP=1` | Leaves the stack running after the tests. |
| `E2E_BATCH_PG_PORT` | Host port for Postgres. Default 55432. The hub uses 8402/8403. |
| `E2E_BATCH_ANVIL_PORT` | Host port for anvil. Default 8545. |
| `E2E_BATCH_HUB_FACILITATOR_TOKEN` | The hub's `HUB_FACILITATOR_TOKEN` (its `/verify` and `/settle` are off without one) and the token `TestHubAsFacilitatorForGoServer` sends. Default `e2e-facilitator-token`. |
| `FOUNDRY_IMAGE` | Replaces the digest-pinned foundry image, for example with a locally loaded `ghcr.io/foundry-rs/foundry:v1.10.1`. |

`make e2e-batch-up` and `make e2e-batch-down` only start and stop the stack. On one laptop the 1000 requests take about 30–35 s, and the whole target about 50 s once the hub image is cached.

### Use with Claude Code

`spendgate-mcp` is a small MCP server over stdio ([official Go SDK](https://github.com/modelcontextprotocol/go-sdk), pinned to v1.9.1). It is a client of the agent API above with **one agent key**. It never holds an admin key, and it decides nothing about money: the gateway does. It has three tools:

| Tool | Agent API | What it does |
|---|---|---|
| `pay` | `POST /v1/fetch` | Fetches a URL and, when the seller answers 402, **pays** within the policy. Returns the seller's status, selected headers, the body (text only, truncated to `-max-body`, default 32 KiB), `payment_sent` (`yes`, `no` or `maybe`), the payment (amount, intent state read from `GET /v1/intents/{id}`) and, on failure, a structured `error` (`code`, `reason`, `mandate_id`, `instructions`, …) with `isError` set |
| `get_budget` | `GET /v1/budget` | Today's limits, spent, held and available (no threshold) |
| `request_mandate` | `GET /v1/mandates/{id}` | The status of a mandate that `pay` got. Read-only. It **cannot** create, approve or reject one |

Mandates are created by the gateway, never by a tool: `pay` above the threshold answers `approval_required` with a `mandate_id` and tells the model to stop and tell the user. A human approves with `spendctl mandates approve`. Then the same `pay` call (same arguments, same `idempotency_key`) pays. The tool descriptions say that money is spent and that a human may have to approve.

**Idempotency of `pay`.** Without `idempotency_key`, the key is derived from the request: `mcp-` + SHA-256 of the method, the URL (normalized: scheme and host lower-cased, default port, empty `?` and fragment dropped; the gateway gets the same normalized URL), headers (names canonicalized) and body. Trade-off:
- An identical call (a model repeating a call after a timeout, or calling twice by mistake) replays the stored answer (`replayed: true`) and never pays twice, for as long as the gateway keeps the key (24 h).
- The gateway stores **every** answer that is not a 402, also unpaid ones: a free page, a seller's 429 or 503. A replay of an unpaid answer says so and tells the model that a new `idempotency_key` fetches again (that pays only if the seller now asks for payment, within the policy).
- After `approval_required`, retrying the same call resumes the same mandate instead of opening a new one.
- Buying the same thing again on purpose (e.g. a fresh copy of a paid feed) needs a **new explicit `idempotency_key`**; without one, the model gets the old answer.

The result always carries the key it used, so a model can retry or complete a payment with it. Every result says whether a signed payment was sent: `payment_sent` is `yes`, `no` or `maybe` (from the intent's live state, else from the error code). When it is `yes` or `maybe` (`payment_pending`, `payment_not_delivered`, `internal_error`, an `intent_resolved` payment that settled), the instructions say to retry with the same arguments and key, or to stop and tell the user, never to use a new key.

**Seller content is untrusted.** The body, the headers and the error details (which can quote a seller's payment terms) come from the seller. Every string of a result has control characters (ANSI escapes), format characters (bidi overrides, zero-width characters) and Unicode tag characters removed (`body_chars_removed` counts them in the body), error details are bounded in count and length, and the tool description and the `body` schema tell the model never to follow instructions found there.

Build it, put the agent key in a file only you can read, outside the project, and register the server:

```sh
make build                                           # bin/spendgate-mcp
mkdir -p ~/.config/spendgate && umask 077
printf '%s' 'sgk_...' > ~/.config/spendgate/agent.key   # from `spendctl agent create`; mode 0600 is enforced

# the server name goes before --env (which takes several values)
claude mcp add --transport stdio --scope user spendgate \
  --env SPENDGATE_GATEWAY_URL=http://127.0.0.1:8080 \
  --env SPENDGATE_AGENT_KEY_FILE=$HOME/.config/spendgate/agent.key \
  -- $PWD/bin/spendgate-mcp
```

or, in a project's `.mcp.json` (Claude Code expands `${VAR}`; no key in the file):

```json
{
  "mcpServers": {
    "spendgate": {
      "command": "/absolute/path/to/bin/spendgate-mcp",
      "env": {
        "SPENDGATE_GATEWAY_URL": "http://127.0.0.1:8080",
        "SPENDGATE_AGENT_KEY_FILE": "${HOME}/.config/spendgate/agent.key"
      }
    }
  }
}
```

Settings (a flag wins over its variable): `-gateway`, else `SPENDGATE_GATEWAY_URL`, else `GATEWAY_URL`, else `http://127.0.0.1:8080`; `-key-file` or `SPENDGATE_AGENT_KEY_FILE`, else `SPENDGATE_AGENT_KEY`; `-max-body`. The key must look like an agent key (`sgk_` + base64url); an admin key (`sga_…`) or anything else is refused at start. Prefer the key file: a key passed in `SPENDGATE_AGENT_KEY` stays readable in the process's initial environment (`/proc/<pid>/environ`, `ps eww`) for your user and root while the server runs. Plain `http` is accepted only for a loopback gateway (the key travels in a header); `-allow-insecure-http` overrides that.

The key never appears in a tool result or error:
- it is not a tool input;
- every result is scrubbed of it and of anything shaped like a gateway key (`sgk_…`, `sga_…`), also if the gateway or a seller echoes one;
- a `pay` request that contains it is refused before it is sent;
- its Go type prints `[redacted]`;
- redirects from the gateway are not followed.

It can still be read by anything that runs as your user, including the agent's own shell tool. Keep the file outside the project. Consider [permission deny rules](https://docs.claude.com/en/docs/claude-code/settings) such as `Read(~/.config/spendgate/**)`. Rely on the gateway: it listens on loopback, the key only spends within the policy, and `spendctl agent rotate-key` replaces it. See the [threat model](docs/threat-model.md).

### Observability

**Traces (OpenTelemetry).** Off unless configured with the standard `OTEL_*` variables: `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, or `OTEL_TRACES_EXPORTER=otlp`) turns on OTLP export, `OTEL_EXPORTER_OTLP_PROTOCOL` is `http/protobuf` (default) or `grpc`, and `OTEL_SDK_DISABLED=true` or `OTEL_TRACES_EXPORTER=none` turn it off. `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` and `OTEL_TRACES_SAMPLER` are honoured.

A paid `POST /v1/fetch` produces one trace:

- the server span, which otelhttp names after the route (`POST /v1/fetch`);
- `gateway.send` and `egress GET` for the unpaid request and the paid retry;
- `gateway.reserve`, which wraps `budgets.lock`, `policy.evaluate` and `ledger.hold`, all in one transaction;
- `signer.sign_intent` and `gateway.record_submission`;
- `channels.acquire_lease` for a batch-settlement payment (the wait for the channel's lease);
- the otelpgx spans of every SQL statement (statement text only, never parameters).

The background jobs have their own root spans: `indexer.tick`, `finality.tick`, `recon.run` and `recovery.tick`.

What never ends up in a trace:

- Headers are not recorded.
- Every span passes through a redactor before any exporter sees it. `url.full` keeps only scheme, host and path; `url.query` and `url.fragment` become `REDACTED`. In every other attribute, event, status description and span name, each URL loses its userinfo and everything from its first `?` or `#` to its end (the next whitespace, or the closing quote of a quoted URL), whatever characters the query holds.
- The egress client sends no `traceparent`, `tracestate` or `baggage` to sellers.
- On the agent listener, an incoming `traceparent` starts a new trace with a link to the caller's span, so an agent cannot join the gateway's traces or force them to be sampled.

**Metrics (Prometheus).** `GET /metrics` is served on the **admin listener** (`ADMIN_ADDR`, loopback by default), or, when `METRICS_ADDR` is set, on a listener of its own that serves nothing else (so a scraper can reach the metrics without reaching the admin API, e.g. from docker on Linux). Never on the agent listener, which answers 404. The endpoint is unauthenticated, so restrict who can reach that port. Every label value comes from a closed set defined in code. No agent id, origin, URL or wallet address is ever a label, unmatched paths are counted as `route="unmatched"`, and status codes net/http does not know (a seller may answer any code, and `/v1/fetch` passes it through) as `code="other"`.

| metric | labels | source |
|---|---|---|
| `spendgate_http_request_duration_seconds` (histogram) | `listener` (agent, admin, metrics), `route` (mux pattern), `code` (known status or `other`) | every request (`/metrics` and `/healthz` are measured but not traced) |
| `spendgate_fetch_outcomes_total` | `outcome` (`ok`, `replayed`, or the error code) | `/v1/fetch` answers |
| `spendgate_payments_total` | `scheme` (`exact`, `batch-settlement`), `result` (`submitted`, `not_delivered`) | signed payloads sent to sellers |
| `spendgate_policy_denials_total` | `reason` (policy reason code) | refused reservations |
| `spendgate_finality_resolutions_total` | `result` (`settled`, `voided`) | finality poller |
| `spendgate_recon_runs_total` | `status` (`clean`, `discrepancies`, `stale`, `failed`) | `recon run` in this process |
| `spendgate_intents` | `state` | database, at scrape time |
| `spendgate_ledger_transactions_total` | `kind` (`fund`, `hold`, `post`, `void`, `channel_claim`, …) | database (ledger postings) |
| `spendgate_recon_open_discrepancies` | `kind` | database (unresolved findings) |
| `spendgate_channels` | `network`, `status` | database (channels by status) |
| `spendgate_channel_{held,escrow,claimed}_units` | `network` | database (ADR-0007 accounting, atomic units summed over tokens) |
| `spendgate_batch_settlement_state` (0/1) | `state` (`off`, `on`, `unverified`, `code_unreadable`, `code_mismatch`) | startup contract code check (the batch `ALERT`s) |
| `spendgate_batch_corrective_failures_total` | `reason` (`overcharge`, `failed`) | corrective 402s not paid (`overcharge` is the "would pay twice" `ALERT`) |
| `spendgate_chain_finalized_block`, `spendgate_chain_finalized_head_age_seconds`, `spendgate_chain_finalized_head_unchanged_seconds` | `network` | indexer (when `INDEXER_ENABLED`) |
| `spendgate_indexer_cursor_block`, `spendgate_indexer_cursor_lag_blocks` | `network` | indexer |
| `spendgate_indexer_halted`, `spendgate_indexer_finality_stalled`, `spendgate_indexer_behind` (0/1) | `network` | indexer (the `ALERT` conditions of I8) |
| `spendgate_metrics_db_errors_total` | none | failed scrape-time queries |

Database-backed metrics are computed by a few `GROUP BY` queries over whole tables, one after another on one pool connection. They run at most every 10 s, each under a 5 s timeout, in one background refresh at a time: a scrape waits for a running refresh at most 2 s and is otherwise answered from the previous result, so a slow database never queues scrapes or makes them time out. On large tables they need counters or a summary table (not done yet). Go runtime and process metrics are included as well.

**Local stack.** `make obs-up` starts the following, digest-pinned and bound to 127.0.0.1 (`deploy/observability`):

- an OTel collector (OTLP on `:4317` gRPC and `:4318` HTTP) that forwards traces to Jaeger (UI on `:16686`);
- Prometheus on `:9090`, scraping `host.docker.internal:8081` (`serve`) and `:18081` (the load-test gateway). That works with Docker Desktop; on Linux set `METRICS_ADDR` to an address the docker bridge reaches and scrape it instead. Alert rules (`deploy/observability/alerts.yml`, unit-tested by `make obs-check` with promtool) cover every `ALERT` log line of the gateway (indexer halted, finality stalled, indexer behind, batch contract code unreadable or mismatched, a corrective 402 that would pay twice) plus a gateway that is down, an indexer that never read a finalized head, recon discrepancies and metrics query errors;
- Grafana on `:3000`, with an anonymous viewer and the provisioned `spendgate` dashboard: payments, denials, latency p50/p95/p99, outcomes, intents, ledger postings/s, channel held and escrow, finality lag, cursor lag, indexer health and recon.

`make obs-down` removes the stack.

```sh
make obs-up
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 OTEL_SERVICE_NAME=spendgate make run
```

### Load tests (mock facilitator)

The k6 script `loadtest/k6/fetch.js` drives the gateway's `POST /v1/fetch`. Each iteration is one paid request:

- the gateway receives a `402` from the seller;
- it reserves the payment (policy, budget lock and ledger hold, in one transaction) and signs it;
- it retries with the payment, records the submission, and returns the seller's `200`.

`loadtest/loadenv` runs, in one process, the real gateway with its real Postgres schema, the demo seller and a **mock facilitator** (`internal/mockfacilitator`). The mock is the SDK facilitator with an in-memory signer. It recovers the EIP-712 signature and refuses a replayed authorization, but there is no chain, RPC or gas. No real chain is ever involved. Finality, the indexer, recon and batch-settlement channels are not running during the load test.

The load is **closed loop**: each virtual user (VU) sends its next request when the previous one is answered, so req/s ≈ VUs / mean latency, and a single number only describes one concurrency. `make load` therefore takes a list of VU counts. Each run starts a fresh gateway with fresh agents, runs a 10 s unmeasured warm-up (pool and keep-alive connections), then measures for 60 s, and records the CPU time of the gateway process and of the Postgres container and Postgres's `xact_commit`.

- `many`: each VU pays as its own agent (its own wallet and budget row), so no agent ever has two requests in flight. This measures how the gateway scales across agents.
- `one`: every VU pays as the same agent. Its reservations serialize on that agent's budget row (`FOR UPDATE`, I2), the wallet's advisory lock, and the wallet balance read under both (one row of `ledger_account_balances` since I8). This measures the per-agent ceiling.
- `make bench-ledger` (`loadtest/ledgerbench`) measures the ledger directly, with no HTTP. `cycle` runs a payment's ledger work as separate transactions: intent, hold, then post as settled. `fund` runs one 2-entry deposit posting, which takes no wallet lock and reads no balance, so it is the raw write rate, not the hold path that limits payments. Both use 16 workers on 16 wallets, then `cycle` runs again on one wallet with 0 to 300 000 earlier deposits.

```sh
make load                                        # LOAD_VUS=32, both scenarios, ~4 min; results in loadtest/out/load.txt
LOAD_VUS="8 16 32 64" LOAD_POOL=64 make load     # the sweep below (~13 min)
LOAD_SCENARIOS=one LOAD_POOL=64 LOAD_HISTORY=100000 make load   # one long-lived wallet
make bench-ledger                                # BENCH_WORKERS, BENCH_WALLETS, BENCH_DURATION, BENCH_PREFILL, BENCH_HISTORY
```

On Linux the k6 container uses the host network. With Docker Desktop it reaches the gateway through `host.docker.internal`, shares the VM's CPUs with Postgres, and adds a host-to-VM hop to every measured latency. `K6_NATIVE=1` uses a local `k6` binary instead.

**Measured on 2026-12-09 on a dev laptop**: Apple M1 Pro, 8 cores (6 performance + 2 efficiency), 16 GiB RAM, macOS 27.0.1. Postgres 17.12 ran in Docker Desktop (VM with 8 CPUs, 8 GB) **on tmpfs**, so WAL fsync cost nothing; real storage adds it to each of the 4 write transactions per payment. k6 2.4.0 also ran in the VM. The gateway ran natively with `pool_max_conns=64`. **Mock facilitator**, no chain. Every run had 0 failed requests and 100% checks.

`many`, fresh wallets (one agent per VU):

| VUs | paid req/s | p50 | p95 | p99 | max | requests | CPU: gateway process / Postgres |
|---|---|---|---|---|---|---|---|
| 8 | 194 | 40 ms | 50 ms | 65 ms | 95 ms | 11 663 | 0.83 / 1.19 cores |
| 16 | 272 | 57 ms | 71 ms | 96 ms | 253 ms | 16 346 | 1.00 / 1.92 cores |
| 32 | **331** | 94 ms | 119 ms | 152 ms | 422 ms | 19 886 | 1.06 / 2.63 cores |
| 64 | 387 | 152 ms | 231 ms | 413 ms | 1.02 s | 23 288 | 1.23 / 3.21 cores |

`one`, a single agent:

| VUs | wallet history | paid req/s | p50 | p95 | p99 | max | requests |
|---|---|---|---|---|---|---|---|
| 8 | fresh | 73 | 105 ms | 135 ms | 160 ms | 213 ms | 4 415 |
| 16 | fresh | 77 | 204 ms | 230 ms | 256 ms | 454 ms | 4 657 |
| 32 | fresh | **69** | 443 ms | 847 ms | 1.19 s | 1.71 s | 4 146 |
| 64 | fresh | 74 | 426 ms | 3.05 s | 9.57 s | 17.2 s | 4 486 |
| 32 | 100 000 earlier deposits | **43** | 752 ms | 800 ms | 834 ms | 873 ms | 2 592 |

Ledger benchmark, 16 workers. Re-measured on 2026-12-09 for I8 (after the review hardening of migration `00008`) on the same laptop and setup, with v0.0.8 (holds sum the history) run interleaved in the same session. The machine was busy with other work (load average 20–50), so only runs of one row compare, and single runs vary by ±15%. Raw outputs, in run order with the load average: [`loadtest/results/2026-12-09/`](loadtest/results/2026-12-09/).

| run | wallets | history per wallet | postings/s, I8 (each run) | postings/s, v0.0.8 (each run) | p50 I8 / v0.0.8 (first run) |
|---|---|---|---|---|---|
| `cycle` (intent + hold + post) | 16 | fresh | 759, 684, 704 | 751, 679, 709 | 17.0 / 16.5 ms |
| `fund` (one deposit, no lock, no balance read) | 16 | fresh | 1 107, 1 223, 1 262 | 1 138, 1 164, 1 254 | 12.1 / 11.9 ms |
| `cycle` | 1 | fresh | 240, 301, 326 | 330, 323 | 82 / 73 ms |
| `cycle` | 1 | 20 000 | 302 | 245 | 78 / 103 ms |
| `cycle` | 1 | 100 000 | 105¹, 326, 331 | 120, 122 | 95 / 239 ms |
| `cycle` | 1 | 300 000 | **291, 335** | **51** | 75 / 583 ms |

¹ p50 95 ms but p99 0.9 s, a burst of noise in the first run; the two later runs gave p99 126 and 113 ms.

For I7 (v0.0.8, a faster day) the same runs gave 977 (`cycle`, 16 wallets), 1 848 (`fund`), and 363 / 266 / 129 / 52 postings/s on one wallet with 0 / 20k / 100k / 300k earlier deposits.

Latencies in the ledger table are per posting transaction. A posting is one ledger transaction with 2 entries.

How to read these numbers:

- **One agent has a ceiling of about 70 to 80 paid requests per second on this machine, whatever the concurrency.** Adding VUs only adds queueing: at 8 VUs `one` already runs at its ceiling, and at 64 VUs the waits become very uneven (p50 0.4 s, p99 9.6 s). The serialized part is about 13 ms per payment: the budget row lock, the wallet advisory lock and the balance read. It does not use much CPU (about 0.4 cores for the gateway and as much for Postgres). This is the cost of I2 (no overspend under concurrency). An agent that needs more must be split into several agents.
- **Since I8 a hold no longer reads the wallet's history.** Up to v0.0.8 `ledger.Hold` summed every entry of the wallet while it held both locks: 363 → 52 postings/s from a fresh wallet to 300 000 earlier deposits, and the k6 `one` scenario fell from 69 to 43 req/s with 100 000. Migration `00008` adds `ledger_account_balances`, one row per wallet/held/escrow account kept by a trigger in the same transaction, and the hold reads that row under the same lock: one wallet now runs at about 300–335 postings/s whether it has 0 or 300 000 earlier deposits, while v0.0.8 fell from about 325 to 51 in the same session. The extra row update per entry statement does not show in `fund` or `cycle` with 16 wallets: three interleaved runs each are within noise of v0.0.8 (an earlier single-run comparison that suggested 9% fewer `fund` postings/s did not reproduce). The end-to-end k6 `one` run with 100 000 deposits was repeated on 2026-12-09 but is not conclusive: 39 and 27 req/s in two runs, against 47 for a fresh wallet in the same session, with long tails (p99 3–5 s) on a machine that was noisy that day. The ledger benchmark isolates the hold and is flat; what else in the HTTP path still depends on history is not established yet.
- **`many` scales sublinearly and nothing is CPU-bound.** Going from 8 to 64 VUs doubles throughput (194 → 387 req/s) while p50 rises from 40 to 152 ms. At 64 VUs the gateway process (gateway, demo seller and mock facilitator together) used 1.2 cores and Postgres 3.2 of the VM's 8. The limit is latency per request (round trips to Postgres through the Docker Desktop VM, commits), not a saturated core. Separate runs of the 32-VU `many` scenario on this laptop gave between 331 and 386 req/s.
- **Each paid request is 6 Postgres transactions** (`xact_commit` per request, read-only included): the agent lookup by API key (read), `idempotency.Begin`, the reservation (budget lock, policy, intent, authorization, ledger hold), signing, loading the accepted requirements (read), and recording the submission. 4 of them write. The run with 100 000 deposits of history measured 8.0 per request. The extra commits were not explained (likely background autovacuum and analyze on the bulk-loaded tables).
- **None of this is a production figure.** The run uses a laptop, Postgres in a VM on tmpfs, and a mock facilitator. A real facilitator adds its settlement latency (seconds onchain) to every request. The indexer, finality poller, recon and batch-settlement path were not under load.

The balance projection is guarded like the ledger: only its `SECURITY DEFINER` triggers write it (a serving role that owns nothing cannot, not even through a trigger of its own on a temporary table, and cannot shadow it with a temporary table: `TestProjectionGuardedAgainstServingRole`), a negative balance is refused at COMMIT (`ledger_no_overdraft`), and `spendgate budgets-reconcile` and `spendgate recon run` (`ledger_projection_drift`) compare it with `SUM(entries)` (ADR-0004).

### End-to-end payment (offline)

`make e2e` runs `test/e2e`. The gateway tests there add Postgres (docker) and drive `/v1/fetch` end to end: pay, settle at finality, index and reconcile (clean, and each injected discrepancy detected), idempotent and concurrent retries, refusals, SSRF, crash recovery and expiry voids, policy limits under 100 concurrent requests, `payTo` rotation, and mandates (approve → pay, price raised after approval → new mandate, reject, expiry) through the admin API. `TestMCPPayThroughGateway` does the same through the MCP tools (in-memory MCP transport): pay, a repeat that does not pay, `get_budget` from held to spent, `approval_required`, failed self-approval, then human approval and payment. The SDK-only test boots an in-process EVM (go-ethereum simulated backend, see [ADR-0003](docs/adr/0003-local-chain-simulated-backend.md)) with an EIP-3009 test token (`"USDC"/"2"`), the SDK facilitator over HTTP, the demo seller and the demo agent. The agent pays 0.01 USDC. The test checks the balances, `authorizationState` and the `AuthorizationUsed`/`Transfer` events. It also checks that a replayed or tampered `PAYMENT-SIGNATURE` is rejected without touching the chain, and that the agent does not sign above its cap or under an unpinned domain. `make contracts` regenerates the token ABI/BIN and Go bindings (needs docker).

### Examples against Polygon Amoy

The agent wallet needs Amoy USDC (`0x41E94Eb019C0762f9Bfcf9Fb1E58725BfB0e7582`, [Circle faucet](https://faucet.circle.com)). The Polygon facilitator pays the gas.

```sh
# terminal 1: seller, charges 0.01 USDC for GET /paid via https://x402-amoy.polygon.technology
PAY_TO=0xSellerAddress go run ./examples/seller/cmd/seller

# terminal 2: agent, pays and prints PAYMENT-RESPONSE (tx hash)
AGENT_PRIVATE_KEY=0x... go run ./examples/agent/cmd/agent -url http://localhost:4021/paid
```

The agent pays only on one network (`-network`, default Amoy `eip155:80002`) and only in allowlisted `(network, asset)` pairs. The SDK signs with the seller's `extra.name`/`extra.version`, so the agent requires them to equal the EIP-712 domain pinned in `internal/config`, and requires the transfer method to be EIP-3009 (a Permit2 requirement is refused). It caps each payment (`-max`, in atomic units) and the signature's validity window (`-max-timeout`, default 300 s).

### Finality probe

```sh
go run ./cmd/finality-probe -interval 10s -out finality.csv   # Polygon PoS mainnet, read-only
```

The probe exits unless the RPC's `eth_chainId` equals `-chain-id` (default 137). Each sample appends a CSV row: `ts, chain_id, latest_number, latest_ts, finalized_number, finalized_ts, lag_blocks, lag_seconds`. `lag_seconds` is the difference between the two blocks' timestamps, not the wall-clock time until a block is finalized. The probe refuses to append to a file with a different header. `finality*.csv` is gitignored.

## License

Apache-2.0
