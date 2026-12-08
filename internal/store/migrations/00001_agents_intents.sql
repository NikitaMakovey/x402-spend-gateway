-- Agents, payment intents (with the state machine enforced in the database as
-- well as in Go, invariant I7) and EIP-3009 authorizations (I3, I4).

-- +goose Up

-- Raised by triggers on tables (or operations) that must never change.
-- +goose StatementBegin
CREATE FUNCTION forbid_modification() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '%: % is not allowed', TG_TABLE_NAME, TG_OP
        USING ERRCODE = 'insufficient_privilege', TABLE = TG_TABLE_NAME;
END;
$$;
-- +goose StatementEnd

CREATE TABLE agents (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    name           text        NOT NULL CHECK (name <> ''),
    -- SHA-256 of the agent API key. Keys are high-entropy random strings, so a
    -- plain hash (not a password KDF) is enough and allows an indexed lookup.
    api_key_hash   bytea       NOT NULL UNIQUE CHECK (octet_length(api_key_hash) = 32),
    wallet_address bytea       NOT NULL UNIQUE CHECK (octet_length(wallet_address) = 20),
    status         text        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    created_at     timestamptz NOT NULL DEFAULT now()
);

-- Allowed intent state transitions. internal/intents has the same table in Go;
-- a test asserts both are identical.
CREATE TABLE payment_intent_transitions (
    from_state text NOT NULL,
    to_state   text NOT NULL,
    PRIMARY KEY (from_state, to_state)
);

INSERT INTO payment_intent_transitions (from_state, to_state) VALUES
    ('created',           'approval_required'),
    ('created',           'authorized'),
    ('created',           'failed'),
    ('approval_required', 'authorized'),
    ('approval_required', 'failed'),
    ('approval_required', 'expired'),
    ('authorized',        'submitted'),
    ('authorized',        'settled'),
    ('authorized',        'cancelling'),
    ('authorized',        'voided'),
    ('submitted',         'settled'),
    ('submitted',         'cancelling'),
    ('submitted',         'voided'),
    ('cancelling',        'settled'),
    ('cancelling',        'voided');

-- The trigger on payment_intents trusts this table, so it is frozen: a row
-- added here would let an intent leave a terminal state.
CREATE TRIGGER payment_intent_transitions_frozen
    BEFORE INSERT OR UPDATE OR DELETE ON payment_intent_transitions
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER payment_intent_transitions_no_truncate
    BEFORE TRUNCATE ON payment_intent_transitions
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

