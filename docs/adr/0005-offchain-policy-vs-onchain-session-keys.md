# ADR-0005: Off-chain spend policy and mandates vs onchain session keys / ERC-7710 / OMS

Status: accepted · 2026-12-09

## Context
I3 adds spend limits and human approval. ADR-0002 put enforcement in a custodial buyer-side gateway that holds the agent's signing key, and deferred the comparison with onchain enforcement to this ADR.

Requirements (iterations.md, I3):
- per-payment, per-UTC-day and per-counterparty limits;
- a `payTo` allowlist per origin, so rotating `payTo` cannot open a fresh limit (defect 4);
- a URL allowlist, a cap on the validity window, and a threshold above which a human approves (a mandate);
- an approval bound to the exact terms, so a price change after approval is refused (defect 9);
- zero overspend under concurrency (I2);
- the agent cannot reach the admin surface (I9).

Candidates:
1. **Off-chain policy in the gateway** (this ADR). The gateway evaluates JSON rules in the same Postgres transaction that places the ledger hold, before it signs anything.
2. **Smart-account session keys** (ERC-4337 accounts with a session-key / permissions module, e.g. ERC-7579 modules). The agent gets a key that the account itself limits: a token, a spender, a cap, an expiry.
3. **ERC-7710 delegations** (with ERC-7715 to request them). A delegator grants a delegate a redeemable permission with caveat enforcers: a spending cap, allowed targets and methods, a time window.
4. **Polygon OMS-style onchain limits**: a smart wallet that enforces agent limits in its contract.

## Decision
Enforce policy off-chain in the gateway for the MVP:
- versioned JSON rules per agent, evaluated by a pure `policy.Evaluate`;
- budgets projected from the ledger in the same transaction as hold, post and void, with `CHECK (spent + held <= limit)`;
- mandates bound to a `requirements_hash`;
- an admin API on its own listener.

Onchain enforcement (2–4) is the complementary model for the non-custodial variant. It stays a stretch goal, not part of I3.

### Why not onchain for I3
- **x402 `exact` signs an EIP-3009 `transferWithAuthorization` from the payer's address.** The facilitator calls the token, not the account. A session-key or delegation limit would only apply if the payer were a smart account and the token accepted its signature (ERC-1271). USDC v2.2 does accept ERC-1271 signatures in `transferWithAuthorization`. But a smart-account payer changes the payment flow the x402 SDK and facilitators verify today (signature type, counterfactual deployment, gas). It also needs the facilitator's support.
- **Onchain rules cannot see the counterparty as I3 defines it.** The counterparty is the resource origin, not `payTo`.
  - A caveat can restrict `to` addresses, which is exactly what defect 4 says is not enough.
  - The URL, the resource and the 402 the seller served are off-chain facts. Only the buyer's side sees them.
  - Binding the requirements (`requirements_hash`) and checking `resource.url` against the requested URL happen before the signature, off-chain, in any design.
- **Human approval needs state and a UI.** Pending, approved or rejected; an expiry; who decided. Onchain it would be one more delegation per approval, which means a transaction or a signature from the human's key for every large payment. Off-chain, an approval is a row that the database makes immutable.
- **Reconciliation.** The ledger (ADR-0004) already projects holds and posts. Budgets derived from it in the same transaction are exact. Onchain limits would still need an off-chain mirror for the agent's `/v1/budget` and for reporting.
- **Latency and cost.** Each policy check is one Postgres transaction. Onchain enforcement adds gas (paid by the facilitator for `exact`) and, for session keys, a deployed account per agent.

### What onchain enforcement would add, and the price of not having it
- **The gateway key is the trust root.** An attacker with the signing key (or the database and the key) can sign outside the policy. Off-chain policy cannot prevent this. Onchain caps would bound it.
  - Mitigations today: the narrow `SignIntent(intentID)` signer, which refuses intents without an open hold; the I4 indexer and reconciler, which detect the spend; a KMS or separate-process signer later.
  - With an onchain session key or delegation, a stolen gateway key could still spend only up to the onchain cap.
