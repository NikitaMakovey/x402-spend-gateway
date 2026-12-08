# ADR-0004: Ledger with hold/post/void, intent state machine, idempotency keys

Status: accepted · 2026-12-09

## Context
I2 turns the gateway into something that moves money. An `exact` payment is a two-phase operation. The gateway reserves funds and signs an EIP-3009 authorization. The seller submits it. Only a finalized `authorizationState(from, nonce)` tells us whether the transfer happened (I5, I6). The process can crash between any two steps. The agent retries with the same `Idempotency-Key`. Workers (finality poller, recovery job) race the request path on the same intent.

We need (iterations.md §4): a balanced, append-only ledger (I1); unique `external_ref` (I5); intent transitions only through the state machine (I7); never both post and void for one intent (I12); unique `(from, nonce)` and Stripe-style key semantics (I4). The plan lists two references: pgledger and TigerBeetle pending/post/void.

## Decision

### Ledger: double entry, two-phase via a held account
- Accounts are keyed by `(code, network, asset)`. Codes: `wallet:{addr}`, `held:{agent}`, `expense:{origin}`, `equity:funding`. Equity is credit-normal. Everything else is debit-normal.
- Operations (`internal/ledger`). Each one is a two-entry transaction:

  | op | debit | credit | when |
  |---|---|---|---|
  | `Fund` | `wallet:{addr}` | `equity:funding` | tokens arrived in the wallet |
  | `Hold` | `held:{agent}` | `wallet:{addr}` | before signing, with the intent and the nonce |
  | `Post` | `expense:{origin}` | `held:{agent}` | finalized `authorizationState = true` |
  | `Void` | `wallet:{addr}` | `held:{agent}` | execution impossible, or a finalized cancel |

  This is TigerBeetle's pending/post/void with the pending amount made explicit as an account balance. TigerBeetle keeps `debits_pending` on the same account instead. `wallet:{addr}` is the *available* balance. The wallet's holdings are `wallet + held`, and they drop only on `Post`. That sum is what the I4 reconciler compares with `balanceOf` (`wallet_balance_drift`). `Post` and `Void` always move the full held amount (`exact` has a fixed price). Partial posts are for payment channels (ADR-0007).
- **Balance (I1).** Deferred constraint triggers on `ledger_transactions` and `ledger_entries` call `ledger_assert_balanced(tx)` at COMMIT. The check requires at least two entries, and Σdebit = Σcredit per `(network, asset)`. A cross-asset transaction that balances in total is still rejected. Amounts are `numeric(78,0)` with `CHECK (amount > 0 AND amount <= 2^256 − 1)` (the type alone would accept up to 10^78 − 1), and the direction is a separate column. `payment_intents.amount` has the same bound.
- **Append-only (I1).** `BEFORE UPDATE OR DELETE` row triggers and `BEFORE TRUNCATE` statement triggers on all three ledger tables raise `insufficient_privilege`. Corrections are new transactions (`adjust`).
- **Closed transactions (I1).** `ledger_transactions.db_xid` is stamped with `pg_current_xact_id()` by a `BEFORE INSERT` trigger (an explicit value is overwritten), and a `BEFORE INSERT` trigger on `ledger_entries` rejects an entry unless its transaction's `db_xid` is the current top-level transaction id. `pg_current_xact_id()` is the same inside savepoints, so composing writes with savepoints still works, but no later database transaction can append to a committed ledger transaction, not even a balanced pair.
- **One hold and one resolution per intent (I12).** There are two partial unique indexes: `(intent_id) WHERE kind = 'hold'` and `(intent_id) WHERE kind IN ('post','void')`. Post and void share one slot, so a racing post and void serialize on the index. The loser gets `ErrAlreadyResolved`. Go pre-checks return `ErrAlreadyPosted` / `ErrAlreadyVoided` without aborting the caller's transaction. A `CHECK` ties `intent_id IS NOT NULL` to the kinds hold/post/void.
- **`external_ref` (I5)** is `NOT NULL UNIQUE`. `Post` requires the onchain evidence, built by `payments.SettlementRef`: `eip3009:{chainId}:{from}:0x{nonce}`, with the decimal chain id and the lower-case payer address (e.g. `eip3009:80002:0xabc…:0x01…`). One spelling per transfer is what lets the unique index stop one transfer from settling two intents; any other writer (the I4 indexer) must use the same function. A hold's ref is `hold:{intent}`. A void's ref defaults to `void:{intent}`.
- **No overdraft.** `Hold` takes `pg_advisory_xact_lock(class, hashint8(wallet_account_id))`. It then checks the available balance and fails with `ErrInsufficientFunds`. Holds on one wallet serialize, and the test runs 25 parallel holds against 10 holds' worth of funds. We use an advisory lock rather than `SELECT … FOR UPDATE` because row locks need `UPDATE` privilege, which the ledger tables do not grant. `Hold` refuses REPEATABLE READ: its balance read must see holds committed while it waited for the lock.
- **Ledger ↔ intents (I3, I6, I12), checked by the database at COMMIT** (deferred constraint triggers; the Go API already behaves this way, the triggers stop any other writer: admin tools, reconciliation fixes, hand-written SQL):
  - a hold is exactly `held:{agent}` Dr / `wallet:{agent wallet}` Cr for the intent's amount, on the intent's `(network, asset)`, while the intent is open (`created`, `approval_required`, `authorized`, `submitted`, `cancelling`);
  - a post is exactly `expense:{origin}` Dr / the hold's held account Cr for the held amount, and commits with the intent `settled`; a void is exactly the hold's wallet account Dr / its held account Cr, and commits with the intent `voided`; neither exists without a hold;
  - an intent that has a hold becomes `settled` only together with its post, and `voided` only together with its void.
