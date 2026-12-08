-- Idempotency keys per agent (Stripe / brandur.org style). I4.

-- +goose Up
CREATE TABLE idempotency_keys (
    agent_id         uuid        NOT NULL REFERENCES agents (id),
    key              text        NOT NULL CHECK (key <> '' AND length(key) <= 255),
    request_hash     bytea       NOT NULL CHECK (octet_length(request_hash) = 32),
    -- Recovery point: once set, a retry resumes this intent (same nonce, no
    -- second hold) instead of starting a new one.
    intent_id        uuid        NULL REFERENCES payment_intents (id),
    -- A request holds the key while locked_at is set; lock_token identifies the
    -- holder so a stale holder cannot complete a key that was taken over.
    locked_at        timestamptz NULL,
    lock_token       uuid        NULL,
    response_status  integer     NULL CHECK (response_status BETWEEN 100 AND 599),
    response_headers jsonb       NULL,
    response_body    bytea       NULL,
    completed_at     timestamptz NULL,
    created_at       timestamptz NOT NULL,
    expires_at       timestamptz NOT NULL,
    PRIMARY KEY (agent_id, key),
    CONSTRAINT idempotency_keys_lock CHECK ((locked_at IS NULL) = (lock_token IS NULL)),
    CONSTRAINT idempotency_keys_completed CHECK ((completed_at IS NULL) = (response_status IS NULL)),
    CONSTRAINT idempotency_keys_locked_or_completed CHECK (locked_at IS NULL OR completed_at IS NULL),
    CONSTRAINT idempotency_keys_ttl CHECK (expires_at > created_at)
);

CREATE INDEX idempotency_keys_expires_idx ON idempotency_keys (expires_at);

-- +goose Down
DROP TABLE idempotency_keys;
