-- Account balance projection (I8; deferred in I7).
--
-- Until now a hold read the wallet's available balance as the sum of every
-- entry the wallet account ever had (ledger.Hold, under the wallet's advisory
-- lock), so its cost grew with the wallet's history: I7 measured 363 -> 52
-- postings/s on one wallet as its history grew from 0 to 300k deposits.
--
-- ledger_account_balances keeps one row per projected account with its
-- balance (debits - credits) and entry count. It is maintained only by
-- triggers, in the database transaction that writes the entries:
--
--   * ledger_accounts_balance_row (AFTER INSERT on ledger_accounts) creates
--     the zero row of every projected account;
--   * ledger_entries_project (AFTER INSERT on ledger_entries, per statement,
--     with the statement's new rows as a transition table) adds each
--     account's net amount and entry count. It locks the touched rows in
--     account id order first, so two statements that touch the same pair of
--     accounts (a hold: held + wallet; a void: wallet + held) cannot deadlock
--     on each other.
--
-- Projected accounts are the per-agent and per-channel asset accounts whose
-- balance is read under a lock on the money path: wallet:{addr} (hold and
-- channel deposit), held:{agent}, escrow:{ch} and escrow_held:{ch} (the
-- channel consistency check, I13). The shared sinks expense:{origin} and
-- equity:funding are not projected: one row per origin would serialize every
-- post to that origin across all agents until COMMIT, and nothing reads
-- their balance on the request path (ledger.Balance still sums them).
--
-- The ledger itself stays append-only and remains the source of truth:
--
--   * the projection rows can be written only from those triggers
--     (ledger_account_balances_guard: INSERT and UPDATE only at trigger
--     depth >= 2 and as the table owner, only balance and entries may
--     change; DELETE and TRUNCATE are refused). The trigger functions are
--     SECURITY DEFINER (they run as the owner), so the serving role needs
--     only SELECT on the table: grant it nothing else. EXECUTE on them is
--     revoked from PUBLIC, so a role that does not own the schema cannot
--     attach them to a temporary table of its own and fire them with rows
--     it chose (firing a trigger does not check EXECUTE), and each checks
--     the table it fires on;
--   * ledger_no_overdraft (deferred to COMMIT) refuses any transaction that
--     leaves a projected account below zero: the database backstop of the
--     Go-side ErrInsufficientFunds check, also against hand-written SQL;
--   * ledger.CheckProjection, `spendgate budgets-reconcile` and every recon
--     run (ledger_projection_drift) compare each row with SUM(entries).
--
-- The backfill below takes SHARE ROW EXCLUSIVE locks on the ledger tables,
-- so no entry can be written between the backfill and the trigger that
-- maintains the projection from then on (writers wait for the migration).
-- The lock waits at most lock_timeout (5 s) for in-flight transactions, so
-- a long-running one cannot make every writer queue behind the migration
-- indefinitely: on timeout the migration fails, changes nothing, and runs
-- again at the next start.
--
-- Hardening (I8 review), also for the I3 budget projection (00005, 00007):
--
--   * the budget projection functions budgets_project and
--     budgets_project_channel become SECURITY DEFINER with EXECUTE revoked
--     from PUBLIC, and budgets_guard lets spent/held change only at trigger
--     depth >= 2 *and* as the table owner. Before, any role with UPDATE on
--     budgets (the serving role needs it for limit_amount) could reset
--     spent/held from a trigger of its own on a temporary table (depth 2).
--     The serving role now needs only UPDATE (limit_amount, updated_at) on
--     budgets and counterparty_usage (ADR-0004);
--   * every trigger function of the schema runs with search_path pinned to
--     the schema, then pg_temp. Otherwise a temporary table named like a
--     ledger or budget table (pg_temp is searched first for tables) would
--     shadow the real one inside the triggers of the session that created
--     it, e.g. make the overdraft check read a fake balance.

-- +goose Up
SET LOCAL lock_timeout = '5s';
LOCK TABLE ledger_accounts, ledger_transactions, ledger_entries IN SHARE ROW EXCLUSIVE MODE;
SET LOCAL lock_timeout = 0;

CREATE TABLE ledger_account_balances (
    account_id bigint  PRIMARY KEY REFERENCES ledger_accounts (id),
    -- The account's code prefix; every projected account is debit-normal.
    class      text    NOT NULL CHECK (class IN ('wallet', 'held', 'escrow', 'escrow_held')),
    -- Debits minus credits over all the account's entries.
    balance    numeric NOT NULL DEFAULT 0,
    entries    bigint  NOT NULL DEFAULT 0 CHECK (entries >= 0)
);

-- +goose StatementBegin
CREATE FUNCTION ledger_projected_class(p_code text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
    SELECT CASE split_part(p_code, ':', 1)
        WHEN 'wallet' THEN 'wallet' WHEN 'held' THEN 'held'
        WHEN 'escrow' THEN 'escrow' WHEN 'escrow_held' THEN 'escrow_held'
    END
$$;
-- +goose StatementEnd

INSERT INTO ledger_account_balances (account_id, class, balance, entries)
SELECT a.id, ledger_projected_class(a.code),
       coalesce(sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END), 0),
       count(e.id)
FROM ledger_accounts a
LEFT JOIN ledger_entries e ON e.account_id = a.id
WHERE ledger_projected_class(a.code) IS NOT NULL
GROUP BY a.id;

-- A legacy ledger that already has a negative projected account would fail
-- the next transaction that touches it (ledger_no_overdraft), far from the
-- cause: refuse the migration instead, naming the accounts.
-- +goose StatementBegin
DO $$
DECLARE
    bad text;
BEGIN
    SELECT string_agg(a.code || ' (' || a.network || ') ' || b.balance, ', ' ORDER BY a.id) INTO bad
    FROM ledger_account_balances b JOIN ledger_accounts a ON a.id = b.account_id
    WHERE b.balance < 0;
    IF bad IS NOT NULL THEN
        RAISE EXCEPTION 'ledger_account_balances backfill: negative balances: %', bad
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_no_overdraft',
                  HINT = 'fix the ledger with balanced adjust transactions before upgrading';
    END IF;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger_accounts_balance_row() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
    IF TG_RELID <> 'ledger_accounts'::regclass OR TG_OP <> 'INSERT' OR TG_LEVEL <> 'ROW' THEN
        RAISE EXCEPTION 'ledger_accounts_balance_row: fired on %', TG_RELID::regclass
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF ledger_projected_class(NEW.code) IS NOT NULL THEN
        INSERT INTO ledger_account_balances (account_id, class) VALUES (NEW.id, ledger_projected_class(NEW.code));
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_accounts_balance_row
    AFTER INSERT ON ledger_accounts
    FOR EACH ROW EXECUTE FUNCTION ledger_accounts_balance_row();

-- +goose StatementBegin
CREATE FUNCTION ledger_entries_project() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
    IF TG_RELID <> 'ledger_entries'::regclass OR TG_OP <> 'INSERT' OR TG_LEVEL <> 'STATEMENT' THEN
        RAISE EXCEPTION 'ledger_entries_project: fired on %', TG_RELID::regclass
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- Lock order: account id. The UPDATE below then finds every row locked.
    PERFORM 1 FROM ledger_account_balances
    WHERE account_id IN (SELECT DISTINCT account_id FROM new_entries)
    ORDER BY account_id
    FOR UPDATE;
    UPDATE ledger_account_balances b
    SET balance = b.balance + d.net, entries = b.entries + d.n
    FROM (SELECT account_id,
                 sum(CASE direction WHEN 'debit' THEN amount ELSE -amount END) AS net,
                 count(*) AS n
          FROM new_entries GROUP BY account_id) d
    WHERE b.account_id = d.account_id;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_entries_project
    AFTER INSERT ON ledger_entries
    REFERENCING NEW TABLE AS new_entries
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_entries_project();

-- Only the triggers above write the projection (they run at depth 1 as the
-- owner; the guard on their writes at depth 2). Direct writes are refused
-- whoever issues them, the owner included (short of disabling the trigger),
-- and so are writes from another role's trigger (depth 2, but not the owner).
-- +goose StatementBegin
CREATE FUNCTION ledger_account_balances_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP IN ('DELETE', 'TRUNCATE') THEN
        RAISE EXCEPTION '%: % is not allowed; the projection is maintained by the ledger triggers', TG_TABLE_NAME, TG_OP
            USING ERRCODE = 'insufficient_privilege', TABLE = TG_TABLE_NAME;
    END IF;
    IF pg_trigger_depth() < 2 OR NOT pg_has_role(current_user, (SELECT relowner FROM pg_class WHERE oid = TG_RELID), 'USAGE') THEN
        RAISE EXCEPTION '%: written only by the ledger triggers (direct %)', TG_TABLE_NAME, TG_OP
            USING ERRCODE = 'insufficient_privilege', TABLE = TG_TABLE_NAME;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.balance <> 0 OR NEW.entries <> 0 THEN
            RAISE EXCEPTION '%: a new row starts at zero', TG_TABLE_NAME
                USING ERRCODE = 'insufficient_privilege', TABLE = TG_TABLE_NAME;
        END IF;
    ELSIF (NEW.account_id, NEW.class) IS DISTINCT FROM (OLD.account_id, OLD.class) THEN
        RAISE EXCEPTION '%: the key is immutable', TG_TABLE_NAME
            USING ERRCODE = 'insufficient_privilege', TABLE = TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_account_balances_guard
    BEFORE INSERT OR UPDATE OR DELETE ON ledger_account_balances
    FOR EACH ROW EXECUTE FUNCTION ledger_account_balances_guard();
CREATE TRIGGER ledger_account_balances_no_truncate
    BEFORE TRUNCATE ON ledger_account_balances
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_account_balances_guard();

-- No overdraft, checked at COMMIT (a transaction may pass through a negative
-- intermediate state, e.g. a channel hold recorded before its deposit, and
-- the other deferred checks report their own errors first).
-- +goose StatementBegin
CREATE FUNCTION ledger_check_overdraft() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    bal  numeric;
    code text;
BEGIN
    SELECT b.balance, a.code INTO bal, code
    FROM ledger_account_balances b JOIN ledger_accounts a ON a.id = b.account_id
    WHERE b.account_id = NEW.account_id;
    IF bal < 0 THEN
        RAISE EXCEPTION 'ledger account % would be overdrawn: balance %', code, bal
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_no_overdraft';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER ledger_no_overdraft
    AFTER UPDATE ON ledger_account_balances
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.balance < 0)
    EXECUTE FUNCTION ledger_check_overdraft();