- **Composition.** Every write takes a caller-supplied `pgx.Tx`. The gateway commits intent + hold + authorization (+ idempotency recovery point) in one transaction, and the finality poller commits post + `settled` together. A failed operation can leave the transaction aborted, and the caller rolls back.
- **Isolation.** Every transaction that moves money (reserve, sign, submit, settle, void, recovery, idempotency `Begin`, `fund`) runs through `store.InTx`, which pins READ COMMITTED whatever the server, database or role default is. The workers' protocol is "lock the intent row, then read the authorization in a new statement"; under REPEATABLE READ the second read would use the snapshot taken before the lock wait, and the recovery job could void an intent that was signed while it waited (tested with `default_transaction_isolation = 'repeatable read'`).
- Balances are computed with `sum()` over entries. That is fine at I2 volumes. Running balances or snapshots can come with I7 load tests without changing the API.

### Intent state machine (I7)
- States: `created → {approval_required, authorized, failed}`, `approval_required → {authorized, failed, expired}`, `authorized → {submitted, settled, cancelling, voided}`, `submitted → {settled, cancelling, voided}`, `cancelling → {settled, voided}`. `settled`, `voided`, `failed` and `expired` are terminal.
  - `authorized`, `submitted` and `cancelling` carry an open hold.
  - `settled` ⇔ posted, `voided` ⇔ voided.
  - `failed` and `expired` never had a hold, so `expired` means the approval window lapsed. After a hold the end state is `settled` or `voided`.
  - `authorized → settled` covers a crash between sending the payment and recording `submitted`. `cancelling → settled` covers a transfer that wins the race against `cancelAuthorization`.
- `intents.Transition` is a compare-and-set: `UPDATE … WHERE id = $1 AND state = $expected`. It returns `*StateConflictError` carrying the actual state.
- The same table exists in the database (`payment_intent_transitions`). A trigger rejects any other state change, rejects inserts not in `created`, and makes the payment terms (`agent, url, origin, scheme, network, asset, pay_to, amount`) immutable (I10: the signer re-reads what the policy approved). `tx_hash` can be set once, and deletes and TRUNCATE are refused. The transition table itself is frozen (INSERT, UPDATE, DELETE and TRUNCATE raise), since the trigger trusts it. A test asserts the Go and SQL tables are equal, and another tries all 72 `(from, to)` pairs against the trigger.
- `tx_hash` is for the I4 indexer, which reads it from the chain. The seller's `PAYMENT-RESPONSE` transaction is a claim: the gateway logs it and does not store it.
- `authorizations`: `UNIQUE(from_addr, nonce)` (I4), `valid_before > valid_after`, no TRUNCATE (it would forget used nonces). A row is inserted unsigned; the signature can be attached exactly once (`signature IS NULL → value`), only while the intent is `authorized` and has a hold (I3; the trigger share-locks the intent row, so a concurrent void either waits or is seen), and nothing else is mutable. `intents.AttachSignature` checks the state in its `UPDATE` as well, and `SignIntent` additionally requires the hold to be open.

### Idempotency keys (I4)
Stripe semantics, brandur.org implementation shape:
- `PRIMARY KEY (agent_id, key)`, with `request_hash` = SHA-256 over length-prefixed method, target and body.
- `Begin` runs one short transaction: `INSERT … ON CONFLICT DO NOTHING`, then `SELECT … FOR UPDATE`. Concurrent first requests serialize on the primary key, so exactly one gets the lock and the rest get `ErrInProgress` (409).
  - Different hash: `ErrMismatch` (422).
  - Completed key: the stored response (status, headers, body) is replayed.
  - Lock older than `LockTimeout`, or released: the next request takes it over and gets `Lock.IntentID` as the **recovery point**. It resumes that intent with the same nonce and no second hold, which is the DoD property "retry creates no new nonce and no second hold".
  - Key older than `TTL` (24 h) and not locked: forgotten and treated as new.
