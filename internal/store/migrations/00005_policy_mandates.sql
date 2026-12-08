-- I3: spend policies, budgets, mandates and admin keys.
--
-- budgets and counterparty_usage are a projection of the ledger per agent and
-- UTC day (period_start). They are not written by the application: a trigger
-- on ledger_transactions moves them in the same database transaction as every
-- hold, post and void (hold: held += amount; post: held -= amount, spent +=
-- amount; void: held -= amount), so the projection can never drift from the
-- ledger. CHECK spent + held <= limit_amount, and the trigger's check of every
-- hold against the agent's active policy, back the policy's limits (I2).
-- budgets.Reconcile compares the projection with the ledger.
--
-- A mandate is a human's approval of one payment above the policy's
-- threshold. It pins the normalized requirements by hash; the intent it
-- belongs to can become authorized only while the mandate is approved,
-- unexpired and consumed in the same transaction.

-- +goose Up

-- Operators of the admin API. Only the SHA-256 of the key is stored (keys are
-- 256-bit random, as for agents). A name is unique among unrevoked keys, so
-- an operator's key can be rotated: revoke it, then create a new one with
-- the same name (spendgate admin-key-revoke / admin-key-create).
CREATE TABLE admin_keys (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    name       text        NOT NULL CHECK (name <> ''),
    key_hash   bytea       NOT NULL UNIQUE CHECK (octet_length(key_hash) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz NULL
);

CREATE UNIQUE INDEX admin_keys_active_name ON admin_keys (name) WHERE revoked_at IS NULL;

-- +goose StatementBegin
CREATE FUNCTION admin_keys_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'admin_keys rows cannot be deleted (revoke instead)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- The only change is revoking, once.
    IF OLD.revoked_at IS NOT NULL OR NEW.revoked_at IS NULL
       OR (NEW.id, NEW.name, NEW.key_hash, NEW.created_at) IS DISTINCT FROM (OLD.id, OLD.name, OLD.key_hash, OLD.created_at) THEN
        RAISE EXCEPTION 'admin key % can only be revoked, once', OLD.id
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER admin_keys_guard
    BEFORE UPDATE OR DELETE ON admin_keys
    FOR EACH ROW EXECUTE FUNCTION admin_keys_guard();
CREATE TRIGGER admin_keys_no_truncate
    BEFORE TRUNCATE ON admin_keys
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- Versioned policy rules (internal/policy). A new version deactivates the
-- previous one in the same transaction; versions are never edited.
CREATE TABLE policies (
    id         bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    agent_id   uuid        NOT NULL REFERENCES agents (id),
    version    integer     NOT NULL CHECK (version > 0),
    rules      jsonb       NOT NULL CHECK (jsonb_typeof(rules) = 'object'),
    active     boolean     NOT NULL DEFAULT true,
    created_by text        NOT NULL CHECK (created_by <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT policies_agent_version_key UNIQUE (agent_id, version)
);

CREATE UNIQUE INDEX policies_one_active ON policies (agent_id) WHERE active;

-- +goose StatementBegin
CREATE FUNCTION policies_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'policies rows cannot be deleted'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- The only change is deactivating a version (when a newer one is put).
    IF NOT (OLD.active AND NOT NEW.active)
       OR (NEW.id, NEW.agent_id, NEW.version, NEW.rules, NEW.created_by, NEW.created_at)
          IS DISTINCT FROM (OLD.id, OLD.agent_id, OLD.version, OLD.rules, OLD.created_by, OLD.created_at) THEN
        RAISE EXCEPTION 'policy % v% is immutable (put a new version)', OLD.agent_id, OLD.version
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER policies_guard
    BEFORE UPDATE OR DELETE ON policies
    FOR EACH ROW EXECUTE FUNCTION policies_guard();
CREATE TRIGGER policies_no_truncate
    BEFORE TRUNCATE ON policies
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- Per agent and UTC day. limit_amount is the active policy's daily_max,
-- refreshed by every reservation, but never below what is already spent or
-- held: a limit lowered mid-day stops new holds, it cannot un-spend.
CREATE TABLE budgets (
    agent_id     uuid          NOT NULL REFERENCES agents (id),
    period_start date          NOT NULL,
    spent        numeric(78,0) NOT NULL DEFAULT 0 CHECK (spent >= 0),
    held         numeric(78,0) NOT NULL DEFAULT 0 CHECK (held >= 0),
    limit_amount numeric(78,0) NOT NULL CHECK (limit_amount >= 0),
    updated_at   timestamptz   NOT NULL DEFAULT now(),
    PRIMARY KEY (agent_id, period_start),
    -- I2.
    CONSTRAINT budgets_within_limit CHECK (spent + held <= limit_amount)
);

-- Per agent, UTC day and counterparty origin. limit_amount is the origin's
-- daily_max, NULL when the policy sets none.
CREATE TABLE counterparty_usage (
    agent_id     uuid          NOT NULL,
    period_start date          NOT NULL,
    origin       text          NOT NULL CHECK (origin <> ''),
    spent        numeric(78,0) NOT NULL DEFAULT 0 CHECK (spent >= 0),
    held         numeric(78,0) NOT NULL DEFAULT 0 CHECK (held >= 0),
    limit_amount numeric(78,0) NULL CHECK (limit_amount IS NULL OR limit_amount >= 0),
    updated_at   timestamptz   NOT NULL DEFAULT now(),
    PRIMARY KEY (agent_id, period_start, origin),
    FOREIGN KEY (agent_id, period_start) REFERENCES budgets (agent_id, period_start),
    CONSTRAINT counterparty_usage_within_limit CHECK (limit_amount IS NULL OR spent + held <= limit_amount)
);

-- The budget period and the policy version that authorized the intent.
-- NULL for intents created before I3 (they are not projected).
ALTER TABLE payment_intents
    ADD COLUMN period_start   date    NULL,
    ADD COLUMN policy_version integer NULL,
    ADD CONSTRAINT payment_intents_budgeted CHECK ((period_start IS NULL) = (policy_version IS NULL));

-- period_start and policy_version are decided when the intent is authorized
-- (an intent that waited for approval is charged to the day it is approved
-- and paid), then frozen with the other payment terms. They are frozen as
-- soon as the intent has a hold, whatever its state: the projection moves
-- the day the hold was charged to, and a post or void must move the same one.
-- +goose StatementBegin
CREATE FUNCTION payment_intents_budget_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (NEW.period_start, NEW.policy_version) IS DISTINCT FROM (OLD.period_start, OLD.policy_version)
       AND (OLD.state NOT IN ('created', 'approval_required')
            OR EXISTS (SELECT 1 FROM ledger_transactions WHERE intent_id = OLD.id AND kind = 'hold')) THEN
        RAISE EXCEPTION 'payment intent % budget period is immutable once authorized or held', OLD.id
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER payment_intents_budget_guard
    BEFORE UPDATE OF period_start, policy_version ON payment_intents
    FOR EACH ROW EXECUTE FUNCTION payment_intents_budget_guard();

-- The projection. Runs in the transaction that writes the hold, post or void;
-- the amount is the intent's (ledger_check_intent requires the ledger
-- transaction to carry exactly that amount). Rows are updated budget first,
-- then counterparty: the same order the reservation locks them in.
--
-- A hold is also checked against the agent's active policy, so the database
-- does not have to trust the limits the application wrote (budgets_policy):
-- the intent must be authorized under the active policy version (a policy
-- put while the reservation ran makes the hold fail, it is not charged under
-- the old rules), its origin listed with the payTo pinned, the amount within
-- per_payment_max, spent + held within daily_max and the origin's daily_max,
-- and an amount above mandate_threshold needs the intent's approved mandate,
-- used in this transaction. A pending mandate reserves nothing: no hold is
-- accepted for an intent in approval_required.
-- +goose StatementBegin
CREATE FUNCTION budgets_project() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    i           record;
    pol_version integer;
    pol_rules   jsonb;
    o           jsonb;
    used        numeric;
BEGIN
    SELECT agent_id, origin, amount, period_start, policy_version, state, pay_to INTO i
    FROM payment_intents WHERE id = NEW.intent_id;

    IF NEW.kind = 'hold' AND i.state = 'approval_required' THEN
        RAISE EXCEPTION 'hold for intent % waiting for approval: a pending mandate reserves nothing', NEW.intent_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_projection';
    END IF;

    IF i.period_start IS NULL THEN
        -- An agent with a policy is budgeted: its holds must carry a period.
        -- Intents of agents without one (they cannot pay through the
        -- gateway, which denies no_policy) and pre-I3 intents are not
        -- projected.
        IF NEW.kind = 'hold' AND EXISTS (SELECT 1 FROM policies WHERE agent_id = i.agent_id) THEN
            RAISE EXCEPTION 'hold for intent % has no budget period', NEW.intent_id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_projection';
        END IF;
        RETURN NULL;
    END IF;

    IF NEW.kind = 'hold' THEN
        IF i.state <> 'authorized' THEN
            RAISE EXCEPTION 'budgeted hold for intent % in state %: the intent must be authorized', NEW.intent_id, i.state
                USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_projection';
        END IF;
        SELECT p.version, p.rules INTO pol_version, pol_rules FROM policies p WHERE p.agent_id = i.agent_id AND p.active;
        IF pol_version IS DISTINCT FROM i.policy_version THEN
            RAISE EXCEPTION 'hold for intent % under policy v%, but the active policy is v%', NEW.intent_id, i.policy_version, pol_version
                USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
        END IF;
        SELECT e INTO o FROM jsonb_array_elements(pol_rules -> 'origins') e WHERE e ->> 'origin' = i.origin;
        IF o IS NULL OR NOT ((o -> 'pay_to') ? ('0x' || encode(i.pay_to, 'hex'))) THEN
            RAISE EXCEPTION 'hold for intent %: payTo 0x% is not pinned for % in policy v%',
                NEW.intent_id, encode(i.pay_to, 'hex'), i.origin, pol_version
                USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
        END IF;
        IF i.amount > (pol_rules ->> 'per_payment_max')::numeric THEN
            RAISE EXCEPTION 'hold for intent %: % is above per_payment_max', NEW.intent_id, i.amount
                USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
        END IF;
        IF pol_rules ->> 'mandate_threshold' IS NOT NULL AND i.amount > (pol_rules ->> 'mandate_threshold')::numeric
           AND NOT EXISTS (
               SELECT 1 FROM mandates
               WHERE intent_id = NEW.intent_id AND status = 'approved' AND consumed_at IS NOT NULL
                 AND max_amount >= i.amount) THEN
            RAISE EXCEPTION 'hold for intent %: % is above mandate_threshold and no approved mandate was used', NEW.intent_id, i.amount
                USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
        END IF;
    END IF;

    IF NEW.kind = 'hold' THEN
        UPDATE budgets SET held = held + i.amount, updated_at = now()
        WHERE agent_id = i.agent_id AND period_start = i.period_start
        RETURNING spent + held INTO used;
    ELSIF NEW.kind = 'post' THEN
        UPDATE budgets SET held = held - i.amount, spent = spent + i.amount, updated_at = now()
        WHERE agent_id = i.agent_id AND period_start = i.period_start;
    ELSE
        UPDATE budgets SET held = held - i.amount, updated_at = now()
        WHERE agent_id = i.agent_id AND period_start = i.period_start;
    END IF;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'ledger % for intent %: no budget for agent % on %', NEW.kind, NEW.intent_id, i.agent_id, i.period_start
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_projection';
    END IF;
    IF NEW.kind = 'hold' AND used > (pol_rules ->> 'daily_max')::numeric THEN
        RAISE EXCEPTION 'hold for intent %: spent + held % is above daily_max', NEW.intent_id, used
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
    END IF;

    IF NEW.kind = 'hold' THEN
        UPDATE counterparty_usage SET held = held + i.amount, updated_at = now()
        WHERE agent_id = i.agent_id AND period_start = i.period_start AND origin = i.origin
        RETURNING spent + held INTO used;
    ELSIF NEW.kind = 'post' THEN
        UPDATE counterparty_usage SET held = held - i.amount, spent = spent + i.amount, updated_at = now()
        WHERE agent_id = i.agent_id AND period_start = i.period_start AND origin = i.origin;
    ELSE
        UPDATE counterparty_usage SET held = held - i.amount, updated_at = now()
        WHERE agent_id = i.agent_id AND period_start = i.period_start AND origin = i.origin;
    END IF;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'ledger % for intent %: no counterparty usage for agent % on % at %',
            NEW.kind, NEW.intent_id, i.agent_id, i.period_start, i.origin
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_projection';
    END IF;
    IF NEW.kind = 'hold' AND o ->> 'daily_max' IS NOT NULL AND used > (o ->> 'daily_max')::numeric THEN
        RAISE EXCEPTION 'hold for intent %: spent + held % at % is above its daily_max', NEW.intent_id, used, i.origin
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_transactions_budgets
    AFTER INSERT ON ledger_transactions
    FOR EACH ROW WHEN (NEW.kind IN ('hold', 'post', 'void'))
    EXECUTE FUNCTION budgets_project();

-- spent and held are written only by budgets_project (a trigger: depth 2
-- here); rows start at zero and keep their key. The reservation creates rows
-- and refreshes limit_amount. Deletes would lose usage.
-- +goose StatementBegin
CREATE FUNCTION budgets_guard() RETURNS trigger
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

CREATE TRIGGER budgets_guard
    BEFORE INSERT OR UPDATE ON budgets
    FOR EACH ROW EXECUTE FUNCTION budgets_guard();
CREATE TRIGGER counterparty_usage_guard
    BEFORE INSERT OR UPDATE ON counterparty_usage
    FOR EACH ROW EXECUTE FUNCTION budgets_guard();
CREATE TRIGGER budgets_no_delete
    BEFORE DELETE ON budgets
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER budgets_no_truncate
    BEFORE TRUNCATE ON budgets
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER counterparty_usage_no_delete
    BEFORE DELETE ON counterparty_usage
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER counterparty_usage_no_truncate
    BEFORE TRUNCATE ON counterparty_usage
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- Mandates (review defect 9).
CREATE TABLE mandates (
    id                uuid          PRIMARY KEY DEFAULT gen_random_uuid(),
    agent_id          uuid          NOT NULL REFERENCES agents (id),
    intent_id         uuid          NOT NULL UNIQUE REFERENCES payment_intents (id),
    -- SHA-256 of the normalized requirements (mandates.Hash).
    requirements_hash bytea         NOT NULL CHECK (octet_length(requirements_hash) = 32),
    max_amount        numeric(78,0) NOT NULL CHECK (max_amount > 0 AND
                          max_amount <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    origin            text          NOT NULL CHECK (origin <> ''),
    pay_to            bytea         NOT NULL CHECK (octet_length(pay_to) = 20),
    network           text          NOT NULL CHECK (network <> ''),
    asset             bytea         NOT NULL CHECK (octet_length(asset) = 20),
    resource_url      text          NOT NULL CHECK (resource_url <> ''),
    -- What the paid request does, for the operator: its method, the SHA-256
    -- of the whole request (the Idempotency-Key request hash: method, URL,
    -- headers, body; part of requirements_hash) and the start of the body.
    method            text          NOT NULL CHECK (method <> ''),
    request_hash      bytea         NOT NULL CHECK (octet_length(request_hash) = 32),
    body_preview      text          NOT NULL DEFAULT '' CHECK (length(body_preview) <= 512),
    policy_version    integer       NOT NULL CHECK (policy_version > 0),
    -- superseded: the seller's requirements changed before the mandate was
    -- used; a new mandate replaces it.
    status            text          NOT NULL DEFAULT 'pending' CHECK (status IN (
                          'pending', 'approved', 'rejected', 'expired', 'superseded')),
    decided_by        text          NULL,
    decided_at        timestamptz   NULL,
    decision_note     text          NULL,
    -- Set when the payment it approved was authorized (hold placed).
    consumed_at       timestamptz   NULL,
    expires_at        timestamptz   NOT NULL,
    created_at        timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT mandates_decided CHECK ((decided_by IS NULL) = (decided_at IS NULL)),
    CONSTRAINT mandates_decision CHECK (status NOT IN ('approved', 'rejected') OR decided_at IS NOT NULL),
    CONSTRAINT mandates_consumed CHECK (consumed_at IS NULL OR status = 'approved'),
    CONSTRAINT mandates_ttl CHECK (expires_at > created_at)
);

CREATE INDEX mandates_open_idx ON mandates (expires_at) WHERE status IN ('pending', 'approved') AND consumed_at IS NULL;
CREATE INDEX mandates_agent_created_idx ON mandates (agent_id, created_at);

-- +goose StatementBegin
CREATE FUNCTION mandates_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    i record;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'mandates rows cannot be deleted'
            USING ERRCODE = 'insufficient_privilege';
    END IF;

    IF TG_OP = 'INSERT' THEN
        SELECT agent_id, state, amount, origin, pay_to, network, asset INTO i
        FROM payment_intents WHERE id = NEW.intent_id;
        IF NEW.status <> 'pending' OR NEW.decided_at IS NOT NULL OR NEW.consumed_at IS NOT NULL
           OR i.state IS DISTINCT FROM 'approval_required' OR i.agent_id <> NEW.agent_id
           OR i.amount > NEW.max_amount OR i.origin <> NEW.origin OR i.pay_to <> NEW.pay_to
           OR i.network <> NEW.network OR i.asset <> NEW.asset THEN
            RAISE EXCEPTION 'mandate for intent % must be inserted pending, for an approval_required intent with the same terms', NEW.intent_id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'mandates_guard';
        END IF;
        RETURN NEW;
    END IF;

    IF (NEW.id, NEW.agent_id, NEW.intent_id, NEW.requirements_hash, NEW.max_amount, NEW.origin, NEW.pay_to,
        NEW.network, NEW.asset, NEW.resource_url, NEW.method, NEW.request_hash, NEW.body_preview,
        NEW.policy_version, NEW.expires_at, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.agent_id, OLD.intent_id, OLD.requirements_hash, OLD.max_amount, OLD.origin, OLD.pay_to,
        OLD.network, OLD.asset, OLD.resource_url, OLD.method, OLD.request_hash, OLD.body_preview,
        OLD.policy_version, OLD.expires_at, OLD.created_at) THEN
        RAISE EXCEPTION 'mandate % terms are immutable', OLD.id
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- A decision is made once, by the pending -> approved/rejected step.
    IF (NEW.decided_by, NEW.decided_at, NEW.decision_note) IS DISTINCT FROM (OLD.decided_by, OLD.decided_at, OLD.decision_note)
       AND NOT (OLD.status = 'pending' AND NEW.status IN ('approved', 'rejected')) THEN
        RAISE EXCEPTION 'mandate % decision is immutable', OLD.id
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF OLD.consumed_at IS NOT NULL AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'mandate % was used and is final', OLD.id
            USING ERRCODE = 'insufficient_privilege';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF NOT ((OLD.status = 'pending' AND NEW.status IN ('approved', 'rejected', 'expired', 'superseded'))
                OR (OLD.status = 'approved' AND NEW.status IN ('expired', 'superseded'))) THEN
            RAISE EXCEPTION 'mandate %: % -> % is not allowed', OLD.id, OLD.status, NEW.status
                USING ERRCODE = 'check_violation', CONSTRAINT = 'mandates_transition';
        END IF;
        IF NEW.status = 'approved' AND NEW.expires_at <= now() THEN
            RAISE EXCEPTION 'mandate % expired at %', OLD.id, OLD.expires_at
                USING ERRCODE = 'check_violation', CONSTRAINT = 'mandates_transition';
        END IF;
    END IF;
    IF NEW.consumed_at IS DISTINCT FROM OLD.consumed_at
       AND (OLD.status <> 'approved' OR NEW.status <> 'approved' OR NEW.expires_at <= now()) THEN
        RAISE EXCEPTION 'mandate % can only be used while approved and unexpired', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'mandates_transition';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER mandates_guard
    BEFORE INSERT OR UPDATE OR DELETE ON mandates
    FOR EACH ROW EXECUTE FUNCTION mandates_guard();
CREATE TRIGGER mandates_no_truncate
    BEFORE TRUNCATE ON mandates
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- An intent leaves approval_required for authorized only through its
-- mandate: approved, used in this transaction, for at least the amount.
-- +goose StatementBegin
CREATE FUNCTION payment_intents_check_mandate() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM mandates
        WHERE intent_id = NEW.id AND status = 'approved' AND consumed_at IS NOT NULL
          AND max_amount >= NEW.amount) THEN
        RAISE EXCEPTION 'payment intent % was authorized without an approved mandate', NEW.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'payment_intents_mandate';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER payment_intents_mandate
    AFTER UPDATE OF state ON payment_intents
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (OLD.state = 'approval_required' AND NEW.state = 'authorized')
    EXECUTE FUNCTION payment_intents_check_mandate();

-- +goose Down
DROP TRIGGER payment_intents_mandate ON payment_intents;
DROP FUNCTION payment_intents_check_mandate();
DROP TABLE mandates;
DROP FUNCTION mandates_guard();
DROP TRIGGER ledger_transactions_budgets ON ledger_transactions;
DROP FUNCTION budgets_project();
DROP TRIGGER payment_intents_budget_guard ON payment_intents;
DROP FUNCTION payment_intents_budget_guard();
ALTER TABLE payment_intents
    DROP CONSTRAINT payment_intents_budgeted,
    DROP COLUMN policy_version,
    DROP COLUMN period_start;
DROP TABLE counterparty_usage;
DROP TABLE budgets;
DROP FUNCTION budgets_guard();
DROP TABLE policies;
DROP FUNCTION policies_guard();
DROP TABLE admin_keys;
DROP FUNCTION admin_keys_guard();