CREATE TABLE payment_intents (
    id             uuid          PRIMARY KEY DEFAULT gen_random_uuid(),
    agent_id       uuid          NOT NULL REFERENCES agents (id),
    resource_url   text          NOT NULL CHECK (resource_url <> ''),
    origin         text          NOT NULL CHECK (origin <> ''),
    scheme         text          NOT NULL CHECK (scheme <> ''),
    network        text          NOT NULL CHECK (network <> ''),
    asset          bytea         NOT NULL CHECK (octet_length(asset) = 20),
    pay_to         bytea         NOT NULL CHECK (octet_length(pay_to) = 20),
    -- A positive uint256.
    amount         numeric(78,0) NOT NULL CHECK (amount > 0 AND
                       amount <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    state          text          NOT NULL DEFAULT 'created' CHECK (state IN (
                       'created', 'approval_required', 'authorized', 'submitted',
                       'settled', 'cancelling', 'voided', 'failed', 'expired')),
    tx_hash        bytea         NULL CHECK (tx_hash IS NULL OR octet_length(tx_hash) = 32),
    failure_reason text          NULL,
    created_at     timestamptz   NOT NULL DEFAULT now(),
    updated_at     timestamptz   NOT NULL DEFAULT now()
);

CREATE INDEX payment_intents_agent_created_idx ON payment_intents (agent_id, created_at);
-- Workers (finality poller, recovery job) scan non-terminal intents.
CREATE INDEX payment_intents_open_idx ON payment_intents (state)
    WHERE state IN ('authorized', 'submitted', 'cancelling');

-- +goose StatementBegin
CREATE FUNCTION payment_intents_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'payment_intents rows cannot be deleted'
            USING ERRCODE = 'insufficient_privilege';
    END IF;

    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'created' THEN
            RAISE EXCEPTION 'payment intent must be inserted in state created, got %', NEW.state
                USING ERRCODE = 'check_violation', CONSTRAINT = 'payment_intents_transition';
        END IF;
        RETURN NEW;
    END IF;

    -- UPDATE: the payment terms are immutable once the intent exists (I10: the
    -- signer re-reads them and must see what the policy approved).
    IF (NEW.id, NEW.agent_id, NEW.resource_url, NEW.origin, NEW.scheme, NEW.network,
        NEW.asset, NEW.pay_to, NEW.amount, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.agent_id, OLD.resource_url, OLD.origin, OLD.scheme, OLD.network,
        OLD.asset, OLD.pay_to, OLD.amount, OLD.created_at) THEN
        RAISE EXCEPTION 'payment intent % terms are immutable', OLD.id
            USING ERRCODE = 'insufficient_privilege';
    END IF;

    IF OLD.tx_hash IS NOT NULL AND NEW.tx_hash IS DISTINCT FROM OLD.tx_hash THEN
        RAISE EXCEPTION 'payment intent % tx_hash is already set', OLD.id
            USING ERRCODE = 'insufficient_privilege';
    END IF;

    IF NEW.state IS DISTINCT FROM OLD.state AND NOT EXISTS (
        SELECT 1 FROM payment_intent_transitions
        WHERE from_state = OLD.state AND to_state = NEW.state
    ) THEN
        RAISE EXCEPTION 'payment intent %: transition % -> % is not allowed', OLD.id, OLD.state, NEW.state
            USING ERRCODE = 'check_violation', CONSTRAINT = 'payment_intents_transition';
    END IF;

    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER payment_intents_guard
    BEFORE INSERT OR UPDATE OR DELETE ON payment_intents
    FOR EACH ROW EXECUTE FUNCTION payment_intents_guard();
CREATE TRIGGER payment_intents_no_truncate
    BEFORE TRUNCATE ON payment_intents
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- One EIP-3009 authorization per intent. The nonce and the validity window are
-- generated by the gateway and stored before anything is signed (I3).
CREATE TABLE authorizations (
    intent_id    uuid        PRIMARY KEY REFERENCES payment_intents (id),
    from_addr    bytea       NOT NULL CHECK (octet_length(from_addr) = 20),
    nonce        bytea       NOT NULL CHECK (octet_length(nonce) = 32),
    valid_after  bigint      NOT NULL CHECK (valid_after >= 0),
    valid_before bigint      NOT NULL,
    signature    bytea       NULL CHECK (signature IS NULL OR octet_length(signature) > 0),
    created_at   timestamptz NOT NULL DEFAULT now(),
    signed_at    timestamptz NULL,
    CONSTRAINT authorizations_window CHECK (valid_before > valid_after),
    CONSTRAINT authorizations_signed CHECK ((signature IS NULL) = (signed_at IS NULL)),
    -- I4: a nonce is never reused for the same payer.
    CONSTRAINT authorizations_from_nonce_key UNIQUE (from_addr, nonce)
);

-- +goose StatementBegin
CREATE FUNCTION authorizations_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'authorizations rows cannot be deleted'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- I3: the nonce is recorded unsigned; the signature comes later, once the
    -- hold exists (checked by authorizations_signable, 00002_ledger.sql).
    IF TG_OP = 'INSERT' THEN
        IF NEW.signature IS NOT NULL OR NEW.signed_at IS NOT NULL THEN
            RAISE EXCEPTION 'authorization for intent % must be inserted unsigned', NEW.intent_id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'authorizations_signable';
        END IF;
        RETURN NEW;
    END IF;
    -- The only allowed update is attaching the signature, once.
    IF OLD.signature IS NOT NULL
       OR (NEW.intent_id, NEW.from_addr, NEW.nonce, NEW.valid_after, NEW.valid_before, NEW.created_at)
          IS DISTINCT FROM
          (OLD.intent_id, OLD.from_addr, OLD.nonce, OLD.valid_after, OLD.valid_before, OLD.created_at) THEN
        RAISE EXCEPTION 'authorization for intent % is immutable except for attaching the signature once', OLD.intent_id
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER authorizations_guard
    BEFORE INSERT OR UPDATE OR DELETE ON authorizations
    FOR EACH ROW EXECUTE FUNCTION authorizations_guard();
-- Truncating would forget which (from, nonce) pairs were used (I4).
CREATE TRIGGER authorizations_no_truncate
    BEFORE TRUNCATE ON authorizations
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- +goose Down
DROP TABLE authorizations;
DROP FUNCTION authorizations_guard();
DROP TABLE payment_intents;
DROP FUNCTION payment_intents_guard();
DROP TABLE payment_intent_transitions;
DROP TABLE agents;
DROP FUNCTION forbid_modification();
