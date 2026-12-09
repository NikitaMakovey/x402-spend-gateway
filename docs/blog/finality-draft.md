# Draft (post 2): Finality, milestone stalls and ledger↔chain reconciliation on Polygon PoS

Status: outline with a first, short measurement (§0). Numbers still marked `TODO(data)` need a longer probe run or another named, reproducible source before publishing.

## 0. Data

### First run: 10 minutes per network, 2026-12-09

| | Polygon PoS mainnet (`eip155:137`) | Amoy (`eip155:80002`) |
|---|---|---|
| Window (UTC) | 2026-12-09 10:21:17 – 10:31:12 | 2026-12-09 10:21:17 – 10:31:12 |
| RPC (host) | `polygon-bor-rpc.publicnode.com` | `polygon-amoy-bor-rpc.publicnode.com` |
| Samples (5 s interval) | 120, 0 failed | 120, 0 failed |
| Average block time over the window | 1.50 s | 1.00 s |
| `lag_blocks` p50 / p90 / p99 / max (min) | 2 / 2 / 3 / 3 (1) | 2 / 2.1 / 4 / 4 (0) |
| `lag_seconds` p50 / p90 / p99 / max (min) | 3 / 3 / 5 / 5 s (1) | 2 / 2.1 / 4 / 4 s (0) |
| Consecutive samples where `finalized_number` did not increase | 0 | 0 |
| Negative lag (finalized above latest) | 0 | 0 |

Method: `cmd/finality-probe` at commit `a145b9d`, one process per network, run side by side, read-only (`eth_chainId` once, then the `finalized` header and the `latest` header per sample, in that order):

```sh
go run ./cmd/finality-probe -chain-id 137   -interval 5s -out finality-137.csv
go run ./cmd/finality-probe -chain-id 80002 -rpc https://polygon-amoy-bor-rpc.publicnode.com -interval 5s -out finality-80002.csv
```

Each process was stopped after 10 minutes. Percentiles are linear interpolation over the 120 rows of each CSV. `lag_seconds` is the difference between the two blocks' timestamps, not the wall-clock time until a block is finalized. The two headers of a sample come from two RPC calls (finalized first), so a block produced between them can add one to the lag.

What this sample supports, and what it does not:
- In a quiet 10-minute window, `finalized` trailed `latest` by 2–3 blocks (3–5 s) on mainnet and 0–4 blocks (≤ 4 s) on Amoy, consistent with Polygon's documented 2–5 s.
- At a 5 s interval `finalized` advanced on every sample on both networks (by 2–5 blocks on mainnet, 2–8 on Amoy): no stall, not even a short one. 10 minutes cannot say anything about the rate of stalls like September 2025's; that needs days of data.
- 0 negative lags: this endpoint answered consistently during the run. Load-balanced RPCs answering from different backends remain a design input (§4), not an observation.

### Still to collect
- A multi-day mainnet run (`TODO(data): N days`, 10 s interval) for the tail of the distribution and the longest non-increasing run (a lower bound on a stall at the probe's resolution).
- Two public RPCs side by side, to measure how often they disagree on the finalized head at the same instant (§4): `TODO(data)`.
- Reorgs above the finalized head from a read-only indexer with staging (`StagingDropped`): `TODO(data)`.
- Columns available in every CSV: `ts, chain_id, latest_number, latest_ts, finalized_number, finalized_ts, lag_blocks, lag_seconds`. The analysis is a dozen lines (sorted percentiles, consecutive differences of `finalized_number`); it will ship next to the CSVs with the post, not in this repo's runtime.

## 1. Hook
- An agent paid; the seller says "settled". When is it safe for the buyer's ledger to say so?
- Thesis: post only on the `finalized` block (state read at its hash), alert when finality stops, and check the ledger against the chain independently.

## 2. What finality means on Polygon PoS today
- Bor blocks (~2 s) and Heimdall v2 milestones; the `finalized` tag follows milestones. Cite the Polygon docs (finality page, Heimdall v2 milestones) for the documented 2–5 s.
- Our measurement (§0, 10 minutes, 2026-12-09): median `lag_blocks` 2 on both networks; median `lag_seconds` 3 s on mainnet, 2 s on Amoy; max 5 s and 4 s. During planning a single spot check had shown `finalized` one block behind `latest`. A multi-day distribution replaces this before publishing.
- Why `latest − N confirmations` is not finality (a guess about reorg depth) and why we keep it only as a dev fallback (`FINALITY_DEPTH`).

## 3. When finality stops: the September 2025 milestone stall
- What happened, from public sources only (The Block, 2025-09-10; Polygon's own post-mortem if one is published): milestones stopped for roughly 10–15 minutes and a hard fork fixed it. `TODO(source): link the post-mortem and quote the exact duration and the affected heights, if public.`
- What a buyer-side gateway should do during a stall:
  - not fall back to unfinalized blocks;
  - keep holds (budget reserved, no overspend), settle nothing, void nothing;
  - alert: the indexer's `INDEXER_STALL_AFTER` (60 s by default) and why that number (an order of magnitude above normal finality, far below the incident).
- Did our probe see any stall? Not in the first 10 minutes (§0: `finalized_number` increased on every 5 s sample). `TODO(data): longest run of non-increasing finalized_number over a multi-day run; whether it lines up with any public incident report.`

## 4. Trust the RPC less (I8)
- Load-balanced RPCs: the same height answered by different backends. Reading state at the block **hash** (EIP-1898) instead of the number.
- The indexer's cursor check: the stored finalized block must keep its hash on the node, or the indexer halts and settlement pauses.
- Two-RPC quorum on the finalized hash; what it does not cover (log completeness).
- `TODO(data): how often two public RPCs disagree on the finalized head number at the same instant (run two probes side by side), and whether they ever disagreed on a hash at the same height.`

## 5. Staging: watching reorgs without trusting them
- Unfinalized blocks with `parent_hash` continuity; on reorg, drop everything above the fork point. The ledger never reads staging.
- Test: go-ethereum simulated backend `Fork(parentHash)` (`internal/indexer` `TestIndexerStagingReorg`).
- On mainnet: `TODO(data): reorgs seen above finalized over the run, max depth`.

## 6. Reconciliation: six ways the ledger and the chain can disagree
- One table with the six kinds and a one-line example each (from ADR-0006 and the e2e tests).
- The balance equation: `balanceOf@B = wallet + held − in_transit + posted_ahead`, and why the two timing terms are needed (poller and indexer see different finalized heads).
- Demo: inject each discrepancy on the simulated chain (`go test ./test/e2e -run TestReconcile -v`) and show the JSON report. `TODO(data): a one-day reconciliation report on Amoy with real payments (plan's I4 demo).`

## 7. What I would do differently / open questions
- Metrics instead of log alerts (I7): finalized lag, stall duration, discrepancies by kind.
- Multicall3 for balances; log completeness against a lagging backend.
- `cancelAuthorization` and how the event table makes it safe to support.

## Appendix
- Reproduction commands and probe commit (§0), CSV schema, the analysis script.
- Links: ADR-0004, ADR-0006, threat model rows for finality and RPC.
