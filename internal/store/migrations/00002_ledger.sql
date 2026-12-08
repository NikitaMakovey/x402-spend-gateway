-- Double-entry ledger with pending/post/void (TigerBeetle-style two-phase
-- transfers modelled as a held account). See docs/adr/0004.
--
-- I1:  every ledger transaction balances per (network, asset); rows are append-only;
--      entries are written by the database transaction that created their header.
-- I5:  external_ref is unique.
-- I12: an intent has at most one hold and at most one of {post, void}.
-- I3, I6, I12 across tables: a hold matches its intent, a post or void mirrors
--      the hold and commits with the intent becoming settled or voided, and an
--      authorization can be signed only for an authorized intent with a hold.

-- +goose Up
CREATE TABLE ledger_accounts (
    id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- wallet:{addr}, held:{agent}, expense:{origin}, equity:funding
    code        text        NOT NULL CHECK (code ~ '^[a-z]+:.+$'),
    network     text        NOT NULL CHECK (network <> ''),
    asset       bytea       NOT NULL CHECK (octet_length(asset) = 20),
    normal_side text        NOT NULL CHECK (normal_side IN ('debit', 'credit')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ledger_accounts_code_asset_key UNIQUE (code, network, asset)
);

CREATE TABLE ledger_transactions (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    intent_id    uuid        NULL REFERENCES payment_intents (id),
    -- deposit/claim/refund (payment channels) arrive with ADR-0007.
    kind         text        NOT NULL CHECK (kind IN ('fund', 'hold', 'post', 'void', 'adjust')),
    external_ref text        NOT NULL CHECK (external_ref <> ''),
    -- The top-level database transaction that inserted the header (set by
    -- ledger_transactions_stamp; pg_current_xact_id() is the same inside
    -- savepoints). Entries can only be added by that transaction.
    db_xid       xid8        NOT NULL DEFAULT pg_current_xact_id(),
    created_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ledger_transactions_external_ref_key UNIQUE (external_ref),
    CONSTRAINT ledger_transactions_intent_kind CHECK ((kind IN ('hold', 'post', 'void')) = (intent_id IS NOT NULL))
);

CREATE UNIQUE INDEX ledger_transactions_hold_per_intent
    ON ledger_transactions (intent_id) WHERE kind = 'hold';
-- I12: post and void share one slot, so an intent cannot be both.
CREATE UNIQUE INDEX ledger_transactions_resolution_per_intent
    ON ledger_transactions (intent_id) WHERE kind IN ('post', 'void');

CREATE TABLE ledger_entries (
    id         bigint        GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tx_id      uuid          NOT NULL REFERENCES ledger_transactions (id),
    account_id bigint        NOT NULL REFERENCES ledger_accounts (id),
    direction  text          NOT NULL CHECK (direction IN ('debit', 'credit')),
    -- A positive uint256.
    amount     numeric(78,0) NOT NULL CHECK (amount > 0 AND
                   amount <= 115792089237316195423570985008687907853269984665640564039457584007913129639935)
);

CREATE INDEX ledger_entries_tx_idx ON ledger_entries (tx_id);
CREATE INDEX ledger_entries_account_idx ON ledger_entries (account_id);

-- +goose StatementBegin
CREATE FUNCTION ledger_assert_balanced(p_tx uuid) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    r record;
BEGIN
    IF (SELECT count(*) FROM ledger_entries WHERE tx_id = p_tx) < 2 THEN
        RAISE EXCEPTION 'ledger transaction % has fewer than two entries', p_tx
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transaction_balanced';
    END IF;
    FOR r IN
        SELECT a.network, a.asset,
               sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END) AS net
        FROM ledger_entries e
        JOIN ledger_accounts a ON a.id = e.account_id
        WHERE e.tx_id = p_tx
        GROUP BY a.network, a.asset
        HAVING sum(CASE e.direction WHEN 'debit' THEN e.amount ELSE -e.amount END) <> 0
    LOOP
        RAISE EXCEPTION 'ledger transaction % is unbalanced for (%, 0x%): debits - credits = %',
            p_tx, r.network, encode(r.asset, 'hex'), r.net
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transaction_balanced';
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger_check_balanced() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'ledger_transactions' THEN
        PERFORM ledger_assert_balanced(NEW.id);
    ELSE
        PERFORM ledger_assert_balanced(NEW.tx_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- Deferred to COMMIT so that a transaction header and its entries can be
-- inserted by separate statements. The header trigger rejects empty
-- transactions; the entry trigger re-checks the whole transaction.
CREATE CONSTRAINT TRIGGER ledger_transactions_balanced
    AFTER INSERT ON ledger_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_balanced();

CREATE CONSTRAINT TRIGGER ledger_entries_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_balanced();

-- +goose StatementBegin
CREATE FUNCTION ledger_transactions_stamp() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.db_xid := pg_current_xact_id();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_transactions_stamp
    BEFORE INSERT ON ledger_transactions
    FOR EACH ROW EXECUTE FUNCTION ledger_transactions_stamp();

-- A committed ledger transaction is closed: even a balanced pair of entries
-- appended later by another database transaction would rewrite history.
-- +goose StatementBegin
CREATE FUNCTION ledger_entries_same_transaction() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (SELECT db_xid FROM ledger_transactions WHERE id = NEW.tx_id) IS DISTINCT FROM pg_current_xact_id() THEN
        RAISE EXCEPTION 'ledger transaction % was written by another database transaction; entries cannot be added to it', NEW.tx_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_entries_same_transaction';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_entries_same_transaction
    BEFORE INSERT ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_entries_same_transaction();

-- +goose StatementBegin
CREATE FUNCTION ledger_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only: % is not allowed', TG_TABLE_NAME, TG_OP
        USING ERRCODE = 'insufficient_privilege', TABLE = TG_TABLE_NAME;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_accounts_append_only
    BEFORE UPDATE OR DELETE ON ledger_accounts
    FOR EACH ROW EXECUTE FUNCTION ledger_append_only();
CREATE TRIGGER ledger_accounts_no_truncate
    BEFORE TRUNCATE ON ledger_accounts
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_append_only();

CREATE TRIGGER ledger_transactions_append_only
    BEFORE UPDATE OR DELETE ON ledger_transactions
    FOR EACH ROW EXECUTE FUNCTION ledger_append_only();
CREATE TRIGGER ledger_transactions_no_truncate
    BEFORE TRUNCATE ON ledger_transactions
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_append_only();

CREATE TRIGGER ledger_entries_append_only
    BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_append_only();
CREATE TRIGGER ledger_entries_no_truncate
    BEFORE TRUNCATE ON ledger_entries
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_append_only();

-- The triggers above bind every role, the table owner included, as long as
-- the triggers are enabled. Production connects as a role that owns nothing
-- and has only SELECT and INSERT on the ledger tables (see ADR-0004), so it
-- cannot disable them.

-- Intent consistency. Each entry of an intent's ledger transaction must be
-- exactly debit dr_code / credit cr_code for the amount, on the intent's
-- (network, asset).
-- +goose StatementBegin
CREATE FUNCTION ledger_assert_shape(p_tx uuid, p_kind text, dr_code text, cr_code text,
                                    p_network text, p_asset bytea, p_amount numeric) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF (SELECT count(*) FROM ledger_entries WHERE tx_id = p_tx) <> 2
       OR NOT EXISTS (
           SELECT 1 FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
           WHERE e.tx_id = p_tx AND e.direction = 'debit' AND a.code = dr_code
             AND a.network = p_network AND a.asset = p_asset AND e.amount = p_amount)
       OR NOT EXISTS (
           SELECT 1 FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
           WHERE e.tx_id = p_tx AND e.direction = 'credit' AND a.code = cr_code
             AND a.network = p_network AND a.asset = p_asset AND e.amount = p_amount) THEN
        RAISE EXCEPTION 'ledger % % must be exactly debit % / credit % for %',
            p_kind, p_tx, dr_code, cr_code, p_amount
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_intent_consistency';
    END IF;
END;
$$;
-- +goose StatementEnd

-- Checked at COMMIT for every hold, post and void:
--   hold: held:{agent} Dr / wallet:{agent wallet} Cr for the intent's amount,
--         while the intent is still open;
--   post: expense:{origin} Dr / the hold's held account Cr, for the held
--         amount, and the intent is settled;
--   void: the hold's wallet account Dr / its held account Cr, for the held
--         amount, and the intent is voided.
-- +goose StatementBegin
CREATE FUNCTION ledger_check_intent() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    i         record;
    held_code text;
    wallet    text;
BEGIN
    SELECT p.agent_id, p.network, p.asset, p.amount, p.origin, p.state, a.wallet_address
    INTO i
    FROM payment_intents p JOIN agents a ON a.id = p.agent_id
    WHERE p.id = NEW.intent_id;
    held_code := 'held:' || i.agent_id::text;

    IF NEW.kind = 'hold' THEN
        IF i.state NOT IN ('created', 'approval_required', 'authorized', 'submitted', 'cancelling') THEN
            RAISE EXCEPTION 'hold % for intent % in state %', NEW.id, NEW.intent_id, i.state
                USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_intent_consistency';
        END IF;
        PERFORM ledger_assert_shape(NEW.id, 'hold', held_code,
            'wallet:0x' || encode(i.wallet_address, 'hex'), i.network, i.asset, i.amount);
        RETURN NULL;
    END IF;

    -- post or void: mirror the hold.
    SELECT a.code INTO wallet
    FROM ledger_transactions t
    JOIN ledger_entries e ON e.tx_id = t.id AND e.direction = 'credit'
    JOIN ledger_accounts a ON a.id = e.account_id
    WHERE t.intent_id = NEW.intent_id AND t.kind = 'hold';
    IF wallet IS NULL THEN
        RAISE EXCEPTION 'ledger % % for intent % without a hold', NEW.kind, NEW.id, NEW.intent_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_intent_consistency';
    END IF;
    IF NEW.kind = 'post' THEN
        PERFORM ledger_assert_shape(NEW.id, 'post', 'expense:' || i.origin, held_code, i.network, i.asset, i.amount);
    ELSE
        PERFORM ledger_assert_shape(NEW.id, 'void', wallet, held_code, i.network, i.asset, i.amount);
    END IF;
    IF i.state <> (CASE NEW.kind WHEN 'post' THEN 'settled' ELSE 'voided' END) THEN
        RAISE EXCEPTION 'ledger % for intent % commits with the intent %', NEW.kind, NEW.intent_id, i.state
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_intent_consistency';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER ledger_transactions_intent_consistency
    AFTER INSERT ON ledger_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.kind IN ('hold', 'post', 'void'))
    EXECUTE FUNCTION ledger_check_intent();