-- I13 reads the channel's two balances from the projection instead of
-- summing the channel's whole history on every voucher.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION channels_assert_consistent(p_id bytea) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    ch        record;
    committed numeric;
    target    numeric;
    bal_held  numeric;
    bal_esc   numeric;
BEGIN
    SELECT * INTO ch FROM channels WHERE id = p_id;
    committed := ch.deposit_reserved - ch.deposit_voided - ch.refunded;
    target := greatest(0, least(ch.signed_ceiling, committed) - ch.claimed);
    SELECT coalesce(sum(b.balance), 0) INTO bal_held
    FROM ledger_accounts a JOIN ledger_account_balances b ON b.account_id = a.id
    WHERE a.code = 'escrow_held:0x' || encode(p_id, 'hex') AND a.network = ch.network AND a.asset = ch.token;
    SELECT coalesce(sum(b.balance), 0) INTO bal_esc
    FROM ledger_accounts a JOIN ledger_account_balances b ON b.account_id = a.id
    WHERE a.code = 'escrow:0x' || encode(p_id, 'hex') AND a.network = ch.network AND a.asset = ch.token;
    IF bal_held <> target OR bal_esc <> committed - ch.claimed - target OR bal_esc < 0 THEN
        RAISE EXCEPTION 'channel 0x%: escrow_held % (want %), escrow % (want %): the ledger does not match the channel counters',
            encode(p_id, 'hex'), bal_held, target, bal_esc, committed - ch.claimed - target
            USING ERRCODE = 'check_violation', CONSTRAINT = 'channels_ledger_consistent';
    END IF;
