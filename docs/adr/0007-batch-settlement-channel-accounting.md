# ADR-0007: Batch-settlement channel accounting

Status: accepted (design, before R2) · 2026-12-09

## Context
R2 adds the second payment scheme: the official x402 `batch-settlement` scheme on EVM (`scheme_batch_settlement_evm.md`, contract `x402BatchSettlement` at the CREATE2 address `0x4020074e9dF2ce1deE5A9C1b5c3f541D02a10003`, deposit collector `ERC3009DepositCollector` at `0x4020806089470a89826cB9fB1f4059150b550004`). The gateway pays it through the official Go SDK client (`mechanisms/evm/batch-settlement/client`, v2.33.0); the seller and facilitator is our Rust hub (`x402-batch-settlement-rs`). The cross-repo wire, schema and environment contract for implementers is kept outside this ADR; this ADR fixes the money model on the buyer side.

How money moves in the scheme, as far as the buyer is concerned:
- **Deposit.** The payer signs an ERC-3009 `ReceiveWithAuthorization` to the deposit collector, with `nonce = keccak256(abi.encode(channelId, salt))` and `validAfter = 0`, `validBefore = now + maxTimeoutSeconds` (SDK `client/eip3009.go`). The facilitator calls `deposit(config, amount, collector, collectorData)`; the collector calls `receiveWithAuthorization` and forwards the tokens to the contract. Tokens leave the wallet. The signed authorization is a bearer instrument until it is used or `validBefore` passes, like an `exact` authorization.
- **Voucher.** Each paid request carries `Voucher(bytes32 channelId, uint128 maxClaimableAmount)`, signed by `payerAuthorizer` (the agent key). It is cumulative and has no nonce or expiry: it lets the receiver side claim up to `maxClaimableAmount` in total, for as long as the channel holds escrow. Nothing moves onchain.
- **Claim.** The receiver side calls `claim` / `claimWithSignature` with `totalClaimed ≤ maxClaimableAmount` of some voucher we signed and `totalClaimed ≤ balance`. `channels(id).totalClaimed` grows; no tokens move. This is the moment the payer loses the money: claimed escrow can no longer be withdrawn or refunded.
- **Settle.** `settle(receiver, token)` moves claimed tokens from the contract to the receiver. It is permissionless and does not change what the payer owns; the buyer ledger ignores it.
- **Refund and withdraw.** A cooperative `refund` / `refundWithSignature` (receiver side) or a timed `initiateWithdraw` + `finalizeWithdraw` (payer side, after `withdrawDelay`) returns at most `balance − totalClaimed` to the payer.

The seller reports `extra.chargedAmount` and `channelState.chargedCumulativeAmount` in `PAYMENT-RESPONSE`, and corrective 402s carry a `chargedCumulativeAmount` the client adopts. All of that is seller input. The SDK client builds the next voucher as `chargedCumulativeAmount + amount` from that input, so the ceilings we sign are partly seller-steered; what the seller can take is bounded only by the highest ceiling we signed.

The plan (iterations.md §4, "Batch-settlement accounting") fixed the outline: the deposit is not a spend (separate escrow limit, the daily limit is not reduced); the gateway keeps its own high-water mark of the signed ceiling and never trusts `chargedCumulativeAmount`; the hold is the increment of that mark and the daily limit counts increments; claims post `escrow → expense:{origin}`; refund and withdraw return the remainder; `claimed ≤ signed_ceiling`. Invariant I13: the channel ceiling never decreases and the channel hold equals `ceiling − claimed`. This ADR makes that precise and decides when a voucher increment is posted.

## Decision

### Hold on sign, post on finalized claim
A voucher increment is **held when it is signed** and **posted when a finalized `Claimed` event covers it**. It is never posted on sign.

Against the invariants (iterations.md §4):

