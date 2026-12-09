# Draft (post 2): Finality, milestone stalls and ledger↔chain reconciliation on Polygon PoS

Status: outline. Every number marked `TODO(data)` must come from `cmd/finality-probe` CSVs (or another named, reproducible source) before publishing. Nothing in this draft is a measurement yet.

## 0. Data to collect first
- Probe runs (read-only, public RPCs):
  - mainnet: `go run ./cmd/finality-probe -chain-id 137 -interval 10s -out finality-137.csv` for at least `TODO(data): N days`;
  - Amoy: `go run ./cmd/finality-probe -chain-id 80002 -rpc https://polygon-amoy-bor-rpc.publicnode.com -interval 10s -out finality-80002.csv`.
- Record for each run: start and end time (UTC), RPC endpoint (host only), sample count, failed samples (stderr lines), the probe's commit.
- Columns available: `ts, chain_id, latest_number, latest_ts, finalized_number, finalized_ts, lag_blocks, lag_seconds` (`lag_seconds` is the difference of block timestamps, not wall-clock time to finality).
- Derived series to compute (script to be added next to the CSVs, not in this repo's runtime):
  - distribution of `lag_blocks` and `lag_seconds`: p50 / p90 / p99 / max: `TODO(data)`;
  - samples where `finalized_number` did not increase between consecutive samples, and the longest such run (a lower bound on a stall at 10 s resolution): `TODO(data)`;
  - samples with negative lag (load-balanced RPC answering from different backends): count `TODO(data)`;
  - if staging is enabled on a read-only indexer: number and depth of reorgs observed above the finalized head (`StagingDropped` in the indexer log): `TODO(data)`.

## 1. Hook
- An agent paid; the seller says "settled". When is it safe for the buyer's ledger to say so?
- Thesis: post only on the `finalized` block (state read at its hash), alert when finality stops, and check the ledger against the chain independently.

## 2. What finality means on Polygon PoS today
- Bor blocks (~2 s) and Heimdall v2 milestones; the `finalized` tag follows milestones. Cite the Polygon docs (finality page, Heimdall v2 milestones) for the documented 2–5 s.
- Our measurement: `TODO(data): median lag_blocks / lag_seconds on mainnet`, `TODO(data): same on Amoy`. During planning a single spot check showed `finalized` one block behind `latest`; replace it with the distribution.
- Why `latest − N confirmations` is not finality (a guess about reorg depth) and why we keep it only as a dev fallback (`FINALITY_DEPTH`).

## 3. When finality stops: the September 2025 milestone stall
- What happened, from public sources only (The Block, 2025-09-10; Polygon's own post-mortem if one is published): milestones stopped for roughly 10–15 minutes and a hard fork fixed it. `TODO(source): link the post-mortem and quote the exact duration and the affected heights, if public.`
- What a buyer-side gateway should do during a stall:
  - not fall back to unfinalized blocks;
  - keep holds (budget reserved, no overspend), settle nothing, void nothing;
  - alert: the indexer's `INDEXER_STALL_AFTER` (60 s by default) and why that number (an order of magnitude above normal finality, far below the incident).
- Did our probe see any stall? `TODO(data): longest run of non-increasing finalized_number; whether it lines up with any public incident report.`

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
- Reproduction commands, probe commit, CSV schema, the analysis script.
- Links: ADR-0004, ADR-0006, threat model rows for finality and RPC.
