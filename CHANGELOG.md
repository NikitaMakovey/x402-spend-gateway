# Changelog

All notable changes to this project are documented here.
Format: [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versioning: [SemVer](https://semver.org/) (`v0.0.N` = iteration N of [docs/iterations.md](docs/iterations.md) until `v0.1.0`).

## [Unreleased]

## [v0.1.0] - 2026-12-09 — I8: Publication

I8: publication. First minor release: all planned iterations (I0–I8, R1, R2) are done.

### Added
- `make demo` (`scripts/demo.sh`, `demo/`): the narrated money-invariants demo, offline on a local stack. 13 PASS lines, each verified against Postgres and the chain:
  1. 100 concurrent paid requests against a budget for 5: exactly 5 paid, 95 `policy_denied`; `spent` = the limit; the seller's onchain delta = `expense:{origin}`.
  2. `kill -9` of the gateway with 20 payments in flight (killed once at least 8 are signed), restart, retries with the same `Idempotency-Key`s until every key has a final answer (failing otherwise): each answer matches its intent (200: settled; 402, or 409 `intent_resolved` for a late retry: signed and voided after `validBefore`; 409 `intent_resolved`: unsigned and voided by recovery); exactly one intent, hold and nonce per key and one post or void per intent; every signed void happened when the chain's clock was past `validBefore` (a watcher reads the chain when a void appears); a "late seller" replays every stored signature with `transferWithAuthorization` and each must revert; onchain transfers = settled intents.
  3. 1000 paid requests → 1000 vouchers → 1 claim transaction by the Rust hub; expense = onchain `totalClaimed` delta; claimed ≤ signed ceiling.
  4. Recon clean; then a transfer with the agent key outside the gateway (`onchain_no_intent`, `wallet_balance_drift`) and a tampered balance projection (`ledger_projection_drift`).
  - Stack: `deploy/e2e-batch/compose.yaml` as compose project `x402-demo` on its own ports: anvil with MockUSDC (EIP-3009) and the official batch-settlement contracts, Postgres, the Rust hub (`x402-batch-settlement-rs` v0.0.2, built once from `HUB_REPO_DIR` or a clone of the tag). The x402 SDK exact facilitator with a local signer and SDK-middleware sellers run in the demo process; the gateway runs as a child process (indexer, finality poller, recovery job) so it can be killed.
  - `make demo-down`, `DEMO_OFFLINE=1` (no downloads: `GOPROXY=off`, `--pull never`, no hub clone or build), `DEMO_PROJECT` (compose project; default `x402-demo`), `DEMO_*_PORT`, `DEMO_KEEP`, `DEMO_PACE` (pauses for recording), `DEMO_VOUCHERS`; `docs/demo.tape` for vhs. The demo program is built before the stack starts, and the stack is removed on any failure or Ctrl-C (unless `DEMO_KEEP`). The hub image is tagged with `git describe --tags --always --dirty` of its source. The gateway child answers with its pid, so a stale process on the gateway port is detected at start.
  - Measured from a fresh clone on an M1 Pro laptop: 83 s with warm docker images and Go caches (also after the review changes, 13 checks), 113 s with an empty Go build cache (README). A fully cold machine also downloads about 1 GB of Go modules and 2.5 GB of images and builds the hub image once (about 3 min).
- Account balance projection (migration `00008_ledger_balances`):
  - `ledger_account_balances`: one row per wallet, held, escrow and escrow_held account (balance and entry count), backfilled by the migration and maintained by a statement-level `AFTER INSERT` trigger on `ledger_entries` in the same transaction (rows locked in `account_id` order). Sink accounts (`expense:*`, `equity:*`) are not projected.
  - Guarded: the application cannot insert, update, delete or truncate it. The trigger functions are `SECURITY DEFINER` with `EXECUTE` revoked from `PUBLIC` and check the table they fire on; the guard trigger accepts only writes from a trigger running as the owner. A deferred constraint trigger `ledger_no_overdraft` refuses a negative balance at COMMIT (database backstop of the hold's check, `ledger.IsOverdraft`). The backfill refuses a ledger that already has a negative projected account, and waits at most 5 s (`lock_timeout`) for the ledger table locks.
  - `ledger.Hold` (and the channel deposit hold) read the wallet's balance from the projection under the same wallet lock. `channels_assert_consistent` reads it too, and so does the channel `rebalance` (new `ledger.ProjectedBalance`) on every voucher, deposit, claim and refund.
  - `ledger.CheckProjection` compares each projected row with `SUM(entries)` and the entry count; `spendgate budgets-reconcile` runs it; recon reports `ledger_projection_drift`.
  - Tests: `TestProjectionFollowsLedger`, `TestProjectionGuarded`, `TestProjectionGuardedAgainstServingRole` (as a role with the serving grants: attaching the projection functions to a temporary table, shadowing the projection with a temporary table inside the overdraft check), `TestProjectedBalance`, `TestNoOverdraftBackstop`, `TestCheckProjectionDetectsDrift`, `TestProjectionUnderConcurrency` (16 workers), the projection invariant in `TestLedgerProperties` (rapid), `internal/store` `TestBalanceProjectionBackfill` (migrate down to 7, write, refuse a negative legacy account, up to 8, check), `TestTriggerFunctionsPinSearchPath`, `test/e2e` `TestReconcileLedgerProjectionDrift`.
- `docs/upstream.md`: the prepared upstream contribution (an onchain check of the SDK's default asset EIP-712 domains) and the planned x402-rs issue. Neither has been opened.
- `docs/blog/finality-draft.md`: first `cmd/finality-probe` data, 10 minutes per network on 2026-12-09 (120 samples each, 5 s interval, publicnode RPCs): `finalized` trailed `latest` by a median of 2 blocks on both networks (3 s on mainnet, 2 s on Amoy), max 3 blocks / 5 s and 4 blocks / 4 s, no stall, no negative lag.

### Security
- Trigger functions run with `search_path` pinned to their schema, then `pg_temp` (migration `00008`). Before, a role that does not own the schema could create a temporary table named like a ledger or budget table and have it shadow the real one inside the triggers of its own session (for example the overdraft check).
- Budgets (pre-existing since v0.0.4, I3): `budgets_guard` accepted a change of `spent`/`held` from any trigger (depth ≥ 2), so a role with `UPDATE` on `budgets` (the serving role needs it for `limit_amount`) could reset them from a trigger on a temporary table. The budget projection functions now run as the owner (`SECURITY DEFINER`, `EXECUTE` revoked from `PUBLIC`) and the guard also requires the owner; ADR-0004 grants the serving role only `UPDATE (limit_amount, updated_at)` on `budgets` and `counterparty_usage`. Test: `internal/budgets` `TestProjectionGuardedAgainstServingRole`.
- Deployments where the gateway connects as the table owner were not exposed to either (the owner can disable triggers anyway); ADR-0004 recommends a separate serving role.

### Fixed
- Lock order with the balance projection: the indexer records wallet funding after the channel events of a range, and the request path's reservations (`payments.Reserve`, `channels.ReserveDeposit`, `channels.ReserveVoucher`) run a deadlock or serialization victim again (`store.InTxRetry`, 3 attempts; `TestInTxRetryRunsDeadlockVictimAgain`). ADR-0004 documents the order and the residual cycle with the indexer.

### Changed
- README: a new top (one sentence, five invariants linked to their tests, two load numbers labelled mock facilitator / dev laptop, the Rust repository, the upstream status), a `make demo` section, and the I8 ledger benchmark. One wallet now holds at about 300–335 postings/s with 0 to 300 000 earlier deposits; in the same session v0.0.8 fell from about 325 to 51. `fund` and `cycle` with 16 wallets are within noise of v0.0.8 over three interleaved runs each. Raw outputs in `loadtest/results/2026-12-09/`.
- `docs/iterations.md` is now an English translation, condensed, with the status of every iteration and links to the releases; the original Russian plan moved unchanged to `docs/ru/iterations.md`. The remaining Russian text in `docs/` and the code (an ADR quote, a CHANGELOG entry, a test string) is in English.
- ADR-0004: the balance projection replaces "balances are computed with `sum()`". Threat model: a row for the projection.
- `deploy/e2e-batch/compose.yaml`: the hub image (`HUB_IMAGE`) and the hub ports (`E2E_BATCH_HUB_PORT`, `E2E_BATCH_HUB_ADMIN_PORT`) are configurable, so `make demo` and `make e2e-batch` can run side by side. Defaults are unchanged.
- `loadtest` comments: holds read the projection, so `-history`/`-prefill` now check that history does not slow a hold down.

## [v0.0.8] - 2026-12-09 — I7: Observability, load tests, threat model

I7: observability, load tests and the final threat-model pass.

### Added
- OpenTelemetry tracing (`internal/telemetry`).
  - Off by default. The standard `OTEL_*` variables turn on OTLP export (http/protobuf or grpc).
  - otelhttp on the agent and admin listeners and on the egress client; otelpgx on the pgx pool (statement text only).
  - Spans for reserve, budget lock, policy evaluation, ledger hold, signing, send, record submission and the channel lease, and root spans for the indexer, finality, recovery and recon jobs.
  - Every span is redacted before export. `url.full` keeps only scheme, host and path, and `url.query`/`url.fragment` become `REDACTED`. In every other attribute, event, status description and span name, each URL loses its userinfo and everything from its first `?` or `#` to its end, whatever characters the query contains (quotes and angle brackets included). No headers are recorded.
  - Sellers receive no trace context. An agent's `traceparent` only links to the gateway's trace and cannot join it.
- Prometheus `GET /metrics` on the admin listener, or on its own listener with `METRICS_ADDR` (metrics only, never the admin API; it may not share a port with `HTTP_ADDR` or `ADMIN_ADDR`). Never on the agent listener. Labels come from closed sets:
  - HTTP latency histograms (status codes net/http does not know are counted as `code="other"`);
  - fetch outcomes, payments by scheme, policy denials by reason, finality resolutions and recon runs;
  - intents by state, ledger postings by kind, open recon discrepancies by kind, and channel held, escrow and claimed, from the database. One background refresh at a time, at most every 10 s; a scrape waits at most 2 s for it and is otherwise served the previous result;
  - indexer metrics: finalized block, head age and time since the head last changed, cursor lag, and the halted, stalled and behind flags;
  - `spendgate_batch_settlement_state` (the startup contract code check) and `spendgate_batch_corrective_failures_total` (a corrective 402 that would pay twice), so every `ALERT` log line has a metric.
- `deploy/observability` and `make obs-up` / `make obs-down`: an OTel collector, Jaeger, Prometheus and Grafana with the provisioned `spendgate` dashboard. All images are pinned by digest and bound to loopback. Alert rules cover every `ALERT` plus a gateway that is down and an indexer that never read a finalized head. `make obs-check` validates them and runs their promtool unit tests.
- Load tests (mock facilitator, no chain):
  - `internal/mockfacilitator`: an SDK facilitator with an in-memory EVM signer. It performs real EIP-712 recovery, refuses replays and keeps no chain.
  - `loadtest/loadenv`: the gateway, the demo seller and the mock facilitator in one process. `-history N` gives every wallet N earlier deposits.
  - `loadtest/k6/fetch.js`: the `many` (each VU pinned to its own agent) and `one` scenarios, closed loop.
  - `loadtest/ledgerbench`: postings/s and payments/s in the `cycle` and `fund` modes; `-prefill N` for wallets with history.
  - `make load`: a fresh gateway per run, an unmeasured warm-up, a VU sweep (`LOAD_VUS="8 16 32 64"`), the CPU time of the gateway process and the Postgres container, and `xact_commit` per paid request. `make bench-ledger`: fresh wallets, then one wallet with 0 to 300 000 earlier deposits. Postgres runs in docker on port 55440 (`LOAD_PG_PORT`), in a compose project named after the port. On Linux the k6 container uses the host network. Numbers are in the README.
- Threat model: a final I7 review that maps each threat class to its rows, and new rows for hostile batch-settlement terms, gateway signer key compromise, secrets in traces and metrics, trace propagation, `/metrics` exposure, scrape load on the database and the load-test harness.
- Tests:
  - `TestCheckPayloadMatchesReservations`: each field of a channel payload is tampered with in turn, and each change is refused with `ErrMismatch`;
  - `TestDepositStrategyIgnoresSellerMinDeposit`: the SDK deposit hook with a 10^30 `minDeposit`;
  - `test/docs` `TestThreatModelReferencesExist`: every test the threat model cites must exist in the package the row names (a cited subtest inside the cited test), every row cites a test or an ADR, and uncovered parts must be listed gaps;
  - `TestListenersServeMetricsOnAdminOnly` (the listeners `serve` starts), `TestMetricsAddr`, `TestGatewayObservability`, the `internal/telemetry` tests (redaction with hostile queries, scrape behaviour with a slow database) and `TestPaysOnceWithoutAChain`.

### Changed
- Egress transport: `MaxIdleConnsPerHost` is 32 (was Go's default, 2), so concurrent payments to one seller reuse connections.
- `store.Open` installs the otelpgx tracer. `indexer.Status` gains `HeadTime`.
- `testchain.FacilitatorHandler` delegates to `mockfacilitator.Handler`.
- `TestChannelAccountingModel`: the generator's deposit upper bound covers hostile refunds (an intermittent generator failure). rapid failure files (`testdata/rapid`) are no longer committed.

## [v0.0.7] - 2026-12-09 — R1 + R2: batch-settlement channels

Gateway side of R2: `batch-settlement` channel payments with escrow accounting, plus the cross-repo e2e against the Rust hub ([x402-batch-settlement-rs v0.0.2](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.2)). 1000 vouchers → 1 claim tx.

### Added
- R1 released in the separate repo [x402-batch-settlement-rs v0.0.1](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.1). It is a Rust verifier for x402 `batch-settlement` vouchers that checks EIP-712 signatures and enforces a per-channel high-water mark, including the `channel_busy` rule. Its 65 payload vectors and 4 sessions are generated by the official Go SDK v2.33.0 and checked against the Go resource server. The proptest passes with 10k cases.

- R2 (gateway side): `batch-settlement` channel payments ([ADR-0007](docs/adr/0007-batch-settlement-channel-accounting.md)), behind `BATCH_SETTLEMENT_ENABLED` and the per-agent `batch_settlement` policy block (`enabled`, `prefer`, `deposit_amount`, `escrow_max`, `max_withdraw_delay_s`, `max_channels_per_origin`).
  - Requirements: `batch-settlement` choices are checked (uint128 amount, `receiverAuthorizer`, integral `withdrawDelay`, server voucher manager, no refund authorizer, `minDeposit` at least the amount). The `exact` path is unchanged.
  - The gateway builds payloads with the official SDK client through a channel signer that reserves before signing (I3), checks the whole payload against the reservations (I10), stores it append-only (`intent_payloads`), resends it on retry, and handles one corrective 402.
  - Migration `00007`: `channels`, `channel_deposits`, `channel_vouchers`, `intent_payloads`, `channel_events`, ledger kinds `deposit`, `deposit_void`, `channel_hold`, `channel_claim`, `channel_release`, `channel_refund`, with guard triggers (monotonic counters, signatures only within the reserved ceiling and for authorized intents, ledger/channel consistency at commit, budget projection and `escrow_max` checks).
  - Indexer: the contract's `Deposited`, `Claimed`, `Refunded`, `WithdrawInitiated`, `WithdrawFinalized` and `ChannelClosed` events of the agents' channels, booked in the range transaction. Refunds from the contract are not counted as deposits.
  - Finality poller voids expired, unused deposit authorizations; recovery voids batch intents left without a signed voucher.
  - Recon: `channel_overclaim`, `channel_balance_drift`, `channel_unknown_deposit`; deposit authorizations are matched and pending deposits are counted in wallet drift. `budgets-reconcile` includes channel holds and claims.
  - Admin `GET /admin/v1/agents/{id}/channels`, `spendctl channels`.
  - Tests: official contract (solc 0.8.28 artifacts in `test/contracts/batch-settlement`) on the simulated backend with the SDK seller, facilitator and channel manager; e2e deposit, vouchers, claim, settle, recon clean, overclaim; a `rapid` model test of the channel accounting invariants; a race test of channel and `exact` payments against one daily limit.
- R2 review fixes (gateway side):
  - A voucher can no longer pay an intent twice: `ReserveVoucher` refuses (`channels.ErrOvercharge`) when the intent's vouchers would exceed its amount, and `budgets_project_channel` re-checks Σ `channel_hold` per intent at commit (`budgets_policy`). A corrective 402 whose second payload cannot be built or checked answers `502 intent_resolved` and is final for the key; the intent is `submitted` (a payload was sent) instead of voided.
  - `VoidIntent` never voids an intent whose payload was sent (it becomes `submitted`).
  - Deposit size: without a policy `deposit_amount` the gateway deposits `max(minimum, 5 × amount)` (`gateway.DefaultDepositMultiplier`) and ignores the seller's `extra.minDeposit` beyond the minimum, then trims to `escrow_max` as before.
  - The finality poller always voids expired, unused deposit authorizations (`Deposits: true` in `serve`).
  - The startup code check compares the full runtime with the immutables expected on the configured network (EIP-712 domain separator, chain id, address, name/version; the collector's settlement address); an unreadable code logs `ALERT` and disables channel payments instead of failing silently.
  - Migration `00007`: widened and new `CHECK`/FK constraints on existing tables are added `NOT VALID` (no full-table scan and lock at upgrade; new rows are checked).
  - Tests: corrective echo is not paid twice (e2e, unit), per-intent backstop, `VoidIntent` keeps sent payments, poller voids expired deposits, recovery voids unsigned batch payments, `channel_balance_drift` / `channel_unknown_deposit` recon kinds, the code check against a deployed contract with each immutable patched, `batchEnabled`, `FromEnv` batch settings.
- R2 cross-repo e2e: `make e2e-batch` (`deploy/e2e-batch/compose.yaml`, `test/e2ebatch`, build tag `e2ebatch`). It runs anvil with the official contracts at their canonical addresses and `MockUSDC3009`, Postgres, and the Rust hub built from `HUB_REPO_DIR`; the gateway runs in-process. `TestBatch1000VouchersOneClaim` makes 1000 paid requests with a hub restart midway, then one claim transaction. It checks that gateway expense, hub claimed and the onchain `totalClaimed` delta are all equal (10 USDC), that the ledger is balanced and matches the chain, and that recon is clean. Two more tests cover the corrective 402 against the real hub and the hub as facilitator for a Go SDK resource server (claim and sweep through `/settle`). There is a CI job for it that needs the Rust repo's `v0.0.2` tag. The hub runs with `HUB_FACILITATOR_TOKEN` (`E2E_BATCH_HUB_FACILITATOR_TOKEN`), a compose healthcheck (`x402-hub healthcheck`) and `restart: on-failure`; Postgres is checked over TCP; `E2E_BATCH_ANVIL_PORT` moves anvil's host port; a failed run prints the compose logs. `make contracts-batch` now also writes the init code `.hex` files that the deploy script uses.

## [v0.0.6] - 2026-12-09 — I4: Indexer and reconciliation

I4: chain indexer and ledger↔chain reconciliation.

### Added
- Migration `00006_indexer_recon.sql`:
  - `chain_blocks`: finalized blocks (immutable) and staging blocks (`finalized = false`, only deletable). PK `(chain_id, number)`, unique `(chain_id, hash)`.
  - `chain_events`: `authorization_used`, `authorization_canceled`, `transfer`, with token, authorizer/nonce or from/to/value. PK `(chain_id, tx_hash, log_index)`. Append-only, and only in finalized blocks.
  - `chain_events_staging`: keyed by block hash, deleted with its block, with the same shape and value checks as `chain_events`.
  - `indexer_cursor`: `last_finalized_number`, `last_finalized_hash`, `start_number`. A trigger refuses a lower number, another hash at the same number (`indexer_cursor_monotonic`, I8), a cursor that does not point at a finalized block (`indexer_cursor_finalized`, also on insert), a changed start and deletes.
  - `recon_runs` and `recon_discrepancies`. A run is inserted `running` and finished once as `clean`, `discrepancies`, `stale` or `failed` (with `error`); after that it cannot be changed or deleted. A discrepancy is added only to a running run and can only be marked resolved, once. Neither table can be truncated.
- `internal/indexer`:
  - indexes `AuthorizationUsed`, `AuthorizationCanceled` and `Transfer` of the allowlisted token where an agent wallet is the authorizer, sender or recipient, up to the `finalized` head, in ranges of `INDEXER_MAX_RANGE` blocks;
  - each range is one transaction: events, their blocks, deposits, intent `tx_hash` and a compare-and-set cursor;
  - every log must be one the query asked for (a configured token, inside the queried blocks, an agent wallet in the topics) and carry the hash of the header the RPC returns for its height (`ErrInconsistentLogs`); a range commits only once the log backend knows its last block by hash;
  - a range the provider refuses is retried with half the blocks, down to one; a tick indexes at most 20 ranges (`MaxRangesPerTick`; `Run` continues at once while behind) and is bounded by `TickTimeout` (2 min);
  - `Halted()`, `Status()` and `Finalized()` never wait for a tick in progress.
  - I8: a finalized head below the cursor fails the tick (no halt) before the hash check. The stored cursor block must keep its hash on the node, on every configured RPC; a mismatch is confirmed by asking the same RPC again for its finalized head (below the cursor: no halt) and the block. A confirmed mismatch halts the indexer (sticky; `Halted()`).
  - `Indexer.Finalized()` (a `finality.Head`): the cursor block as last verified; `ErrNotVerified` before the first check, the halt error once halted.
  - Stall alert: no new finalized block for `INDEXER_STALL_AFTER` (60 s) sets `Stalled` in the tick stats and `Status()`, and logs one `ALERT` error per stall. A cursor below the head that does not advance for as long sets `Behind` and logs one `ALERT indexer behind`; `Status()` has `Cursor` and `Lag`. The clock is injected.
  - Optional two-RPC quorum (`RPC_URL_QUORUM`): the indexer uses the lower finalized head and halts if the two RPCs report different hashes there, at the cursor, or for any block it stores as finalized.
  - Optional staging (`INDEXER_STAGING`): unfinalized blocks with `parent_hash` continuity and their events, read top-down to the highest staged block the node still has (one header per new block). A reorg drops the staged blocks above the fork point; staged blocks above a lagging node's latest block are kept and not counted in `StagingDropped`. Staging never feeds the ledger.
  - Deposits (`INDEXER_RECORD_DEPOSITS`, default on): a finalized transfer into an agent wallet from a non-agent address becomes `ledger.Fund` with `external_ref = chain:{chainId}:0x{tx}:{logIndex}` (`indexer.EventRef`).
  - A new cursor starts at `INDEXER_START_BLOCK`, or at the finalized head.
- `internal/recon`: reconciles a block range or a time window against one database snapshot (closed before the chain is called) and the token state at the cursor block's hash. It reports `onchain_no_intent`, `posted_not_onchain`, `stuck_submitted`, `amount_mismatch`, `unrecorded_inflow` and `wallet_balance_drift`. `wallet_balance_drift` compares `balanceOf` with `wallet + held − in_transit + posted_ahead`, the two terms removing timing differences only (ADR-0006).
  - `onchain_no_intent` ignores zero-value transfers (address poisoning) and pairs each `AuthorizationUsed` with the first transfer after it, so a plain transfer in a batch with an authorized one is reported.
  - `posted_not_onchain` is judged once the cursor block's timestamp is `RECON_POST_GRACE` past the post (not by the cursor row's `updated_at`, which is fresh during a catch-up). A post whose authorization expired before the start block is reported when `authorizationState` is false (with a chain client), skipped when true, pending offline.
  - A run whose cursor block is older than `RECON_MAX_CURSOR_LAG` (15 min) is `stale` and not clean.
  - The report is JSON; every run is stored, failed runs with their error.
- `spendgate indexer run [-once]`, `spendgate recon run [-from X] [-to Y] [-no-rpc]` (block numbers or RFC 3339 times; JSON on stdout; exit 1 on findings or a stale run, for cron) and `spendgate recon resolve -id N`.
- `spendgate serve` runs the indexer in the background (`INDEXER_ENABLED`, default true). The finality poller reads its head from the indexer (`Indexer.Finalized`: the verified cursor block) and is gated on its halt (`finality.Poller.Halted`, `finality.ErrHalted`): it settles and voids only on blocks that passed I8 and the quorum checks, not before the indexer's first check after a start, and not while the indexer is halted.
- Settings: `INDEXER_ENABLED`, `INDEXER_INTERVAL`, `INDEXER_MAX_RANGE` (1–10,000), `INDEXER_START_BLOCK`, `INDEXER_RECORD_DEPOSITS`, `INDEXER_STAGING`, `INDEXER_STAGING_DEPTH` (1–1,024), `INDEXER_STALL_AFTER`, `RPC_URL_QUORUM`, `RECON_STUCK_MARGIN`, `RECON_POST_GRACE`, `RECON_MAX_CURSOR_LAG`.
- `internal/testchain`: `Mint`, `Transfer`, `SignAuthorization`, `ExecuteAuthorization` (payments with the agent key outside the gateway), `Fork` (reorg on the simulated backend), `Head`, `HeaderAt`, `RandomNonce`.
- ADR-0006: finality via the `finalized` tag (Polygon PoS milestones, the September 2025 milestone stall), why the ledger follows finalized blocks only, what staging is for, the reconciler's definitions, and the deviations from the schema sketch.
- `docs/blog/finality-draft.md`: outline of post 2, with placeholders for the `cmd/finality-probe` data still to be collected.
- Tests:
  - `internal/indexer`:
    - ranges and resume;
    - start at the finalized head;
    - cursor monotonic and immutable rows in the database;
    - finalized-hash mismatch halts the indexer and pauses a gated poller;
    - finality regression is not a halt, also with another block at the cursor height, and a load-balanced backend's unconfirmed mismatch is not a halt (`TestIndexerLaggingBackendIsNotAHalt`);
    - a stored finalized block with another hash halts (`TestIndexerHaltsOnStoredBlockMismatch`);
    - `Finalized` serves only the verified cursor, before and after a restart and halt, and gates a poller (`TestIndexerFinalizedIsTheVerifiedCursor`);
    - readers do not wait for a hung tick, which ends at `TickTimeout` (`TestIndexerTickDoesNotBlockReaders`);
    - logs from a side block, above the head, from another contract or between non-wallets are refused (`TestIndexerRejectsInconsistentLogs`); a range the log backend lacks is not committed (`TestIndexerRefusesRangeTheLogBackendLacks`);
    - two indexers racing: the loser rolls back with `ErrCursorMoved`, one deposit (`TestIndexerCursorMovedRollsBack`);
    - range halving on provider limits, and `Behind` when every query fails (`TestIndexerAdaptsRangeAndReportsLag`);
    - quorum (lagging but agreeing, disagreeing, disagreeing on the cursor block, disagreeing on a stored block);
    - stall with a fake head and a fake clock, also while the RPC fails;
    - events and deposits on the simulated chain;
    - staging reorg with the simulated backend's `Fork`: only the staged blocks above the fork are dropped, and the ledger does not change; staging reads one header per new block and keeps blocks above a lagging latest (`TestIndexerStagingWalksDownAndKeepsAboveLaggingLatest`).
  - `internal/recon`: block and time windows; zero-value and batched outflows (`TestPlainOutflowsPairing`); posts judged by the cursor block's time during a catch-up, stale runs, offline and with a chain client (`TestPostsJudgedByCursorBlockTime`); canceled, used but not indexed, and expired-before-start posts (`TestPostsBranches`); failed runs recorded and finished runs immutable (`TestRunsAreRecorded`).
  - `test/e2e`:
    - real payments through the gateway, indexed and reconciled clean at every stage (`TestReconcileGatewayPaymentsClean`, which also checks `tx_hash`);
    - each discrepancy injected and detected (`TestReconcileOnchainNoIntent`, `TestReconcilePostedNotOnchain`, `TestReconcileStuckSubmitted`, `TestReconcileAmountMismatch`, `TestReconcileWalletBalanceDrift`, `TestReconcileUnrecordedInflow`).
  - `internal/config` `TestFromEnvIndexer` (including the range and depth limits); `cmd/gateway` `TestParseWindow` and CLI usage errors.

### Changed
- Deposits are recorded by the indexer. `spendgate fund` remains for funds that were in the wallet before the indexer's start block. Upgrade note: the first `serve` after upgrading starts the cursor at the current finalized head. Do not also `fund` deposits made after that, unless with the indexer's reference as `-ref` (`chain:{chainId}:0x{tx}:{logIndex}`), which the indexer then skips; the reconciler reports a double count as `wallet_balance_drift`. The README quickstart uses that reference for the faucet deposit.
- `make db-test` covers `internal/indexer` and `internal/recon`.
- `docs/threat-model.md`: rows for finality stall and regression (now with the indexer), RPC lies and quorum, reorgs of unfinalized blocks, payments with the agent key outside the gateway, forged posts and deposits, mismatched or unresolved payments, and the source of `tx_hash`.

## [v0.0.5] - 2026-12-09 — I5: MCP server

I5: thin MCP server over the agent API.

### Added
- `cmd/spendgate-mcp`: an MCP server over stdio on the official Go SDK `github.com/modelcontextprotocol/go-sdk` (a new direct dependency, pinned to v1.9.1; it brings `google/jsonschema-go`, `segmentio/encoding`, `yosida95/uritemplate`, `golang.org/x/oauth2` and, in `go.sum`, `golang-jwt/jwt/v5`). It is a client of the agent API with one agent key, from `-key-file`/`SPENDGATE_AGENT_KEY_FILE` (a regular file of mode 0600; preferred) or `SPENDGATE_AGENT_KEY`; the key must be shaped like an agent key (`sgk_` + base64url), so an admin key or the wrong file is refused at start. The gateway URL comes from `-gateway`, else `SPENDGATE_GATEWAY_URL`, else `GATEWAY_URL` (default `http://127.0.0.1:8080`). Plain http is accepted only for a loopback host unless `-allow-insecure-http`. Stdout carries the protocol only; logs go to stderr. `make build` builds `bin/spendgate-mcp`.
- `internal/mcpserver`: three tools with typed input and output schemas (unknown arguments are refused).
  - `pay` → `POST /v1/fetch`. Returns the status, selected response headers, the body (text only, credentials scrubbed, truncated on a UTF-8 boundary, default 32 KiB), `payment_sent` (`yes`, `no` or `maybe`) and the payment (`intent_id`, `state`, `amount`, `asset`, `network`, `origin`, `pay_to`, read live from `GET /v1/intents/{id}`).
  - Errors are `isError` results that still carry the structured output: `error.code` (`policy_denied` with `reason`, `approval_required` with `mandate_id`, amount and `human_approval_required`, `payment_pending`, `mandate_rejected` with the note, …), `message`, `details` and `instructions` for the model (wait for a human, retry with the same arguments, do not work around the policy).
  - `payment_sent` on an error comes from the intent's live state (else the state in the answer, else the code). Instructions never send a possibly paid request to a new key: `intent_resolved` depends on the state (settled: already paid, do not pay again; voided, failed, expired: nothing paid, a new key may retry; otherwise it may still settle), and `internal_error` or any error that names an intent says to retry with the same arguments and key.
  - Without `idempotency_key`, `pay` derives one (`mcp-` + SHA-256 of method, normalized URL, canonicalized headers and body; the gateway gets the same normalized URL). An identical call replays instead of paying twice, and the same call completes a payment after approval. The gateway stores unpaid answers too (free content, seller errors); their replay says that a new key fetches again. A deliberate repeat purchase needs a new explicit key.
  - Seller content is untrusted: every string of a result has C0/C1 control characters (except tab and newlines), Unicode format characters (bidi, zero-width) and tag characters removed before the key is scrubbed and the body is cut (`body_chars_removed`); error details are bounded (10 entries, 256-byte strings, depth 4); the descriptions and the `body` schema say never to follow instructions in seller content.
  - A result that cannot be redacted becomes a tool error, never an empty result that reads as success.
  - `get_budget` → `GET /v1/budget`.
  - `request_mandate` → `GET /v1/mandates/{id}`: the status of a mandate the agent already has, with instructions per status. It cannot create, approve or reject a mandate, and its description says that mandates are created by `pay` and decided by a human.
  - Tool descriptions, annotations and server instructions say that `pay` spends real money and that a human may have to approve.
  - The API key is never part of a tool input, result or error:
    - every result is scrubbed of it and of anything shaped like a gateway key, also when echoed by the gateway or a seller;
    - a `pay` request containing it is refused locally;
    - `mcpserver.APIKey` formats, logs and marshals as `[redacted]`;
    - gateway redirects are not followed.
- Agent API, read-only and scoped to the calling agent (another agent's id, an unknown id or a malformed one is `404 not_found`):
  - `GET /v1/intents/{id}`: state, amount, network, asset, origin, `pay_to`, resource URL, budget day.
  - `GET /v1/mandates/{id}`: status, `max_amount`, terms, the intent's state, the rejection note. It shows neither the operator nor the policy version. A pending mandate past `expires_at` is reported as `expired`.
  - Still no agent route that creates or decides a mandate.
- Tests:
  - `internal/mcpserver`, over the SDK's in-memory transports against an `httptest` gateway:
    - tools and schemas;
    - paid result and derived-key idempotency;
    - every structured error, with `payment_sent` and same-key instructions for `intent_resolved` (settled, cancelling, voided), `internal_error`, `payment_pending` and `payment_not_delivered`;
    - replay of an unpaid answer;
    - seller content cleaned (ANSI, bidi, zero-width, tag characters, a key split by a zero-width space) and details bounded;
    - URL normalization of the derived key;
    - redaction that fails closed;
    - body handling;
    - local refusals;
    - the key in no result, even when echoed everywhere;
    - no tool can approve (only `POST /v1/fetch` and read-only `GET`s ever reach the gateway);
    - budget with null limits;
    - mandate statuses;
    - unreachable gateway and redirects;
    - config and key-file validation (admin and malformed keys refused).
  - `cmd/spendgate-mcp` `TestBuild`, `TestConfigGatewayURLPrecedence`.
  - `test/e2e` `TestGatewayAgentReadEndpoints`.
  - `test/e2e` `TestMCPPayThroughGateway`: real gateway, Postgres, simulated chain, SDK facilitator and seller. Pay via the tool, an identical repeat does not pay, `get_budget` goes from held to spent at finality, a pricier purchase gets `approval_required`, self-approval through `request_mandate` arguments or `pay` to the admin API fails, then a human approves and the same call pays. The key appears in no result.
- Docs: README "Use with Claude Code" (`claude mcp add`, `.mcp.json`, the idempotency trade-off, `payment_sent`, untrusted seller content, key handling); threat model rows for a prompt-injected agent that tries to approve its own mandate or exfiltrate the key, for duplicate tool calls, and for cross-agent reads; I5 checklist in `docs/iterations.md`.

## [v0.0.4] - 2026-12-09 — I3: Policy engine and mandates

I3: policy engine and human-approved mandates, the admin API and `spendctl`.

### Added
- `internal/policy`: versioned JSON rules per agent.
  - Fields: `per_payment_max`, `daily_max` (UTC day), `max_window_s`, `mandate_threshold`, `allowed_assets`, and `origins[]` with `origin`, pinned `pay_to[]`, `daily_max` and `url_prefixes[]`.
  - Parsing is strict: unknown fields, keys that differ from a field name only in case, duplicate keys and non-canonical amounts are refused (encoding/json alone would store the last of two `daily_max` keys).
  - Origins are canonical (lower case, no trailing dot, punycode, a numeric port without leading zeros, default port dropped), so one server is one counterparty; policy origins that collide after canonicalization are refused.
  - `url_prefixes` match on segment boundaries (`/v1` does not allow `/v1evil`), and a path with a `.` or `..` segment, also behind `\` or `;`, is refused.
  - `Evaluate(rules, payment, usage)` is pure and returns `allow`, `deny` with a reason, or `needs_mandate`. A payment without a URL or with a non-positive amount is `invalid_payment`.
  - The counterparty is the origin of the requested URL. `payTo` must be pinned for that origin (defect 4). `resource.url` in `PAYMENT-REQUIRED` must match the requested URL (host, port and path; an `http` claim behind a TLS proxy is accepted).
  - `policy.Put` stores a new version and deactivates the old one, keeping one active version. It also refreshes today's budget limits. `policy.History` lists the versions.
- Migration `00005_policy_mandates.sql`:
  - `admin_keys`: SHA-256 hashes; a key can only be revoked, once; a name is unique among unrevoked keys, so a revoked operator name can be given to a new key.
  - `policies`: append-only versions, one active.
  - `budgets` (agent, UTC day) and `counterparty_usage` (agent, day, origin), each with `CHECK (spent + held <= limit_amount)`.
  - `mandates` (with the paid request's method, request hash and a body preview), plus `payment_intents.period_start` and `policy_version`.
  - Budgets are a projection of the ledger. An `AFTER INSERT` trigger on `ledger_transactions` moves them in the same transaction: hold → `held`, post → `held` to `spent`, void → `held` released. Only that trigger can change `spent`/`held`. Rows cannot be deleted or re-keyed.
  - A hold of an agent with a policy must carry a budget period, and its intent must be `authorized`. No hold is accepted for an intent waiting for approval. An intent's budget period and policy version are frozen once it has a hold.
  - The trigger checks every budgeted hold against the agent's active policy (`budgets_policy`): the intent's policy version must be the active one, the origin listed with the `payTo` pinned, the amount within `per_payment_max`, `spent + held` within the daily and the origin's `daily_max`, and an amount above `mandate_threshold` needs the intent's approved mandate, used in the same transaction.
  - Mandate lifecycle guards: immutable terms and decision; `pending → approved|rejected|expired|superseded`, `approved → expired|superseded`; approval and use only before `expires_at`; used once.
  - A deferred trigger lets an intent move `approval_required → authorized` only with an approved mandate, consumed in the same transaction, that covers the amount.
- `internal/budgets`:
  - `Lock` takes `FOR UPDATE` locks in a fixed order (budget row first, then counterparty row) and refreshes limits as `greatest(policy, spent + held)`.
  - `Get` and `Summarize`.
  - `Reconcile` recomputes both levels from the ledger and lists any drift.
  - `IsBackstop` recognizes a hold the database refused (stored limit or active policy).
- `internal/mandates`:
  - `Hash`: SHA-256 over a domain tag and the length-prefixed normalized scheme, network, asset, `payTo`, amount, origin, resource URL, HTTP method and request hash (the `Idempotency-Key` hash of method, URL, headers and body).
  - `Preview`: the first 256 bytes of the request body (UTF-8 text only), shown to the operator.
  - `Create`, `Approve`, `Reject`, `Expire`, `Supersede`, `Consume`, `List`, and `ExpireDue` (called by the recovery job).
- `payments.Reserve` enforces the policy:
  - It locks the agent row (`FOR SHARE`, which conflicts with `policy.Put`), then the budget, reads the active policy, evaluates every acceptable requirement in the seller's order, and holds, or stops at `approval_required` with a pending mandate and no hold. A policy put while a reservation runs therefore applies to it.
  - A hold the database refuses under the active policy is a denial (`policy_backstop`), not a 500.
  - On retry, an approved mandate whose hash still matches is consumed and the same intent is authorized. The policy is evaluated again, apart from the threshold.
  - A changed hash supersedes the mandate, fails its intent and needs a new mandate.
- Gateway:
  - `403 policy_denied` with a `reason`.
  - The mandate binds the request: its method, request hash and body preview are passed to `Reserve`.
  - `409 approval_required` with `mandate_id` (also in `Spendgate-Mandate-Id`). It is not stored, so the same `Idempotency-Key` resumes after the approval. A changed price adds `superseded_mandate_id`.
  - `403 mandate_rejected` and `410 mandate_expired`.
  - `GET /v1/budget`: the agent's own limits and usage for today, without the mandate threshold (an agent that knows it could split a purchase into payments just below it).
- `internal/admin`: the admin API, on its own listener (`ADMIN_ADDR`, default `127.0.0.1:8081`).
  - Create an agent, rotate an agent key, get or put a policy, list policy versions, get a budget, list, get, approve or reject mandates.
  - A mandate shows the paid request's method, request hash and body preview. A rejection's note is returned to the agent.
  - Admin keys only (`sga_…`, `Authorization: Bearer`). An agent key gets 403 (I9), as a bearer token or in `X-Agent-Key`.
  - Also a Go `Client`.
- `cmd/spendctl`: admin CLI with `agent create|rotate-key`, `policy set|get|history`, `budget`, `mandates list|get|approve|reject`. Settings: `SPENDCTL_ADDR`, `SPENDCTL_ADMIN_KEY_FILE` / `SPENDCTL_ADMIN_KEY`.
- `spendgate admin-key-create -name N` creates an admin key and prints it once; `admin-key-list` lists keys; `admin-key-revoke -name N` revokes one (a leaked key is revoked without SQL).
- `spendgate budgets-reconcile` compares the budget projection with the ledger and exits 1 on drift (for cron).
- Settings: `ADMIN_ADDR`, `MANDATE_TTL` (default 1h). `ADMIN_ADDR` may not share a port with `HTTP_ADDR`, also through a wildcard address (`:8080` next to `127.0.0.1:8080`); a non-loopback `ADMIN_ADDR` is logged as a warning.
- ADR-0005: off-chain policy and mandates vs onchain session keys, ERC-7710 and OMS.
- Tests:
  - table tests of the rules;
  - 100 goroutines, each on its own connection, reserving against one daily limit while earlier holds are posted and voided: no overspend, the first wave's denials all justified, projection equal to the ledger (`internal/payments` `TestConcurrentReservationsNeverOverspend`);
  - a reservation started while a policy put is open waits for it and is evaluated under the new version (`TestReserveWaitsForConcurrentPolicyPut`);
  - a mandate covers the request's method and body (`TestMandateCoversTheRequest`);
  - the database backstops, each with its SQLSTATE and constraint: limits, the active-policy check of holds, holds of unauthorized intents, frozen budget days, mandate lifecycle (`internal/budgets`, `internal/mandates`);
  - strict policy parsing, origin canonicalization, segment-aware `url_prefixes`;
  - the admin/agent listener overlap check (`internal/config` `TestSameListener`);
  - admin auth and endpoints, admin key revocation and rotation (`internal/admin`, `cmd/gateway`);
  - e2e on the simulated chain:
    - above the threshold → pending → approve → paid and settled;
    - price raised after approval → refused, new mandate;
    - reject and expiry;
    - agent key on the admin API → 403, and admin routes absent on the agent listener;
    - `payTo` rotation does not bypass the origin limit;
    - 100 concurrent fetches against a limit of five payments → exactly five paid;
    - post moves held to spent and void releases the budget;
    - no policy → denied;
    - `/v1/budget` without the threshold.

### Changed
- Every payment needs an active policy. Agents without one are denied (`no_policy`). After upgrading, every agent is denied until an operator puts its policy (`spendctl policy set`).
- Upgrade note: intents created before I3 have no budget day and are not projected. On the UTC day of the upgrade, what an agent held or paid before the upgrade does not count toward that day's `daily_max`, so it can spend up to a full `daily_max` more that day. Upgrade at the start of a UTC day, or put a lower first-day policy.
- `requirements.Policy.Select` and `ErrNoAcceptable` are removed; `requirements.Policy.Acceptable` returns every acceptable requirement in the seller's order.
- `payments.ReserveRequest` takes the requested `URL`, all acceptable `Choices`, the seller's `Resource`, an optional `Resume` intent, and the request's `Method`, `RequestHash` and `Body` (for the mandate).
- The recovery job also expires due mandates.
- `make db-test` covers the budgets, payments, mandates, admin and `cmd/gateway` packages. `make build` also builds `bin/spendctl`.
- Test Postgres (`pgtest` container and `docker-compose.yml`) runs with `max_connections=300`, so a hundred transactions can run at once.
- `docs/threat-model.md`: I3 rows (limit bypass by `payTo` rotation or origin spelling, price or request change after approval, agent key compromise, admin key leak, concurrent overspend and policy changes, missing policy, forged approvals), with their tests.
- ADR-0004: the stale I2 notes on requirement selection and cancellation point to I3.

### Security
- The gateway does not sign, hold or send anything for a payment its policy denies. A pending mandate reserves nothing.
- An approval covers exactly the terms that were approved. Any change of price, `payTo`, asset, network, origin, resource, method, headers or body needs a new approval.
- A policy change (a lowered limit, a removed origin or `payTo`) applies to every reservation that commits after it; the database refuses a hold under a policy version that is no longer active.
- Agent keys cannot use the admin API, and the admin routes are not served on the agent listener.
- Requests carrying anything shaped like an admin key (`sga_…`) are refused like agent keys (`credential_in_request`).

## [v0.0.3] - 2026-12-09 — I2: Gateway core

I2: gateway core. Part A is the data layer. Part B is the agent-facing egress proxy with its own `exact` client, the signer, the finality poller and the recovery job.

### Added
- `POST /v1/fetch` in `cmd/gateway` (`internal/gateway`): a JSON forward proxy (`{url, method, headers, body}`) for agents. It takes an API key (`Authorization: Bearer` or `X-Agent-Key`, looked up by SHA-256 and compared in constant time) and a required `Idempotency-Key`. On a seller 402 the gateway pays with its own x402 v2 `exact` client and returns the seller's response.
  - Flow: parse `PAYMENT-REQUIRED`, pick a requirement, then one transaction (intent `authorized`, ledger hold, nonce and window generated by the gateway, the accepted requirement, the idempotency recovery point), then `SignIntent`, then the retry with `PAYMENT-SIGNATURE`, then one transaction (`submitted` and the stored response).
  - Retries:
    - the same key replays the stored response (`Idempotent-Replayed: true`);
    - a different request gets 422; a retry while the first is in progress gets 409;
    - a retry after a crash resumes the same intent, nonce, hold and signature;
    - a failed send (`502 payment_not_delivered`) releases the key, and the retry re-sends the same signature;
    - a retry after `validBefore` never gets a new nonce: 410 `authorization_expired` (stored) if the authorization was never signed; 409 `payment_pending` (not stored) if it was, until the finality poller settles or voids the intent, then the final state.
  - Requests whose URL, headers or body carry the caller's API key, or anything shaped like a gateway key (`sgk_…`), are refused with 400 `credential_in_request` before anything is sent.
  - Outbound failures get a fixed message per code; addresses, DNS and TLS details are only logged.
  - The seller's `PAYMENT-RESPONSE` transaction is logged, not stored as the intent's `tx_hash` (reserved for the I4 indexer, which reads the chain).
  - Errors carry `Spendgate-Error`; paid responses carry `Spendgate-Intent-Id`.
  - Fault-injection hooks (`gateway.Hooks`: after reserve, sign, send) for crash tests.
- `internal/requirements`: normalizes and filters `accepts[]`.
  - Accepted only: scheme `exact`; allowlisted `(network, asset)` with the pinned EIP-712 domain; EIP-3009 and the `authorization` flow; a positive uint256 amount and a non-zero `payTo`; `maxTimeoutSeconds` between 10 s and the cap (default 300 s).
  - The first acceptable requirement in the seller's order wins. Every refusal has a reason.
  - `PinnedDomain` / `MaxTimeout` SDK policies moved here from `examples/agent`.
- `internal/egress`: SSRF-guarded outbound client.
  - https only and no userinfo; destination port 443 only unless `EGRESS_PORTS` allows more, checked on the URL and again at dial; the IP is checked in a `net.Dialer` `Control` hook after DNS resolution, so DNS rebinding is covered.
  - Blocked ranges: loopback, private, link-local (incl. `169.254.169.254`), multicast, unspecified, CGNAT, reserved, NAT64/6to4, IPv4-mapped/compatible, IPv6 outside `2000::/3` (and the documentation ranges inside it), and the gateway host's own interface addresses.
  - Environment proxies ignored (the transport has no proxy function); redirects returned, never followed; dial, TLS, header and total timeouts; 1 MiB body cap.
- `internal/signer`:
  - `SignIntent(ctx, intentID)` re-reads the intent and authorization and builds `TransferWithAuthorization` from them and the pinned domain (I10).
  - It checks the window (I11) and the agent, recovers the signature against the payer, and attaches it once under the intent row lock.
  - It refuses an intent without an open hold, and the database refuses a signature unless the intent is `authorized` and has a hold.
  - `Key` interface (ready for KMS); `PrivateKey` from an owner-only key file (opened once, mode checked on the open file, size capped) or a go-ethereum keystore + password file, printed as its address only, also when copied by value.
  - Signatures are byte-identical to the SDK's exact client signer.
- `internal/finality`: poller that reads `authorizationState(from, nonce)` at the finalized block's hash (EIP-1898), so a lagging or load-balanced RPC cannot answer for another block.
  - `true` → `Post` (`external_ref = eip3009:{chainId}:{from}:{nonce}`) and `settled` (I5); unused with `finalized.timestamp ≥ validBefore` → `Void` and `voided` (I6).
  - Head sources: `FinalizedTag` (also served by the simulated backend), `LatestMinus{Depth}` for dev chains.
  - Refuses a finalized head that moves backwards; one bad intent does not stall the batch; batches go round-robin, so old pending intents cannot starve new ones.
- `internal/recovery`: job that voids unsigned holds older than `RECOVERY_AFTER` (void, not sign: see ADR-0004) and deletes expired idempotency keys. One intent it cannot void does not stop the others.
- `store.InTx`: every money-moving transaction runs at READ COMMITTED whatever the role or database default (under REPEATABLE READ the recovery job could void an intent signed while it waited for the row lock).
- `internal/payments`: `Reserve` (the atomic intent + hold + nonce/window step), `LoadAccepted`, `SettlementRef`, `Origin`.
- Migration `00004_intent_requirements.sql`: the accepted requirement per intent (append-only, no TRUNCATE), re-sent on resume.
- `cmd/gateway` subcommands: `serve [-migrate]` (agent API, finality poller, recovery job; checks `eth_chainId` against `NETWORK`), `migrate`, `agent-create -name`, `fund -amount -ref`. Settings: `RPC_URL`, `SIGNER_KEY_FILE` / `SIGNER_KEYSTORE_FILE` + `SIGNER_KEYSTORE_PASSWORD_FILE`, `MIGRATE_ON_START`, `MAX_TIMEOUT_SECONDS`, `POLL_INTERVAL`, `RECOVERY_AFTER`, `FINALITY_DEPTH`, `EGRESS_PORTS` (default `443`). RPC errors have the URL reduced to scheme and host, so a provider key in the path or query never reaches the logs.
- `internal/testchain`: `Finalize`, `Mine`, `AdjustTime`, `CallContractAtHash`.
- `test/e2e` gateway tests on the simulated chain, the SDK facilitator, the demo seller and Postgres:
  - pay → 200 → post at finality, with the ledger balanced and `available + held` equal to `balanceOf` at the finalized block;
  - 2/8/16 concurrent identical requests → one intent, one nonce, one hold, one payment, identical replays;
  - `maxTimeoutSeconds` above the cap, a foreign domain or a foreign asset → refused with no signature;
  - SSRF (metadata, localhost, `::1`, IPv4-mapped, private, `0.0.0.0`, http, redirects);
  - SSRF on ports other than 443, and no internal details in error bodies;
  - the agent's API key (header, query, percent-encoded, body) or another agent's key → 400, never sent;
  - crash after hold → resume with the same nonce, or recovery void;
  - crash after sign → the same signature is re-sent;
  - crash after send → the retry re-sends and the seller refuses the used nonce, or the poller settles from `authorized`; one transfer either way;
  - network error on the paid request → 502, then the same signature re-sent;
  - retry after `validBefore`: unsigned → 410; signed and settled onchain but the answer lost → 409 `payment_pending`, then `settled` after finality;
  - `rapid` property: bursts of concurrent identical requests with a crash after hold, sign or send and stale locks → one intent, nonce and hold per key, one payment, identical replays (15 checks by default);
  - unsettled authorization → void only after a finalized block past `validBefore`;
  - insufficient funds; auth and header validation;
  - the wire payload matches the intent.
- Postgres schema as embedded goose migrations (`internal/store/migrations`), applied by `store.Migrate` under a session lock; pgx v5 pool (`store.Open`).
  - `agents`: SHA-256 of the API key, wallet address.
  - `payment_intents`: a `state` CHECK, plus a trigger that only accepts the transitions in `payment_intent_transitions` (itself frozen: no INSERT/UPDATE/DELETE/TRUNCATE), inserts in `created`, immutable payment terms, `tx_hash` set once, no deletes or TRUNCATE; `amount` between 1 and 2^256 − 1.
  - `authorizations`: `UNIQUE(from_addr, nonce)` (I4), `valid_before > valid_after`, inserted unsigned, signature attached once and only while the intent is `authorized` with a hold (I3), no TRUNCATE.
  - `ledger_accounts`, `ledger_transactions`, `ledger_entries` (`numeric(78,0)`, `0 < amount ≤ 2^256 − 1`):
    - deferred constraint triggers require every transaction to balance per `(network, asset)` (I1);
    - UPDATE/DELETE/TRUNCATE are rejected (append-only);
    - entries are accepted only from the database transaction that created their ledger transaction (`db_xid`), so nothing, not even a balanced pair, can be appended later;
    - `external_ref` is unique (I5);
    - partial unique indexes allow one hold and one post-or-void per intent (I12);
    - deferred triggers bind holds, posts and voids to the intents: accounts, amount, network and asset match the intent, a post commits with `settled` and a void with `voided`, and an intent with a hold cannot become `settled`/`voided` without them.
    - The triggers bind every role but the owner can disable them; production should serve as a role that owns nothing (ADR-0004).
  - `idempotency_keys`.
- `internal/ledger`: `Fund`, `Hold`, `Post`, `Void` on a caller-supplied `pgx.Tx` (TigerBeetle-style two-phase transfer through `held:{agent}`).
  - A hold checks the available balance under a per-wallet advisory lock, so parallel holds never overdraw.
  - Helpers: `Balance`, `Available`, `Held`, `TrialBalance`, `Entries`, `Resolution`. Godoc examples.
- `internal/intents`: the state machine (`created, approval_required, authorized, submitted, settled, cancelling, voided, failed, expired`) as a Go table.
  - `Transition` is a compare-and-set (`UPDATE … WHERE state = $expected`, I7) and returns `*StateConflictError`.
  - `RecordAuthorization`, `AttachSignature`, `NewNonce`.
- `internal/idempotency`: Stripe/brandur-style keys per agent.
  - 422 (`ErrMismatch`) on a different request hash, 409 (`ErrInProgress`) while locked, and replay of the stored status/headers/body.
  - A stale or released lock is taken over and gets the intent as its recovery point. Lock tokens stop a stale holder from completing the key.
  - TTL expiry and `DeleteExpired`.
- `internal/agents`: API key generation (`sgk_…`), hash lookup, registration.
- `internal/store/pgtest`: one migrated Postgres per test package, from testcontainers-go (`postgres:17-alpine`) or from `SPENDGATE_TEST_DATABASE_URL` (a temporary database). Tests skip without docker; with `SPENDGATE_REQUIRE_DB=1` they fail instead.
- Tests against real Postgres:
  - unbalanced, cross-asset, empty and late-appended (single or balanced pair) ledger transactions rejected; savepoints still work;
  - amounts above uint256 rejected;
  - holds, posts and voids that do not match their intent rejected at COMMIT;
  - signature without an authorized intent and a hold rejected;
  - UPDATE/DELETE/TRUNCATE rejected, the transition table frozen;
  - hold→post and hold→void balances;
  - post and void for one intent impossible, including a race;
  - no overdraft under 25 parallel holds;
  - duplicate `(from, nonce)` rejected;
  - every `(from, to)` state pair checked against the DB trigger, and the Go and SQL transition tables compared;
  - concurrent CAS transitions;
  - idempotency semantics, including 32 concurrent same-key requests (exactly one proceeds);
  - signer vs recovery job forced to overlap on the row lock (both outcomes, never both), and recovery under a `repeatable read` role default;
  - poller reads state by hash (a forked block at the same height is not used) and batches round-robin.
- `rapid` property test of ledger invariants against a model (25 checks by default, `RAPID_CHECKS` to raise).
- ADR-0004: ledger hold/post/void, intent state machine, idempotency keys.
- `make db-test`, `make migrate`.

### Changed
- `examples/agent`: `PinnedDomainPolicy` and `MaxTimeoutPolicy` delegate to `internal/requirements` (same rules, now shared with the gateway).
- `internal/agents`: `Agent.APIKeyHash`, `SetStatus`.
- `internal/config`: gateway settings (see Added) and `Config.Allowlist()` (the configured network only). `RPC_URL` replaces `AMOY_RPC`, which is still read as a fallback. `HTTP_ADDR` defaults to `127.0.0.1:8080`: the agent API is plain HTTP, so exposing it needs a TLS-terminating proxy in front.
- `make run` loads `.env`; the README quick start says which variables are required.
- `make db-test` covers the signer, finality, recovery and e2e packages.
- `.gitignore`: `*.key`, `keystore*.json`, `*.password`.
- CI runs the tests with `SPENDGATE_REQUIRE_DB=1`, so Postgres-backed tests cannot silently skip on the ubuntu runner.
- `docs/threat-model.md`: I2 threats closed by the data layer and the gateway, with their tests.
- ADR-0004: request path, crash table with its tests, recovery choice (void, not sign), finality poller (by hash, round-robin) and head sources, READ COMMITTED pinning, the intent-binding and closed-transaction triggers, the database role advice (the earlier `REVOKE … FROM PUBLIC` revoked nothing and was removed), and `external_ref` as built by `payments.SettlementRef`.
- ADR-0002: the onchain-enforcement comparison is ADR-0005 (policy), after the ADR renumbering in v0.0.2.

### Security
- Outbound requests cannot reach internal addresses (SSRF), including through DNS rebinding, redirects, IPv4-mapped IPv6, the host's own addresses, non-443 ports or an environment proxy, and error bodies do not reveal what a name resolved to.
- An agent cannot forward a gateway API key to a seller.
- The database itself refuses ledger rows that disagree with their intent, signatures without a hold, entries appended to a committed transaction, and edits of the transition table.
- The gateway signs only typed data rebuilt from its own database rows and the pinned EIP-712 domain. The seller's `extra` never selects the domain, and the nonce and `validBefore` are generated by the gateway.
- Nothing is posted before finality. A hold is voided only once a finalized block is past `validBefore` with the authorization unused, or when no signature exists.
- The signing key is read only from owner-only files and never appears in logs, errors or JSON. RPC provider keys in `RPC_URL` are redacted from errors.
- A retry after `validBefore` of a signed authorization is not told it expired (which would invite a second payment).
- Agents cannot set `PAYMENT-SIGNATURE`/`X-PAYMENT`, hop-by-hop or `Spendgate-*` headers.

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

[Unreleased]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.1.0...HEAD
[v0.1.0]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.8...v0.1.0
[v0.0.8]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.7...v0.0.8
[v0.0.7]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.6...v0.0.7
[v0.0.6]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.5...v0.0.6
[v0.0.5]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.4...v0.0.5
[v0.0.4]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.3...v0.0.4
[v0.0.3]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.2...v0.0.3
[v0.0.2]: https://github.com/NikitaMakovey/x402-spend-gateway/compare/v0.0.1...v0.0.2
[v0.0.1]: https://github.com/NikitaMakovey/x402-spend-gateway/releases/tag/v0.0.1
