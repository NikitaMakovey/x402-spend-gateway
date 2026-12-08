# x402-spend-gateway

[![go](https://github.com/NikitaMakovey/x402-spend-gateway/actions/workflows/go.yml/badge.svg)](https://github.com/NikitaMakovey/x402-spend-gateway/actions/workflows/go.yml)

Buyer-side spend gateway for x402 agents: spending policies, human-approved mandates, a double-entry ledger, and onchain reconciliation, targeting Polygon (Amoy testnet first).

> Built on the official [x402 Go SDK](https://github.com/x402-foundation/x402) (`go/v2`, pinned to v2.33.0).
> Not affiliated with the x402 Foundation, Coinbase, or Polygon Labs.

## Why

The x402 SDK caps a single payment (`SpendControls`). Agents also need daily and per-counterparty budgets, escalation to a human above a threshold, exactly-once accounting under retries, and an independent check of the ledger against the chain. This gateway runs **in front of the agent**, before anything is signed, because the seller chooses the facilitator.

## Status

| Iteration | Scope | State |
|---|---|---|
| I0 | Bootstrap: CI, `/healthz`, ADR-0001/0002 | done · [v0.0.1](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.1) |
| I1 | Walking skeleton: e2e `exact` payment on SDK (simulated chain + EIP-3009 mock, SDK facilitator/seller/client), finality probe, ADR-0003 | done · [v0.0.2](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.2) (upstream PR pending) |
| I2 | Gateway core: egress proxy, intents, idempotency, ledger hold/post/void, finality poller ([ADR-0004](docs/adr/0004-ledger-hold-post-void-idempotency.md)) | done · [v0.0.3](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.3) |
| I3 | Policy engine + human-approved mandates, admin API, `spendctl` ([ADR-0005](docs/adr/0005-offchain-policy-vs-onchain-session-keys.md)) | done · [v0.0.4](https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.4) |
| I5 | Thin MCP server (`pay`, `get_budget`, `request_mandate`) | next |

Changelog: [CHANGELOG.md](CHANGELOG.md) · Full plan: [docs/iterations.md](docs/iterations.md) · Threat model: [docs/threat-model.md](docs/threat-model.md) · ADRs: [docs/adr](docs/adr)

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
bin/spendgate fund -amount 1000000 -ref <faucet tx hash>   # record the wallet's USDC in the ledger (until the I4 indexer does it)
bin/spendgate serve                                # 127.0.0.1:8080, poller and recovery job included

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

### End-to-end payment (offline)

`make e2e` runs `test/e2e`. The gateway tests there add Postgres (docker) and drive `/v1/fetch` end to end: pay, settle at finality, idempotent and concurrent retries, refusals, SSRF, crash recovery and expiry voids, policy limits under 100 concurrent requests, `payTo` rotation, and mandates (approve → pay, price raised after approval → new mandate, reject, expiry) through the admin API. The SDK-only test boots an in-process EVM (go-ethereum simulated backend, see [ADR-0003](docs/adr/0003-local-chain-simulated-backend.md)) with an EIP-3009 test token (`"USDC"/"2"`), the SDK facilitator over HTTP, the demo seller and the demo agent. The agent pays 0.01 USDC. The test checks the balances, `authorizationState` and the `AuthorizationUsed`/`Transfer` events. It also checks that a replayed or tampered `PAYMENT-SIGNATURE` is rejected without touching the chain, and that the agent does not sign above its cap or under an unpinned domain. `make contracts` regenerates the token ABI/BIN and Go bindings (needs docker).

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
