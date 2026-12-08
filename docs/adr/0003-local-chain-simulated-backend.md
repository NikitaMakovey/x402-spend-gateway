# ADR-0003: Local chain for tests: go-ethereum simulated backend, not anvil

Status: accepted · 2026-12-09

## Context
I1 needs an end-to-end `exact` payment against a real EVM: an EIP-3009 token, the SDK facilitator that simulates and broadcasts `transferWithAuthorization`, and balance checks. The plan assumed anvil (Foundry) in CI. That means installing Foundry in every CI job, managing an external process, and either deploying FiatToken v2.2 (a proxy and initializer chain) or forking Amoy over a public RPC, which is flaky.

The SDK facilitator calls (`mechanisms/evm/exact/facilitator`, v2.33.0):
- `transferWithAuthorization(..., uint8 v, bytes32 r, bytes32 s)` for 65-byte signatures and the `bytes signature` overload for smart wallets, both as `eth_call` (simulation) and as a transaction;
- `authorizationState`, `balanceOf`, `name()`, `version()`, batched through Multicall3 `tryAggregate` at `0xcA11…CA11` when diagnosing a failed simulation;
- `eth_getCode` for the payer and the asset.

## Decision
- Use `github.com/ethereum/go-ethereum/ethclient/simulated` (same go-ethereum version as the SDK, v1.17.2) in-process. `internal/testchain` boots it with a configurable chain id, funded agent/seller/facilitator accounts, and Multicall3 runtime code in genesis. The code was fetched once from Amoy and its code hash is checked in a test.
- Deploy `test/contracts/MockUSDC3009.sol`, a minimal ERC-20 with EIP-3009 (both `transferWithAuthorization` overloads; `receiveWithAuthorization` and `cancelAuthorization` in v,r,s form only; `authorizationState`; events; EIP-1271 signers), EIP-712 domain `"USDC"/"2"` as on Amoy, and FiatToken-compatible revert strings, because the SDK maps errors by substring. Every revert path is tested by calling the contract directly (`internal/testchain/mock_test.go`), since the SDK's off-chain checks stop bad payloads before they reach it. ABI/BIN and abigen bindings are committed. `make contracts` regenerates them (solc 0.8.28 in docker, image pinned by digest).
- `testchain.Client` mines a block after every accepted transaction, so receipt waits never stall.
- The mock facilitator is the SDK `X402Facilitator` with the `exact` EVM scheme and our `FacilitatorEvmSigner` adapter, served over `httptest` in the wire format of the SDK `HTTPFacilitatorClient`.

## Consequences
- `go test ./...` runs the e2e in about 2 s, with no Foundry, docker or network needed. CI stays a plain Go job.
- We test against a mock token, not Circle's FiatToken bytecode. Gaps: no blacklist or pause, and no proxy. An **anvil fork of Amoy as a nightly job** (real USDC, funded through `anvil_setStorageAt` or impersonation) is deferred. It is timeboxed to 4 h and does not block I1.
- The simulated backend has no real finality (`finalized` lags by a fixed dev epoch). Finality and reorg tests in I4 will need anvil or a fake head source.
- go-ethereum's node packages add indirect dependencies (pebble, etc.) to `go.mod`. `internal/testchain` is a regular package (it imports `testing`), but only test code imports it, so only test binaries link them. `cmd/gateway` does not (checked with `go list -deps ./cmd/gateway`).
