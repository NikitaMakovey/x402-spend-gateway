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
| I3 | Policy engine + human-approved mandates | next |

Changelog: [CHANGELOG.md](CHANGELOG.md) · Full plan: [docs/iterations.md](docs/iterations.md) · Threat model: [docs/threat-model.md](docs/threat-model.md) · ADRs: [docs/adr](docs/adr)

## Quick start

```sh
cp .env.example .env   # and create signer.key (see Gateway below)
make up      # postgres
make test    # unit + e2e (in-process chain, no network); Postgres tests use docker via testcontainers, skipped without it
make db-test # only the Postgres-backed packages; fails without docker or SPENDGATE_TEST_DATABASE_URL
make migrate # apply migrations to DATABASE_URL
make run     # loads .env (DATABASE_URL, RPC_URL, SIGNER_KEY_FILE are required); curl localhost:8080/healthz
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

### End-to-end payment (offline)

`make e2e` runs `test/e2e`. The gateway tests there add Postgres (docker) and drive `/v1/fetch` end to end: pay, settle at finality, idempotent and concurrent retries, refusals, SSRF, crash recovery and expiry voids. The SDK-only test boots an in-process EVM (go-ethereum simulated backend, see [ADR-0003](docs/adr/0003-local-chain-simulated-backend.md)) with an EIP-3009 test token (`"USDC"/"2"`), the SDK facilitator over HTTP, the demo seller and the demo agent. The agent pays 0.01 USDC. The test checks the balances, `authorizationState` and the `AuthorizationUsed`/`Transfer` events. It also checks that a replayed or tampered `PAYMENT-SIGNATURE` is rejected without touching the chain, and that the agent does not sign above its cap or under an unpinned domain. `make contracts` regenerates the token ABI/BIN and Go bindings (needs docker).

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