- The lock is a committed row (`locked_at`, `lock_token`), not a database lock, so it can span the outbound HTTP call. The token makes `SetIntent`, `Complete` and `Release` fail with `ErrLockLost` for a holder whose lock was taken over.
- `SetIntent` and `Complete` take a `store.DBTX`, so the recovery point commits with the hold, and the stored response commits with `submitted`.
- The clock is injected, which keeps expiry tests deterministic. A retry that resumes an intent after the authorization's `validBefore` never gets a new nonce (I4). The answer depends on the recovery point's authorization: unsigned, it can never execute, so the retry gets `410 authorization_expired`, stored; signed, the transfer may have happened or may still happen until a finalized block passes `validBefore`, so the retry gets `409 payment_pending`, not stored, and a later retry gets the state the poller decided (`409 intent_resolved`, `settled` or `voided`), stored. Answering "expired" for a signed authorization would invite the agent to pay again under a new key.
- Stored responses are deleted once expired by the recovery job (`DeleteExpired` on every tick), not only lazily when the key is reused. A per-agent quota or rate limit on `/v1/fetch` comes with budgets (I3).

### Request path, recovery and finality (I2 part B)
- **Forward-proxy API, not CONNECT.** The agent sends `POST /v1/fetch {url, method, headers, body}` with its API key and an `Idempotency-Key`. Through a CONNECT tunnel the gateway would see only TLS bytes, so it could neither read the 402 nor attach `PAYMENT-SIGNATURE`. Terminating TLS for the agent (MITM) would need a gateway CA in the agent's trust store. The JSON API is explicit, and its request hash is well defined: method, URL, canonical headers, body.
- **Order of effects** (`internal/gateway`, `internal/payments`):
  1. unpaid request;
  2. on 402, `requirements.Policy.Select` (since I3: `requirements.Policy.Acceptable`, and the agent's spend policy picks among the acceptable requirements inside step 3, see ADR-0005);
  3. **one transaction**: `intent(created → authorized)`, `ledger.Hold`, `authorizations(from, nonce, validAfter = now − 60 s, validBefore = now + min(policy cap, maxTimeoutSeconds))`, `intent_requirements(accepted)` and `idempotency SetIntent`;
  4. `signer.SignIntent(intent)`;
  5. paid request;
  6. **one transaction**: `authorized → submitted` and `idempotency Complete(response)`.

  A crash between any two steps leaves a state the retry or a worker can finish:

  | crash after | state left | who finishes it | test (`test/e2e`) |
  |---|---|---|---|
  | 3 (hold, no signature) | `authorized`, unsigned | the agent's retry resumes and signs the same nonce; otherwise the recovery job voids it | `TestGatewayCrashAfterHoldResumes`, `TestGatewayCrashAfterHoldRecoveryVoids` |
  | 4 (signed, not sent) | `authorized`, signed | the retry re-sends the same signature; otherwise the poller voids after `validBefore` | `TestGatewayCrashAfterSignResendsSameSignature` |
  | 5 (sent, not recorded) | `authorized`, signed | the poller settles from `authorized` if the transfer is final, voids after `validBefore` otherwise; a retry re-sends (the seller answers "nonce used" if it already settled) | `TestGatewayCrashAfterSendSettlesOnce` |
  | 5, network error | `submitted`, key released (`502 payment_not_delivered`) | the retry re-sends the same payment; after `validBefore` it gets `409 payment_pending` until the poller decides | `TestGatewayPaymentNotDeliveredResends`, `TestGatewayRetryAfterWindowWaitsForFinality` |

  `TestGatewayRetriesProperty` (rapid) generates bursts of concurrent identical requests, a crash at step 3, 4 or 5 (or none) and stale locks between bursts, and checks one intent, nonce and hold per key, exactly one payment, and identical replays.
- **Accepted requirement is stored** (`intent_requirements`, append-only). A resumed request re-sends the original `accepted` object. It does not trust a fresh 402 that may carry other terms.
- **Recovery job: void, not sign.** An unsigned hold older than `RECOVERY_AFTER` (default 2 min) is voided. A signature made by a background job would reach nobody, yet it would stay a bearer authorization until `validBefore`. Without a signature the transfer cannot execute, so the void is immediately safe (I6). `SignIntent` and the job both lock the intent row and re-check `(authorized, unsigned)`. An intent therefore ends either signed or voided; the race is tested with a forced overlap (both sides queued on the row lock, both outcomes observed). One intent the job cannot void does not stop the others. The job also deletes expired idempotency keys.
- **Finality poller.** It reads `authorizationState(from, nonce)` with one `eth_call` pinned to the finalized block's **hash** (EIP-1898, `CallContractAtHash`). With the number, a load-balanced RPC could answer the second call from a lagging backend or from a non-canonical block at that height, and the poller could void a transfer that is in the canonical finalized block; with the hash, such a call fails and the poller retries on the next tick. Each tick checks at most `Batch` (100) intents, continuing after the last one it checked and wrapping around, so intents pending for their whole window cannot starve newer ones. `true` → `Post` with `external_ref = eip3009:{chainId}:{from}:{nonce}` → `settled`. `false` and `finalized.timestamp ≥ validBefore` → `Void` → `voided`. The head source is an interface: `FinalizedTag` reads the `finalized` tag, and the go-ethereum simulated backend serves it (every 32nd block is final), so the tests use the real tag. `LatestMinus{Depth}` is a development fallback for chains without the tag. The poller refuses a finalized head lower than one it already saw (part of I8). `cancelAuthorization` also sets `authorizationState`; the gateway does not cancel yet (planned for I3, still deferred after it), and when it does, the poller must check events before posting.

### Tooling
- Migrations: goose v3, SQL files embedded with `embed.FS`, applied by `store.Migrate` under a Postgres session lock (safe for concurrent replicas). `make migrate` runs the goose CLI against `DATABASE_URL`.
- Queries: pgx v5 with hand-written SQL. sqlc is not used. The query surface is small, the interesting logic is in constraints and triggers, and sqlc would add a code generator to keep reproducible.
- Tests run against real Postgres 17. `internal/store/pgtest` gives each test package one container via testcontainers-go in `TestMain`, or one temporary database on `SPENDGATE_TEST_DATABASE_URL`. Without docker the tests skip. CI sets `SPENDGATE_REQUIRE_DB=1`, so there they fail instead. Ledger tables cannot be truncated, so tests isolate themselves with fresh agents and random token addresses. A `rapid` state-machine test checks the ledger against a model: trial balance zero, available/held/expense, no overdraft, I12.

### Deviations from the schema sketch (iterations.md §4)
- `intent_requirements(intent_id, accepted, resource, extensions)` is new (migration 00004). It holds the seller requirement exactly as accepted, so a resumed request re-sends the same `accepted` object.
- `ledger_accounts` is unique on `(code, network, asset)`, not on `code`. A wallet holds several assets, and the balance trigger groups by the account's asset.
- `ledger_transactions.kind` allows `fund, hold, post, void, adjust`. `deposit/claim/refund` come with ADR-0007.
- `payment_intents` had no `period_start` / `policy_version` in I2 (migration 00005 adds them in I3, see ADR-0005). It gains `failure_reason` and `updated_at`.
- `idempotency_keys` stores `response_status`, `response_headers jsonb` and `response_body bytea` instead of one `response jsonb`, because seller bodies are arbitrary bytes. It adds `lock_token`, `completed_at` and `expires_at`.
- `agents` stores the SHA-256 of a 256-bit random key (`sgk_…`), with no password KDF: the key has full entropy, and lookups stay indexed.

## Consequences
- I1, I3 (DB part: no signature without an authorized intent and a hold), I4 (DB part), I5 (uniqueness), I6/I12 (post and void bound to the hold and the intent state), I7 and I12 hold even against buggy or hand-written SQL, not only through the Go API. The triggers bind every role, but the table owner can `ALTER TABLE … DISABLE TRIGGER`. The migrations do not create roles (names are deployment-specific): production should run migrations as the owner and serve as a separate role that owns nothing, with `SELECT, INSERT` on `ledger_*`, `intent_requirements`, `authorizations` and `agents`, `UPDATE` on `payment_intents`, `authorizations` (signature) and `idempotency_keys`, `DELETE` on `idempotency_keys`, and nothing else. (An earlier draft revoked UPDATE/DELETE/TRUNCATE from `PUBLIC`; that revoked nothing, since `PUBLIC` never has those privileges, and it was removed.)
- A balanced pair of entries appended later to a committed ledger transaction is rejected (`db_xid`, see above).
- Every hold on a wallet serializes on one advisory lock. That is intended: it is the overdraft guard. It bounds per-wallet throughput, which I7 will measure.
- The idempotency `LockTimeout` must exceed the longest request (outbound call plus signing). Otherwise a slow request is taken over: the recovery point stops a second hold, but the response may be computed twice.
- Each DB test package starts its own container (~2 s locally). That keeps packages independent and parallel, at the cost of nine containers per `go test ./...` (store, agents, intents, ledger, idempotency, signer, finality, recovery, e2e).
- The finalized head's hash is computed by go-ethereum from the header the RPC returns. A chain whose headers go-ethereum cannot hash exactly would make every by-hash call fail: the poller stops resolving (fail closed) rather than resolving wrongly.