-- The other direction: an intent with a hold becomes settled only together
-- with its post, and voided only together with its void.
-- +goose StatementBegin
CREATE FUNCTION payment_intents_check_resolution() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM ledger_transactions WHERE intent_id = NEW.id AND kind = 'hold')
       AND NOT EXISTS (
           SELECT 1 FROM ledger_transactions
           WHERE intent_id = NEW.id AND kind = CASE NEW.state WHEN 'settled' THEN 'post' ELSE 'void' END) THEN
        RAISE EXCEPTION 'payment intent % became % without the matching ledger %', NEW.id, NEW.state,
            CASE NEW.state WHEN 'settled' THEN 'post' ELSE 'void' END
            USING ERRCODE = 'check_violation', CONSTRAINT = 'payment_intents_resolution';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER payment_intents_resolution
    AFTER UPDATE OF state ON payment_intents
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.state IN ('settled', 'voided') AND OLD.state IS DISTINCT FROM NEW.state)
    EXECUTE FUNCTION payment_intents_check_resolution();

-- I3: a signature is attached only to an authorized intent whose hold
-- exists. The intent row is share-locked, so a concurrent void or settle
-- waits for this transaction (and then sees the signature) or has already
-- committed (and this check sees its state).
-- +goose StatementBegin
CREATE FUNCTION authorizations_check_signable() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    st text;
BEGIN
    SELECT state INTO st FROM payment_intents WHERE id = NEW.intent_id FOR SHARE;
    IF st IS DISTINCT FROM 'authorized'
       OR NOT EXISTS (SELECT 1 FROM ledger_transactions WHERE intent_id = NEW.intent_id AND kind = 'hold') THEN
        RAISE EXCEPTION 'authorization for intent % cannot be signed: intent is %, hold %', NEW.intent_id, st,
            CASE WHEN EXISTS (SELECT 1 FROM ledger_transactions WHERE intent_id = NEW.intent_id AND kind = 'hold')
                 THEN 'present' ELSE 'missing' END
            USING ERRCODE = 'check_violation', CONSTRAINT = 'authorizations_signable';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER authorizations_signable
    BEFORE UPDATE OF signature ON authorizations
    FOR EACH ROW WHEN (OLD.signature IS NULL AND NEW.signature IS NOT NULL)
    EXECUTE FUNCTION authorizations_check_signable();

-- +goose Down
DROP TRIGGER authorizations_signable ON authorizations;
DROP FUNCTION authorizations_check_signable();
DROP TRIGGER payment_intents_resolution ON payment_intents;
DROP FUNCTION payment_intents_check_resolution();
DROP TABLE ledger_entries;
DROP TABLE ledger_transactions;
DROP TABLE ledger_accounts;
DROP FUNCTION ledger_check_intent();
DROP FUNCTION ledger_assert_shape(uuid, text, text, text, text, bytea, numeric);
DROP FUNCTION ledger_entries_same_transaction();
DROP FUNCTION ledger_transactions_stamp();
DROP FUNCTION ledger_append_only();
DROP FUNCTION ledger_check_balanced();
DROP FUNCTION ledger_assert_balanced(uuid);
