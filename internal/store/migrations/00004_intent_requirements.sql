-- The seller requirement an intent pays, exactly as the gateway accepted it.
-- A request resumed after a crash re-sends the same signed authorization with
-- this object as PaymentPayload.accepted (the seller matches it field by
-- field), instead of fetching and trusting a new 402. Written once, in the
-- transaction that creates the intent and its hold.

-- +goose Up
CREATE TABLE intent_requirements (
    intent_id  uuid        PRIMARY KEY REFERENCES payment_intents (id),
    accepted   jsonb       NOT NULL CHECK (jsonb_typeof(accepted) = 'object'),
    resource   jsonb       NULL,
    extensions jsonb       NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Same append-only guard as the ledger tables (00002_ledger.sql).
CREATE TRIGGER intent_requirements_append_only
    BEFORE UPDATE OR DELETE ON intent_requirements
    FOR EACH ROW EXECUTE FUNCTION ledger_append_only();
CREATE TRIGGER intent_requirements_no_truncate
    BEFORE TRUNCATE ON intent_requirements
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_append_only();

-- +goose Down
DROP TABLE intent_requirements;