END;
$$;
-- +goose StatementEnd

ALTER TABLE recon_discrepancies
    DROP CONSTRAINT recon_discrepancies_kind_check,
    ADD CONSTRAINT recon_discrepancies_kind_check CHECK (kind IN (
        'onchain_no_intent', 'posted_not_onchain', 'stuck_submitted',
        'amount_mismatch', 'wallet_balance_drift', 'unrecorded_inflow',
        'channel_overclaim', 'channel_balance_drift', 'channel_unknown_deposit', 'channel_overcharge',
        'ledger_projection_drift')) NOT VALID;

-- Hardening (see the header). The budget projection runs as the owner; only
-- the owner, from a trigger, may move spent/held.
ALTER FUNCTION budgets_project() SECURITY DEFINER;
ALTER FUNCTION budgets_project_channel() SECURITY DEFINER;
REVOKE EXECUTE ON FUNCTION budgets_project(), budgets_project_channel(),
    ledger_entries_project(), ledger_accounts_balance_row() FROM PUBLIC;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION budgets_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.spent <> 0 OR NEW.held <> 0 THEN
            RAISE EXCEPTION '%: a new row starts with spent = held = 0', TG_TABLE_NAME
                USING ERRCODE = 'insufficient_privilege';
        END IF;
        RETURN NEW;
    END IF;
    -- The projection functions are SECURITY DEFINER: their writes arrive at
    -- depth 2 as the owner. Another role's trigger (a temporary table's,
    -- say) also reaches depth 2, but not as the owner.
    IF (NEW.spent, NEW.held) IS DISTINCT FROM (OLD.spent, OLD.held)
       AND (pg_trigger_depth() < 2
            OR NOT pg_has_role(current_user, (SELECT relowner FROM pg_class WHERE oid = TG_RELID), 'USAGE')) THEN
        RAISE EXCEPTION '%: spent and held are written only by the ledger projection', TG_TABLE_NAME
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF (NEW.agent_id, NEW.period_start) IS DISTINCT FROM (OLD.agent_id, OLD.period_start) THEN
        RAISE EXCEPTION '%: the key is immutable', TG_TABLE_NAME
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF TG_TABLE_NAME = 'counterparty_usage' THEN
        IF NEW.origin IS DISTINCT FROM OLD.origin THEN
            RAISE EXCEPTION '%: the key is immutable', TG_TABLE_NAME
                USING ERRCODE = 'insufficient_privilege';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- Every trigger function of the schema: search_path pinned to the schema,
