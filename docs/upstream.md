# Upstream contributions

**Status: prepared, not opened.** No pull request or issue has been opened in the x402 Foundation repository or in x402-rs. Opening one is the maintainer's (owner's) decision; this page describes what is ready.

## x402 Foundation Go SDK: check default asset EIP-712 domains onchain

Proposed title: `test(go): check default asset EIP-712 domains onchain`. To be opened as a draft.

### What

An opt-in integration test, `TestEVMDefaultAssetsEIP712DomainOnchain`, in `go/test/integration/evm_default_assets_test.go`. For each network in `EVM_DEFAULT_ASSET_RPC_URLS` (`CAIP-2=URL`, comma-separated) it checks that the RPC serves the expected chain id, then calls `name()` and `version()` on every EIP-3009 / EIP-2612 default asset and compares the results with `evm.DefaultAssets`. Permit2-only assets are skipped, because they are not signed under their own domain. The test is read-only and skipped when the variable is unset, so upstream CI is unchanged.

### Why

`DefaultAssets` hard-codes the EIP-712 `name`/`version` the client signs under, and the value is network-specific: Circle USDC is `"USD Coin"` on Polygon PoS (`eip155:137`) and `"USDC"` on Polygon Amoy (`eip155:80002`). The unit tests do not catch a wrong entry. It shows up only at verify time, as `invalid_exact_evm_signature` or a token-name mismatch, after the client has already signed. This gateway pins the same domains in `internal/config` and refuses a requirement whose `extra.name`/`extra.version` differs (I1, [ADR-0003](adr/0003-local-chain-simulated-backend.md)); the upstream test would protect every SDK user.

The plan's original contribution, adding the v2 default asset for `eip155:80002`, is no longer needed: that entry landed on the foundation's `main` after v2.33.0. The test above is what remains.

### How it was tested (locally)

```
EVM_DEFAULT_ASSET_RPC_URLS="eip155:80002=<amoy rpc>,eip155:137=<polygon rpc>,eip155:84532=<base sepolia rpc>" \
  go test -count=1 -run TestEVMDefaultAssetsEIP712DomainOnchain -v ./test/integration/
--- PASS (eip155:80002, eip155:137, eip155:84532)
```

Negative check: with the Amoy entry changed to `Name: "USD Coin"` on a local branch, the test fails with `0x41E9…7582 name() = "USDC", default asset has "USD Coin"`. Upstream `make lint`: 0 issues.

### Trade-offs

- RPC URLs come from the environment rather than a hard-coded table: the repository should not add public endpoints.
- An integration test, not a CI job: a scheduled job over all networks needs RPC secrets, which is the maintainers' call.
- Test-only, no SDK behaviour change, so no changelog fragment (upstream `go/CONTRIBUTING.md` exempts test-only changes).

### AI disclosure

The foundation has an AI policy. The PR text discloses that most of the change was drafted with an AI coding assistant (Claude), and that the author reviewed the code and ran the test against live RPCs, including the negative check.

## x402-rs: `batch-settlement`

Planned in I0: an issue in [x402-rs](https://github.com/x402-rs/x402-rs) proposing a `batch-settlement` implementation, pointing at [x402-batch-settlement-rs](https://github.com/NikitaMakovey/x402-batch-settlement-rs) (verifier, hub, Go SDK test vectors, the cross-repo e2e). **Not opened.**
