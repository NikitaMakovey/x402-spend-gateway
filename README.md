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
| I2 | Gateway core: egress proxy, intents, idempotency, ledger hold/post/void, finality poller | next |

Changelog: [CHANGELOG.md](CHANGELOG.md) · Full plan: [docs/iterations.md](docs/iterations.md) · Threat model: [docs/threat-model.md](docs/threat-model.md) · ADRs: [docs/adr](docs/adr)

## Quick start

```sh
cp .env.example .env
make up      # postgres
make test    # unit + e2e (in-process chain, no network)
make run     # curl localhost:8080/healthz
```

### End-to-end payment (offline)

`make e2e` runs `test/e2e`. It boots an in-process EVM (go-ethereum simulated backend, see [ADR-0003](docs/adr/0003-local-chain-simulated-backend.md)) with an EIP-3009 test token (`"USDC"/"2"`), the SDK facilitator over HTTP, the demo seller and the demo agent. The agent pays 0.01 USDC. The test checks the balances, `authorizationState` and the `AuthorizationUsed`/`Transfer` events. It also checks that a replayed or tampered `PAYMENT-SIGNATURE` is rejected without touching the chain, and that the agent does not sign above its cap or under an unpinned domain. `make contracts` regenerates the token ABI/BIN and Go bindings (needs docker).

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
