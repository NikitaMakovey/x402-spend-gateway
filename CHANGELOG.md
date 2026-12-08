# Changelog

All notable changes to this project are documented here.
Format: [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versioning: [SemVer](https://semver.org/) (`v0.0.N` = iteration N of [docs/iterations.md](docs/iterations.md) until `v0.1.0`).

## [Unreleased]

## [v0.0.2] - 2026-12-09 — I1: Walking skeleton

Code scope of I1 is complete. The upstream draft PR (onchain check of default-asset EIP-712 domains) is prepared but not yet opened; tracked as an open item.

### Added
- `test/e2e`: end-to-end `exact` payment in-process. The agent pays 0.01 USDC to the seller through the SDK facilitator.
  - Checks HTTP 200, `PAYMENT-RESPONSE` success, seller +10000 / agent -10000 units, `authorizationState(agent, nonce) == true`, and the settle receipt's `AuthorizationUsed(agent, nonce)` and `Transfer(agent, seller, 10000)` events.
  - A replayed `PAYMENT-SIGNATURE` gets 402 `invalid_exact_evm_nonce_already_used`, with no balance change and no new block.
  - A tampered payment (`validBefore`, `from`, a signature byte, `value`, `to`) gets 402 with the matching error code and never reaches the chain; the untouched original still settles.
  - The agent does not sign when the seller's EIP-712 domain is not the pinned one (`*x402.PaymentError`), or when the price is above its cap.
- `internal/testchain`:
  - go-ethereum simulated backend (v1.17.2, configurable chain id, auto-mining client), funded agent/seller/facilitator accounts, Multicall3 in genesis (code hash checked);
  - `FacilitatorSigner` (`evm.FacilitatorEvmSigner` adapter), and the SDK facilitator served as `/verify` `/settle` `/supported`;
  - direct contract tests for every mock revert path: expired, not yet valid, wrong name/version/chain id/verifying contract, wrong signer, tampered value/payee, high-s, `v` not 27/28, short bytes signature, `receiveWithAuthorization` by a non-payee, onchain replay, transfer after `cancelAuthorization` (and its `AuthorizationCanceled` event), and EIP-1271 wallets (exact magic word accepted; dirty word, zero word or revert rejected).
- `test/contracts/MockUSDC3009.sol`: test-only ERC-20 with EIP-3009, domain `"USDC"/"2"`.
  - `transferWithAuthorization` in v,r,s and bytes forms; `receiveWithAuthorization` and `cancelAuthorization` in v,r,s form only (the SDK does not call FiatToken's bytes overloads of these two); `authorizationState`; EIP-1271 signers, with the returned word compared as `bytes32` as in FiatToken v2.2.
  - Committed ABI/BIN, abigen bindings in `internal/testchain/mockusdc`, and `make contracts` (solc image pinned by digest).
- `examples/seller`: SDK `net/http` middleware, `GET /paid` for 0.01 USDC with an explicit asset and `extra{name,version}`. Configurable for Amoy and `https://x402-amoy.polygon.technology`. `PAY_TO` must be a non-zero hex address. Tests cover config validation and the 402 `PAYMENT-REQUIRED` shape.
- `examples/agent`: SDK `X402Client` with the EVM `exact` scheme and spend controls from the allowlist with a per-payment cap. The agent prints the settlement.
  - `PinnedDomainPolicy` keeps a requirement only if `extra.name`/`extra.version` equal the pinned domain, `extra.assetTransferMethod` is absent or `eip3009` (Permit2 is refused), and `extra.paymentFlow` is absent or `authorization`.
  - `MaxTimeoutPolicy` refuses `maxTimeoutSeconds` above 300 s (`Config.MaxTimeoutSeconds`, CLI `-max-timeout`).
  - The CLI pays on one network only (`-network`, default `eip155:80002`), so it will not pay mainnet USDC unless asked.
- `cmd/finality-probe`: read-only sampler of `latest`/`finalized` heads (Polygon PoS mainnet by default) that appends CSV rows with block and block-timestamp lag. It checks `eth_chainId` against `-chain-id` (default 137), writes a `chain_id` column, and refuses to append to a CSV with a different header.
- ADR-0003: simulated backend instead of anvil in CI. The anvil fork nightly is deferred.
- `make e2e`, `make contracts`.

### Changed
- `internal/config`: `Allowlist` type with `Lookup`. `DefaultAssets` is an `Allowlist`. Tests and examples pass their own allowlist instead of mutating the production one.
- Direct dependency on `github.com/ethereum/go-ethereum v1.17.2` (same version as the SDK).
- `docs/iterations.md`: the ADR numbers reserved for later iterations shift by one (ledger ADR-0004, policy ADR-0005, finality ADR-0006, channel accounting ADR-0007), because ADR-0003 is now the local-chain decision. The I1 DoD records the simulated backend as an accepted deviation from anvil.
- golangci-lint is pinned to v2.15.0 in CI and in `make lint`. The previous `latest` was not reproducible, and an older local binary cannot load a go1.26 module.
- `.gitignore`: `finality*.csv`.

### Upstream
- The Polygon Amoy v2 default asset (`eip155:80002`) is already on x402 `main` (unreleased after v2.33.0). A follow-up test that checks every default asset's `name()`/`version()` onchain is prepared locally and the draft PR is not yet opened. It has no changie fragment: it is test-only, and upstream `go/CONTRIBUTING.md` exempts tests.

## [v0.0.1] - 2026-12-08 — I0: Bootstrap

### Added
- Go module `github.com/NikitaMakovey/x402-spend-gateway`, pinned to x402 Go SDK `v2.33.0`.
- `cmd/gateway` (`spendgate`): `/healthz`, graceful shutdown.
- `internal/config`: allowlist of `(network, asset)` with pinned EIP-712 domains (Amoy USDC `"USDC"/"2"`, Polygon USDC `"USD Coin"/"2"`).
- CI (lint + race tests), Makefile, docker-compose (Postgres 17), `.env.example`.
- ADR-0001 (build on official SDK), ADR-0002 (buyer-side gateway; off-chain vs onchain enforcement), threat model, iteration plan.

### Verified
- `x402BatchSettlement` is deployed on Polygon Amoy at `0x4020074e9dF2ce1deE5A9C1b5c3f541D02a10003` (`eth_getCode` non-empty, 2026-12-08).

[Unreleased]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.2...HEAD
[v0.0.2]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.1...v0.0.2
[v0.0.1]: https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.1