| # | Why hold-on-sign / post-on-claim, and not post-on-sign |
|---|---|
| I1 | Every channel operation is a two-entry, balanced, append-only transaction under the existing triggers. Nothing new is needed for balance; new kinds are added to the kind check. |
| I2 | The budget must bound the worst case. Once a voucher is signed the seller can claim up to it at any time, so the exposure exists at signing. Holding the increment at signing, in the same database transaction that checks the policy under the budget row lock, keeps `spent + held ≤ limit` under concurrency. Holding only on claim would let an agent sign unbounded ceilings and learn about the spend after the fact. |
| I3 | "No signature without a hold": the ceiling and its hold are committed before the agent key signs the voucher, exactly like the nonce and hold of an `exact` authorization. |
| I5 | Post only on finalized chain state. A signature is not chain state: the seller may charge less than the ceiling (dynamic pricing), may never claim (lost vouchers), or may claim weeks later. Posting on sign would book expenses that never happen and could not be matched to onchain evidence. The claim is the onchain evidence, with a unique `(tx, logIndex)` reference. |
| I6 | Release (the channel analogue of void) happens only when claiming became impossible on finalized state: a finalized refund or withdrawal lowered the escrow below the ceiling, or the deposit the ceiling relied on can no longer execute. Vouchers do not expire, so there is no timer-based release. |
| I10 | The voucher typed data (`channelId`, `maxClaimableAmount`) and the deposit typed data are compared with the reserved rows before signing. |
| I11 | The deposit authorization window is `maxTimeoutSeconds`, which the requirements policy caps; the signer adapter re-checks `validBefore − now`. Vouchers have no window. |
| I12 | Every held unit ends at most once as claimed or released: per channel and budget period, `held ≥ 0` is checked at commit. |
| I13 | The ceiling is a monotonic column and the hold is a ledger balance equal to `ceiling − claimed` (see below), checked by the database at commit. |

Post-on-sign would satisfy I2 and I13 trivially but break I5, and it would turn the seller's unclaimed ceiling into "spent" money that is in fact still refundable. Hold-on-sign keeps the budget conservative (exposure is reserved the moment it exists) and the expense exact (only what the chain shows as claimed).

### Accounts and operations
Two accounts per channel, both debit-normal, keyed like every account by `(code, network, asset)`:
- `escrow:{channelId}`: tokens committed to the channel and not promised to the seller.
- `escrow_held:{channelId}`: the part of the escrow covered by signed, unclaimed voucher ceilings. Together, `escrow + escrow_held` is everything the agent has in the channel; `escrow_held` is the "hold" of the plan.

| op (ledger kind) | debit | credit | when | budget |
|---|---|---|---|---|
| `deposit` | `escrow:{ch}` | `wallet:{payer}` | before the deposit authorization is signed (I3), with its nonce | none; escrow limit |
| `deposit_void` | `wallet:{payer}` | `escrow:{ch}` | finalized: authorization unused and `finalized.ts ≥ validBefore`; or never signed and older than `RECOVERY_AFTER` | none |
| `channel_hold` | `escrow_held:{ch}` | `escrow:{ch}` | before a voucher is signed, for the increment of the exposure | `held +=` (today) |
| `channel_claim` | `expense:{origin}` | `escrow_held:{ch}` | finalized `Claimed` event, for the `totalClaimed` delta | `held −=, spent +=` (FIFO periods) |
| `channel_release` | `escrow:{ch}` | `escrow_held:{ch}` | finalized event that lowers the exposure (refund, withdrawal, deposit void) | `held −=` (LIFO periods) |
| `channel_refund` | `wallet:{payer}` | `escrow:{ch}` | finalized `Refunded` or `WithdrawFinalized` event | none |

`settle` has no buyer-side entry.

The deposit is debited at signing, like an `exact` hold: the authorization can execute at any moment, so the wallet's available balance must drop before the signature exists. The deposit never becomes an expense, so it is a `deposit`, not a hold/post pair. Its onchain fate lives on the deposit row (`reserved → deposited | voided`), set by the indexer (finalized `Deposited` paired with `AuthorizationUsed` for the same nonce) or by the finality poller / recovery job (void).

