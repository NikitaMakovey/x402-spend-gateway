# Batch-settlement contract artifacts

`solc-input.json` is a self-contained solc standard-JSON input (all 36 sources
inlined, sha256 `530558b600f934777c2fdd83e4f590b9cade2f298489b4a32931e852b0e8e1a1`).

| Source | Commit | License |
|---|---|---|
| x402 `contracts/evm/src` (`x402BatchSettlement.sol`, `periphery/*`, `interfaces/*`) | x402-foundation/x402 `0e6e8c55d86b4f14234fb6e49a4052074fb93e57` | Apache-2.0 |
| OpenZeppelin Contracts (`lib/openzeppelin-contracts`, the x402 submodule pin) | `fcbae5394ae8ad52d8e580a3477db99814b9d565` | MIT |

Compiler: `ethereum/solc:0.8.28@sha256:b3b83d65e1eae916b58e0c19b9051afa7ffc93e00f8210196639dee794a2a98a`,
optimizer on (200 runs), `evmVersion` cancun, `viaIR` false, metadata
`bytecodeHash: none`, `appendCBOR: false` (the upstream `foundry.toml`).

`make contracts-batch` compiles the input, writes `x402BatchSettlement.json`
and `ERC3009DepositCollector.json` (abi, bytecode, deployedBytecode,
immutableReferences), their init code alone (`*.initcode.hex`, for
`deploy/e2e-batch/deploy.sh`), the ABI-only bindings in `internal/channels/bscontract`
and their runtime code (`runtime.json`, used by the gateway's startup code
check), and **fails** unless the CREATE2 addresses through the deterministic
deployer `0x4e59b44847b379578588920cA78FbF26c0B4956C` with the upstream salts
are the canonical ones:

| Contract | Salt | Address |
|---|---|---|
| x402BatchSettlement | `0x…e000000005be885c` | `0x4020074e9dF2ce1deE5A9C1b5c3f541D02a10003` |
| ERC3009DepositCollector (arg: settlement) | `0x…1800000007a95284` | `0x4020806089470a89826cB9fB1f4059150b550004` |

`create2-deployer.runtime.hex` is the runtime code of the Arachnid
deterministic deployment proxy (MIT); tests put it in genesis.