- **Off-chain policy is only as good as its writers.** The database enforces the budget backstop for anyone who goes through the ledger:
  - only the projection trigger writes `spent` and `held` (since I8 it runs as the owner, and the guard refuses a write from any other role's trigger: ADR-0004);
  - a hold of a budgeted agent must carry a period and needs a budget row, its intent must be `authorized` (a pending mandate reserves nothing), and its budget day is frozen once held;
  - the trigger checks every hold against the agent's active policy, not against the stored limits the application wrote: the policy version the intent was authorized under must be the active one, the origin listed with the `payTo` pinned, the amount within `per_payment_max`, `spent + held` within both `daily_max`, and an amount above `mandate_threshold` needs the intent's approved mandate, used in the same transaction;
  - an intent leaves `approval_required` only with an approved mandate that is consumed in the same transaction.
  - But a role that can disable triggers is outside the model (see ADR-0004 on roles).

### Shape of the off-chain design
- **Rules.** Per agent; the schema is in the README. Stored as append-only versions, one active (`policies`). Parsed strictly: unknown fields, keys that differ from a field name only in case and duplicate keys are errors, so a typo cannot widen a policy and the stored rules are the ones a reviewer reads. No policy means deny (`no_policy`). We do not write a DSL.
- **Evaluation.** `policy.Evaluate(rules, payment, usage)` is pure and returns `allow`, `deny` with a reason, or `needs_mandate`. The order of checks is:
  1. allowed assets;
  2. origin known;
  3. `resource.url` matches the requested URL (host, port, path; an `http` claim behind a TLS proxy is accepted);
  4. URL prefix;
  5. `payTo` pinned for the origin;
  6. per-payment limit;
  7. daily limit;
  8. origin daily limit;
  9. window, clamped to `max_window_s`;
  10. mandate threshold (strictly above).

  The reservation evaluates each acceptable requirement in the seller's order and takes the first that is not denied.
- **Concurrency (I2).** The reservation transaction, at READ COMMITTED, locks first the agent row (`FOR SHARE`), then the `budgets` row for (agent, UTC day), then the `counterparty_usage` row for (agent, day, origin), always in that order. Only after the locks does it read the active policy, evaluate and hold.
  - The agent row lock conflicts with `policy.Put` (`FOR NO KEY UPDATE` on the same row; it then updates `policies`, `budgets` and `counterparty_usage` in the same order). A put waits for the reservations in flight, and a reservation started during a put waits for it and reads the new version: a lowered limit, a removed origin or an emergency freeze applies to every reservation that commits after the put, including the use of an already approved mandate. Locking the `policies` row instead would not work: at READ COMMITTED, the re-check of `WHERE active` after the wait finds the old row deactivated.
  - The budget rows are a projection, updated by an `AFTER INSERT` trigger on `ledger_transactions`: hold → `held += amount`; post → `held -= amount`, `spent += amount`; void → `held -= amount`. The trigger uses the intent's `period_start` and origin, so a hold made at 23:59 is posted against its own day.
  - `limit_amount` is copied from the policy as `greatest(daily_max, spent + held)`. A lowered limit then blocks new holds without breaking the CHECK for holds that already exist.
  - `budgets.Reconcile` recomputes both levels from the ledger and lists the drift; `spendgate budgets-reconcile` runs it (exit status 1 on drift, for cron).
  - Intents created before I3 have no budget day and are not projected: on the UTC day of the upgrade, what an agent held or paid before it does not count toward that day's `daily_max`.
- **Mandates.**
  - `requirements_hash` is SHA-256 over a domain tag and the length-prefixed normalized terms: scheme, CAIP-2 network, asset, `payTo`, amount, origin, resource URL, the HTTP method and the request hash (the `Idempotency-Key` hash of method, URL, headers and body). `maxTimeoutSeconds` is excluded, because the gateway sets the window itself.
  - The operator sees what the paid request does next to what it costs: the method, the request hash and the first 256 bytes of the body (stored with the mandate). A rejection's note is returned to the agent.
  - A retry with the same `Idempotency-Key` re-fetches the 402, re-normalizes it and re-hashes it.
    - Same hash, approved, not expired, amount ≤ `max_amount`, and the current policy (minus the threshold) allows it → the mandate is consumed and the same intent is authorized with a hold.
    - Different hash → the mandate is superseded and its intent failed. A new intent and a new pending mandate follow (a 409 with `superseded_mandate_id`), or the payment goes through directly if the new terms are below the threshold.
  - Mandates expire, through the recovery job and lazily on retry. The database guards the lifecycle: immutable terms and decision, decided once, approval and use only before `expires_at`, used once.
  - A pending mandate does not reserve budget. The budget is checked again when the approved mandate is used.
- **Admin surface (I9).** A separate listener, `ADMIN_ADDR`, on loopback by default; it may not share a port with the agent listener, wildcard addresses included. The agent listener has no admin routes. Admin keys (`sga_…`) are stored as SHA-256 hashes. They are created, listed and revoked with database access (`spendgate admin-key-create|admin-key-list|admin-key-revoke`), never through the API; a revoked key stays revoked, and its name can be reused, so a leaked key is rotated without SQL. An agent key on the admin API gets 403, as a bearer token or in `X-Agent-Key`. `spendctl` is the CLI. The agent's own `/v1/budget` does not show the mandate threshold, which it could otherwise stay just below.

## Consequences
- The policy can use everything the gateway sees: the origin, the URL, the seller's 402, a human in the loop. Limits are exact and auditable against the ledger.
- The trust root is still the custodial gateway (the key, the database, the operator). The roadmap that reduces it:
  1. the I4 indexer and reconciler (detection);
  2. a KMS or separate-process signer;
  3. as a stretch goal, a non-custodial mode. There, the agent's funds sit in a smart account and the gateway holds only a session key or ERC-7710 delegation, capped per day and per token. The off-chain policy then becomes the fine-grained layer (origin, URL, mandates) inside a coarse onchain cap.
- Budgets are per UTC day and per origin. Rolling windows and per-asset decimals are later work. Amounts are atomic units of the payment asset, and one policy assumes one unit (`allowed_assets` can enforce that).
- A policy change applies to every reservation that commits after it. Holds that already exist are never undone by a lower limit.