### The exposure formula (I13)
Per channel the gateway stores monotonic counters:
- `signed_ceiling`: the high-water mark of every ceiling it **reserved** for signing. A crash between reservation and signature leaves it higher than any signature; that over-reserves and is never unsafe.
- `deposit_reserved`, `deposit_voided`: deposit amounts reserved and voided. `deposit_final` counts finalized deposits (recon only).
- `refunded`: finalized refunds and finalized withdrawals.
- `claimed`: the `totalClaimed` posted to the ledger, from finalized `Claimed` events.

`committed = deposit_reserved − deposit_voided − refunded` is what the agent has put into the channel and not got back. The seller can take at most `min(ceiling, balance)` in total, so the exposure is

```
held(ch)   = max(0, min(signed_ceiling, committed) − claimed)     = balance of escrow_held:{ch}
escrow(ch) = committed − claimed − held(ch)                        = balance of escrow:{ch}  (≥ 0)
```

Every channel-mutating transaction ends with **rebalance**: compute the target `held`; if it is above the ledger balance, post `channel_hold` (today's period, policy-checked); if below, post `channel_release` (newest periods first). A deferred constraint trigger checks both equalities and `escrow ≥ 0` at commit for each touched channel, and `claimed ≤ signed_ceiling` is a `CHECK`.

The gateway never signs a ceiling above `committed` (the reservation refuses it; the SDK tops up first, and the deposit in the same payload is reserved before the voucher). So on the normal path `min(signed_ceiling, committed) = signed_ceiling` and the formula is the plan's I13, `hold = ceiling − claimed`. The `min` matters in three cases:
- a top-up deposit that never executes is voided: the vouchers signed against it are not claimable beyond the real escrow, and the excess is released;
- a finalized refund or withdrawal lowers `committed`: the seller can no longer claim it, and it is released before the refund moves `escrow → wallet` (after the release, `escrow ≥ refund amount` always holds);
- a later deposit into the same channel raises `committed` again: old vouchers become claimable again, so the hold rises back. That re-exposure is posted as `channel_hold` in the deposit's transaction and counts against today's budget; a deposit whose re-exposure the policy denies is denied.

### Budgets and policy
- **Per request.** A paid request is still a `payment_intent` (scheme `batch-settlement`, `amount` = the requirement amount, the per-request maximum). `per_payment_max`, the `payTo` pin and `mandate_threshold` apply to that amount, as for `exact`; a mandate is bound to the same requirements hash.
- **Daily and per-origin limits** count the exposure increments (`channel_hold`), not the request amounts and not the seller's charges. If the seller charges less than the maximum, the next ceiling is `charged + amount` and the increment is smaller; if it charges nothing, the increment can be zero. A corrective 402 that lowers the client's `chargedCumulativeAmount` cannot raise the exposure by more than `amount` per signed voucher, and never above what the high-water mark already holds.
- **Periods.** `ledger_transactions` gains `period_start` for the three budgeted channel kinds. A claim consumes the oldest held periods first (cumulative claims consume the bottom of the ceiling range, which was signed first); a release consumes the newest first (it removes the top). The `budgets` and `counterparty_usage` projections are moved by a trigger on those kinds, which also re-checks the active policy on every `channel_hold` (the I2 backstop, as `budgets_policy` does for `hold`).
- **Escrow limit.** A new policy rule `batch_settlement.escrow_max` caps `Σ (committed − claimed)` over the agent's channels per `(network, asset)`. It is checked by the deposit reservation under the wallet's advisory lock (the overdraft lock, so deposits on one wallet serialize) and re-checked by a trigger on `deposit`. Deposits do not touch the daily budget.
- **Channel parameters.** `batch_settlement.max_withdraw_delay_s` caps `extra.withdrawDelay` (how long escrow can be locked if the seller stops cooperating), and `batch_settlement.max_channels_per_origin` caps how many channels one seller can make us fund by rotating `receiverAuthorizer`, `withdrawDelay` or `payTo`.

### Intents
`payment_intents` keeps idempotency, mandates and the agent's view. One intent pays for one request, so the sum of the ceiling increments held for its vouchers never exceeds the intent's `amount`: the voucher reservation refuses more (a corrective 402 that would make the gateway pay the same request again), and the budget trigger re-checks Σ `channel_hold` per intent at commit. A refused corrective attempt ends the request with `502 intent_resolved` (final for the idempotency key); since the first payload was sent, the intent becomes `submitted`, never `voided`. A `batch-settlement` intent goes `created → authorized` (policy passed; no `hold` row: its money is on the channel) `→ submitted` (payload sent). The channel poster moves it to `settled` when `claimed` reaches the intent's signed ceiling, or to `voided` when the channel's exposure was released below the intent's previous ceiling. These states are informational; the channel accounts are the money. A resumed intent (same `Idempotency-Key`) re-sends the stored payload and never signs a new voucher or deposit (I4); only a corrective 402 inside the original attempt signs a second voucher (with its own, possibly zero, increment).

### Concurrency and lock order
- One request per channel at a time: a lease on the channel row (`lease_token`, `lease_until`) spans "build payload → send → record response", like the idempotency lock spans the outbound call. The hub enforces the same rule (`channel_busy`).
- Lock order: channel row, then the wallet advisory lock (deposits) or the budget and counterparty rows (holds, claims, releases). `payments.Reserve` never locks a channel row, and nothing locks a budget row before a channel row, so the existing order (budget → counterparty → mandate → intent) has no cycle with it. Since I8 the balance projection rows (`wallet:`, `escrow:`, `escrow_held:`) are locked by every ledger write until COMMIT and come last; the residual cycle with the indexer's range transaction and its handling are in ADR-0004 (lock order).

### Finality and the indexer
- Claims, refunds, withdrawals and deposit execution are taken only from finalized blocks, in the indexer's range transaction, idempotently by `external_ref = bs:{kind}:{chainId}:0x{tx}:{logIndex}[:{period}]` (I5, I8). `Claimed`, `Deposited`, `Refunded`, `WithdrawInitiated`, `WithdrawFinalized` and `ChannelClosed` of the canonical contract are indexed for the agents' channel ids (topic 1).
- The indexer must not record the contract's refund transfers (`Transfer` from the contract to an agent wallet) as external funding (`ledger.Fund`): the channel poster books them as `channel_refund`. Transfers from the contract and from the deposit collector are excluded from deposit detection.
- The finality poller (always, whenever batch settlement is enabled) voids signed deposits whose authorization is unused at a finalized block past `validBefore` (`authorizationState(from, nonce)` at the finalized hash, as for `exact`); the recovery job voids unsigned deposit reservations. Both run rebalance in the same transaction.

### Reconciliation
New discrepancy kinds, computed at the cursor block like the existing ones:
- **`channel_overclaim`**: onchain `channels(id).totalClaimed` at the cursor is above the channel's `signed_ceiling`. The chain only accepts a claim backed by a voucher signature from the agent key, and the gateway never reserved that ceiling, so either the key signed outside the gateway (compromise) or the signer bypassed the reservation. The ledger cannot follow: `claimed ≤ signed_ceiling` is a `CHECK`, so the poster posts up to the ceiling, keeps the raw value in `onchain_total_claimed`, and the excess is reported (with the `Claimed` events) instead of booked. A tighter variant compares with the highest ceiling that actually has a stored signature.
- **`channel_balance_drift`**: `balance − totalClaimed` at the cursor differs from `escrow + escrow_held − pending deposits − (onchain_total_claimed − claimed)`, where pending deposits are reserved, not voided, and not yet executed at the cursor.
- **`channel_unknown_deposit`**: a `Deposited` event on an agent channel without a matching deposit authorization (someone else funded the channel; their money, not ours, but the exposure formula assumes it is ours).
- **`channel_overcharge`** (informational): finalized `totalClaimed` is above the sum of the `chargedAmount`s the seller reported in its payment responses. That is within the signed ceiling, so it is not a protocol violation, but it is a seller claiming more than it said it charged.
- `wallet_balance_drift` adds pending deposits to the expected wallet balance, as it already adds open holds; `onchain_no_intent` accepts an `AuthorizationUsed` whose nonce belongs to a deposit reservation.

### What the gateway does not do in R2
The gateway sends no transactions: deposits are executed by the facilitator, claims by the seller. Cooperative refund (through the SDK `Refund`, executed by the seller) and the payer's timed withdrawal (`initiateWithdraw` / `finalizeWithdraw`, which needs gas and a transaction sender) are designed above but are stretch goals.

## Consequences
- The budget is conservative: an agent that pays a channel at its full ceiling and is charged less keeps the difference held until a claim, a refund or a withdrawal releases it. Daily limits are spent by exposure, not by charges.
- I13 is enforced by the database for every writer, as I1, I3 and I12 are, and `claimed ≤ signed_ceiling` cannot be broken by a buggy poster; a chain that disagrees becomes a discrepancy, not a ledger entry.
- **`withdrawDelay` risk.** If the seller stops cooperating, the unclaimed escrow is locked: the payer must initiate a withdrawal and wait `withdrawDelay` (15 minutes to 30 days, capped by `max_withdraw_delay_s`), and in R2 the gateway cannot even initiate it. During the window the seller can still claim up to the signed ceiling, which is already held. Exposure is bounded by `escrow_max` and `max_channels_per_origin`. This goes into the threat model (I7).
- **Seller trust within the ceiling.** Over-claiming up to the signed ceiling is a trust violation, not a protocol violation (spec, "Security and Trust"). It is budgeted (held) and reported (`channel_overcharge`), not prevented.
- **Old vouchers never die.** A channel refunded to zero and funded again makes every old voucher claimable again. The exposure formula re-holds it on the deposit; an implementation that "resets" a channel after a refund would under-reserve.
- The hold on a channel is per channel and per budget period, so claims and releases split into one ledger transaction per period. That is more rows than `exact`, and it is what keeps the daily projections exact.
- The SDK client's local state (`chargedCumulativeAmount`, `balance`) is stored but never used for accounting; losing or corrupting it costs at most a corrective 402 round trip.

## Implementation notes (R2 review)
- **Deposit size.** The seller's `extra.minDeposit` only sets the minimum the SDK requires; without a policy `deposit_amount` the gateway deposits `max(minimum, 5 × amount)`, so a seller cannot size the agent's escrow. `escrow_max` trims it as before.
- **Contract identity.** The startup check compares the full runtime code with the pinned build, its immutables filled with the values for the configured chain (EIP-712 domain separator, chain id, address, name and version; the collector's settlement address). A masked comparison would accept the same bytecode deployed for another chain or a collector forwarding elsewhere.
- **Migration.** `00007` adds the widened and new constraints on existing tables (`ledger_accounts`, `ledger_transactions`, `recon_discrepancies`) as `NOT VALID`: existing rows already satisfy the narrower checks, and validation would scan and lock the ledger at upgrade.
- **Hub side.** The Rust hub accepts vouchers during a payer's timed withdrawal only up to what stays after `finalizeWithdraw` and claims the channel until the withdrawal finalizes, so a withdrawal cannot strand charges; a channel it cannot claim no longer blocks the others in a batch.

## Deviations from the plan sketch (iterations.md §4)
- `ledger_transactions.kind` gets `deposit`, `deposit_void`, `channel_hold`, `channel_claim`, `channel_release` and `channel_refund` instead of `deposit`, `claim`, `refund`: the hold and the release need their own kinds, and a voided deposit is not a refund.
- `channels` stores monotonic counters (`deposit_reserved`, `deposit_voided`, `deposit_final`, `refunded`, `signed_ceiling`, `claimed`, `onchain_total_claimed`) instead of one `deposited` column, so that every amount column only grows and the guard trigger can say so.
- The hold account is `escrow_held:{channel}`, not `held:{agent}`: the `exact` hold triggers bind `held:{agent}` to one intent and one amount, and a per-channel account makes I13 a balance check.
