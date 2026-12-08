# Changelog

All notable changes to this project are documented here.
Format: [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versioning: [SemVer](https://semver.org/) (`v0.0.N` = iteration N of [docs/iterations.md](docs/iterations.md) until `v0.1.0`).

## [Unreleased]

## [v0.0.1] - 2026-12-08 — I0: Bootstrap

### Added
- Go module `github.com/NikitaMakovey/x402-spend-gateway`, pinned to x402 Go SDK `v2.33.0`.
- `cmd/gateway` (`spendgate`): `/healthz`, graceful shutdown.
- `internal/config`: allowlist of `(network, asset)` with pinned EIP-712 domains (Amoy USDC `"USDC"/"2"`, Polygon USDC `"USD Coin"/"2"`).
- CI (lint + race tests), Makefile, docker-compose (Postgres 17), `.env.example`.
- ADR-0001 (build on official SDK), ADR-0002 (buyer-side gateway; off-chain vs onchain enforcement), threat model, iteration plan.

### Verified
- `x402BatchSettlement` is deployed on Polygon Amoy at `0x4020074e9dF2ce1deE5A9C1b5c3f541D02a10003` (`eth_getCode` non-empty, 2026-12-08).

[Unreleased]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.1...HEAD
[v0.0.1]: https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.1