-- pg_temp last (store_test TestTriggerFunctionsPinSearchPath keeps later
-- migrations honest: CREATE OR REPLACE drops the setting).
-- +goose StatementBegin
DO $$
DECLARE
    f regprocedure;
BEGIN
    FOR f IN
        SELECT p.oid FROM pg_proc p
        WHERE p.pronamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())
          AND p.prorettype = 'trigger'::regtype
    LOOP
        EXECUTE format('ALTER FUNCTION %s SET search_path = %I, pg_temp', f, current_schema());
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
    f regprocedure;
BEGIN
    FOR f IN
        SELECT p.oid FROM pg_proc p
        WHERE p.pronamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())
          AND p.prorettype = 'trigger'::regtype
    LOOP
        EXECUTE format('ALTER FUNCTION %s RESET search_path', f);
    END LOOP;
END;
$$;
-- +goose StatementEnd
GRANT EXECUTE ON FUNCTION budgets_project(), budgets_project_channel() TO PUBLIC;
ALTER FUNCTION budgets_project() SECURITY INVOKER;
ALTER FUNCTION budgets_project_channel() SECURITY INVOKER;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION budgets_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.spent <> 0 OR NEW.held <> 0 THEN
            RAISE EXCEPTION '%: a new row starts with spent = held = 0', TG_TABLE_NAME
                USING ERRCODE = 'insufficient_privilege';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.spent, NEW.held) IS DISTINCT FROM (OLD.spent, OLD.held) AND pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION '%: spent and held are written only by the ledger projection', TG_TABLE_NAME
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF (NEW.agent_id, NEW.period_start) IS DISTINCT FROM (OLD.agent_id, OLD.period_start) THEN
        RAISE EXCEPTION '%: the key is immutable', TG_TABLE_NAME
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF TG_TABLE_NAME = 'counterparty_usage' THEN
        IF NEW.origin IS DISTINCT FROM OLD.origin THEN
            RAISE EXCEPTION '%: the key is immutable', TG_TABLE_NAME
                USING ERRCODE = 'insufficient_privilege';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
ALTER TABLE recon_discrepancies
    DROP CONSTRAINT recon_discrepancies_kind_check,
    ADD CONSTRAINT recon_discrepancies_kind_check CHECK (kind IN (
        'onchain_no_intent', 'posted_not_onchain', 'stuck_submitted',
        'amount_mismatch', 'wallet_balance_drift', 'unrecorded_inflow',
        'channel_overclaim', 'channel_balance_drift', 'channel_unknown_deposit', 'channel_overcharge')) NOT VALID;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION channels_assert_consistent(p_id bytea) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    ch        record;
    committed numeric;
    target    numeric;
    bal_held  numeric;
    bal_esc   numeric;
BEGIN
    SELECT * INTO ch FROM channels WHERE id = p_id;
    committed := ch.deposit_reserved - ch.deposit_voided - ch.refunded;
    target := greatest(0, least(ch.signed_ceiling, committed) - ch.claimed);
    SELECT coalesce(sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END), 0) INTO bal_held
    FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
    WHERE a.code = 'escrow_held:0x' || encode(p_id, 'hex') AND a.network = ch.network AND a.asset = ch.token;
    SELECT coalesce(sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END), 0) INTO bal_esc
    FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
    WHERE a.code = 'escrow:0x' || encode(p_id, 'hex') AND a.network = ch.network AND a.asset = ch.token;
    IF bal_held <> target OR bal_esc <> committed - ch.claimed - target OR bal_esc < 0 THEN
        RAISE EXCEPTION 'channel 0x%: escrow_held % (want %), escrow % (want %): the ledger does not match the channel counters',
            encode(p_id, 'hex'), bal_held, target, bal_esc, committed - ch.claimed - target
            USING ERRCODE = 'check_violation', CONSTRAINT = 'channels_ledger_consistent';
    END IF;
END;
$$;
-- +goose StatementEnd
DROP TRIGGER ledger_no_overdraft ON ledger_account_balances;
DROP FUNCTION ledger_check_overdraft();
DROP TRIGGER ledger_entries_project ON ledger_entries;
DROP FUNCTION ledger_entries_project();
DROP TRIGGER ledger_accounts_balance_row ON ledger_accounts;
DROP FUNCTION ledger_accounts_balance_row();
DROP TABLE ledger_account_balances;
DROP FUNCTION ledger_account_balances_guard();
DROP FUNCTION ledger_projected_class(text);
