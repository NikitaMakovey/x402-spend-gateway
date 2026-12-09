-- I4: chain indexer and reconciliation (ADR-0006).
--
-- chain_blocks holds two kinds of rows per chain:
--   finalized = true:  blocks at or below the indexer's finalized cursor that
--                      the indexer stored (the cursor head of every advance and
--                      every block carrying an indexed event). Immutable.
--   finalized = false: staging, blocks above the finalized head, kept only to
--                      watch reorgs (parent_hash continuity). Staging rows are
--                      deleted when a reorg replaces them or when their height
--                      is finalized; they never feed the ledger.
-- chain_events holds token events of finalized blocks only; staging events
-- live in chain_events_staging and are deleted with their block.
--
-- indexer_cursor: one row per chain, the last finalized block fully indexed.
-- I8: the number never decreases, and the hash at a number never changes.
--
-- recon_runs / recon_discrepancies: the reconciler's reports.

-- +goose Up
CREATE TABLE chain_blocks (
    chain_id    bigint      NOT NULL CHECK (chain_id > 0),
    number      bigint      NOT NULL CHECK (number >= 0),
    hash        bytea       NOT NULL CHECK (octet_length(hash) = 32),
    parent_hash bytea       NOT NULL CHECK (octet_length(parent_hash) = 32),
    timestamp   bigint      NOT NULL CHECK (timestamp >= 0),
    finalized   boolean     NOT NULL,
    indexed_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (chain_id, number),
    CONSTRAINT chain_blocks_hash_key UNIQUE (chain_id, hash),
    -- Target of the events' (chain_id, block_number, block_hash) foreign keys.
    CONSTRAINT chain_blocks_number_hash_key UNIQUE (chain_id, number, hash)
);

CREATE INDEX chain_blocks_timestamp_idx ON chain_blocks (chain_id, timestamp) WHERE finalized;

-- A finalized block is history: never updated or deleted. A staging block can
-- only be deleted (a reorg, or its height became final).
-- +goose StatementBegin
CREATE FUNCTION chain_blocks_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'chain_blocks rows are immutable (block % of chain %)', OLD.number, OLD.chain_id
            USING ERRCODE = 'insufficient_privilege', TABLE = 'chain_blocks';
    END IF;
    IF OLD.finalized THEN
        RAISE EXCEPTION 'finalized block % of chain % cannot be deleted', OLD.number, OLD.chain_id
            USING ERRCODE = 'insufficient_privilege', TABLE = 'chain_blocks';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER chain_blocks_guard
    BEFORE UPDATE OR DELETE ON chain_blocks
    FOR EACH ROW EXECUTE FUNCTION chain_blocks_guard();
CREATE TRIGGER chain_blocks_no_truncate
    BEFORE TRUNCATE ON chain_blocks
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- Token events of the watched wallets (EIP-3009 and ERC-20) in finalized
-- blocks. authorization_used / authorization_canceled carry authorizer and
-- nonce; transfer carries from_addr, to_addr and value.
CREATE TABLE chain_events (
    chain_id     bigint        NOT NULL,
    tx_hash      bytea         NOT NULL CHECK (octet_length(tx_hash) = 32),
    log_index    integer       NOT NULL CHECK (log_index >= 0),
    block_number bigint        NOT NULL,
    block_hash   bytea         NOT NULL,
    token        bytea         NOT NULL CHECK (octet_length(token) = 20),
    kind         text          NOT NULL CHECK (kind IN ('authorization_used', 'authorization_canceled', 'transfer')),
    authorizer   bytea         NULL CHECK (octet_length(authorizer) = 20),
    nonce        bytea         NULL CHECK (octet_length(nonce) = 32),
    from_addr    bytea         NULL CHECK (octet_length(from_addr) = 20),
    to_addr      bytea         NULL CHECK (octet_length(to_addr) = 20),
    value        numeric(78,0) NULL CHECK (value >= 0 AND
                     value <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    indexed_at   timestamptz   NOT NULL DEFAULT now(),
    PRIMARY KEY (chain_id, tx_hash, log_index),
    FOREIGN KEY (chain_id, block_number, block_hash) REFERENCES chain_blocks (chain_id, number, hash),
    CONSTRAINT chain_events_shape CHECK (CASE kind
        WHEN 'transfer' THEN from_addr IS NOT NULL AND to_addr IS NOT NULL AND value IS NOT NULL
                             AND authorizer IS NULL AND nonce IS NULL
        ELSE authorizer IS NOT NULL AND nonce IS NOT NULL
             AND from_addr IS NULL AND to_addr IS NULL AND value IS NULL
    END)
);

CREATE INDEX chain_events_authorization_idx ON chain_events (chain_id, authorizer, nonce) WHERE kind <> 'transfer';
CREATE INDEX chain_events_block_idx ON chain_events (chain_id, block_number);
CREATE INDEX chain_events_to_idx ON chain_events (chain_id, to_addr) WHERE kind = 'transfer';
CREATE INDEX chain_events_from_idx ON chain_events (chain_id, from_addr) WHERE kind = 'transfer';

-- Only events of a finalized block are canonical.
-- +goose StatementBegin
CREATE FUNCTION chain_events_finalized() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM chain_blocks
                   WHERE chain_id = NEW.chain_id AND number = NEW.block_number
                     AND hash = NEW.block_hash AND finalized) THEN
        RAISE EXCEPTION 'chain event %:% references block % (0x%), which is not a finalized block',
            encode(NEW.tx_hash, 'hex'), NEW.log_index, NEW.block_number, encode(NEW.block_hash, 'hex')
            USING ERRCODE = 'check_violation', CONSTRAINT = 'chain_events_finalized';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER chain_events_finalized
    BEFORE INSERT ON chain_events
    FOR EACH ROW EXECUTE FUNCTION chain_events_finalized();
CREATE TRIGGER chain_events_append_only
    BEFORE UPDATE OR DELETE ON chain_events
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER chain_events_no_truncate
    BEFORE TRUNCATE ON chain_events
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- Events of staging blocks, keyed by block hash: a reorg deletes the block
-- and, by cascade, its events. Nothing reads them into the ledger.
CREATE TABLE chain_events_staging (
    chain_id     bigint        NOT NULL,
    block_hash   bytea         NOT NULL,
    log_index    integer       NOT NULL CHECK (log_index >= 0),
    block_number bigint        NOT NULL,
    tx_hash      bytea         NOT NULL CHECK (octet_length(tx_hash) = 32),
    token        bytea         NOT NULL CHECK (octet_length(token) = 20),
    kind         text          NOT NULL CHECK (kind IN ('authorization_used', 'authorization_canceled', 'transfer')),
    authorizer   bytea         NULL CHECK (octet_length(authorizer) = 20),
    nonce        bytea         NULL CHECK (octet_length(nonce) = 32),
    from_addr    bytea         NULL CHECK (octet_length(from_addr) = 20),
    to_addr      bytea         NULL CHECK (octet_length(to_addr) = 20),
    value        numeric(78,0) NULL CHECK (value >= 0 AND
                     value <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    PRIMARY KEY (chain_id, block_hash, log_index),
    FOREIGN KEY (chain_id, block_number, block_hash) REFERENCES chain_blocks (chain_id, number, hash) ON DELETE CASCADE,
    CONSTRAINT chain_events_staging_shape CHECK (CASE kind
        WHEN 'transfer' THEN from_addr IS NOT NULL AND to_addr IS NOT NULL AND value IS NOT NULL
                             AND authorizer IS NULL AND nonce IS NULL
        ELSE authorizer IS NOT NULL AND nonce IS NOT NULL
             AND from_addr IS NULL AND to_addr IS NULL AND value IS NULL
    END)
);

-- +goose StatementBegin
CREATE FUNCTION chain_events_staging_unfinalized() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM chain_blocks
               WHERE chain_id = NEW.chain_id AND number = NEW.block_number AND hash = NEW.block_hash AND finalized) THEN
        RAISE EXCEPTION 'staging event for finalized block %', NEW.block_number
            USING ERRCODE = 'check_violation', CONSTRAINT = 'chain_events_staging_unfinalized';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER chain_events_staging_unfinalized
    BEFORE INSERT ON chain_events_staging
    FOR EACH ROW EXECUTE FUNCTION chain_events_staging_unfinalized();

CREATE TABLE indexer_cursor (
    chain_id              bigint      PRIMARY KEY CHECK (chain_id > 0),
    last_finalized_number bigint      NOT NULL CHECK (last_finalized_number >= 0),
    last_finalized_hash   bytea       NOT NULL CHECK (octet_length(last_finalized_hash) = 32),
    -- The block the cursor was created at: events up to it are not indexed.
    start_number          bigint      NOT NULL CHECK (start_number >= 0),
    -- The tokens and wallets the cursor covers are configuration; changing
    -- them does not re-index earlier blocks (ADR-0006).
    updated_at            timestamptz NOT NULL DEFAULT now(),
    -- The cursor block is stored as a finalized block (the FK, and the
    -- guard below for `finalized`).
    FOREIGN KEY (chain_id, last_finalized_number, last_finalized_hash)
        REFERENCES chain_blocks (chain_id, number, hash)
);

-- I8: the finalized cursor never moves backwards, and the block at a height,
-- once final, never changes hash. It always points at a finalized block
-- (never at a staging row, which a reorg may delete). Rows are never deleted.
-- +goose StatementBegin
CREATE FUNCTION indexer_cursor_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'indexer_cursor rows cannot be deleted'
            USING ERRCODE = 'insufficient_privilege', TABLE = 'indexer_cursor';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF NEW.chain_id <> OLD.chain_id OR NEW.start_number <> OLD.start_number THEN
            RAISE EXCEPTION 'indexer_cursor chain_id and start_number are immutable'
                USING ERRCODE = 'insufficient_privilege', TABLE = 'indexer_cursor';
        END IF;
        IF NEW.last_finalized_number < OLD.last_finalized_number THEN
            RAISE EXCEPTION 'indexer cursor of chain % would move backwards: % -> %',
                OLD.chain_id, OLD.last_finalized_number, NEW.last_finalized_number
                USING ERRCODE = 'check_violation', CONSTRAINT = 'indexer_cursor_monotonic';
        END IF;
        IF NEW.last_finalized_number = OLD.last_finalized_number
           AND NEW.last_finalized_hash <> OLD.last_finalized_hash THEN
            RAISE EXCEPTION 'indexer cursor of chain %: finalized block % changed hash',
                OLD.chain_id, OLD.last_finalized_number
                USING ERRCODE = 'check_violation', CONSTRAINT = 'indexer_cursor_monotonic';
        END IF;
        NEW.updated_at := now();
    END IF;
    IF NOT EXISTS (SELECT 1 FROM chain_blocks
                   WHERE chain_id = NEW.chain_id AND number = NEW.last_finalized_number
                     AND hash = NEW.last_finalized_hash AND finalized) THEN
        RAISE EXCEPTION 'indexer cursor of chain % must point at a finalized block (block %)',
            NEW.chain_id, NEW.last_finalized_number
            USING ERRCODE = 'check_violation', CONSTRAINT = 'indexer_cursor_finalized';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER indexer_cursor_guard
    BEFORE INSERT OR UPDATE OR DELETE ON indexer_cursor
    FOR EACH ROW EXECUTE FUNCTION indexer_cursor_guard();
CREATE TRIGGER indexer_cursor_no_truncate
    BEFORE TRUNCATE ON indexer_cursor
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

CREATE TABLE recon_runs (
    id            bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    chain_id      bigint      NOT NULL CHECK (chain_id > 0),
    network       text        NOT NULL CHECK (network <> ''),
    started_at    timestamptz NOT NULL DEFAULT now(),
    finished_at   timestamptz NULL,
    -- The block range and the time window checked (inclusive blocks, empty
    -- when range_from > range_to; half-open time).
    range_from    bigint      NULL CHECK (range_from >= 0),
    range_to      bigint      NULL CHECK (range_to >= 0),
    time_from     timestamptz NULL,
    time_to       timestamptz NULL,
    -- The indexer's finalized cursor the run read (balances are taken there).
    cursor_number bigint      NULL CHECK (cursor_number >= 0),
    cursor_hash   bytea       NULL CHECK (octet_length(cursor_hash) = 32),
    -- stale: the cursor block was older than RECON_MAX_CURSOR_LAG, so recent
    -- activity was not checked; failed: the run stopped with `error`.
    status        text        NOT NULL DEFAULT 'running'
                      CHECK (status IN ('running', 'clean', 'discrepancies', 'stale', 'failed')),
    summary       jsonb       NULL,
    error         text        NULL,
    CONSTRAINT recon_runs_finished CHECK ((status = 'running') = (finished_at IS NULL)),
    CONSTRAINT recon_runs_failed CHECK ((status = 'failed') = (error IS NOT NULL)),
    -- A completed run records what it checked.
    CONSTRAINT recon_runs_complete CHECK (status IN ('running', 'failed') OR (
        range_from IS NOT NULL AND range_to IS NOT NULL AND cursor_number IS NOT NULL
        AND cursor_hash IS NOT NULL AND summary IS NOT NULL))
);

-- A run is evidence: it is inserted running and finished once (clean,
-- discrepancies, stale or failed); after that it cannot change or go away.
-- +goose StatementBegin
CREATE FUNCTION recon_runs_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' OR OLD.status <> 'running' OR NEW.status = 'running'
       OR (NEW.id, NEW.chain_id, NEW.network, NEW.started_at, NEW.time_from, NEW.time_to)
          IS DISTINCT FROM (OLD.id, OLD.chain_id, OLD.network, OLD.started_at, OLD.time_from, OLD.time_to) THEN
        RAISE EXCEPTION 'recon run % can only be finished, once', OLD.id
            USING ERRCODE = 'insufficient_privilege', TABLE = 'recon_runs';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER recon_runs_guard
    BEFORE UPDATE OR DELETE ON recon_runs
    FOR EACH ROW EXECUTE FUNCTION recon_runs_guard();
CREATE TRIGGER recon_runs_no_truncate
    BEFORE TRUNCATE ON recon_runs
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

CREATE TABLE recon_discrepancies (
    id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id      bigint      NOT NULL REFERENCES recon_runs (id),
    kind        text        NOT NULL CHECK (kind IN (
                    'onchain_no_intent', 'posted_not_onchain', 'stuck_submitted',
                    'amount_mismatch', 'wallet_balance_drift', 'unrecorded_inflow')),
    intent_id   uuid        NULL REFERENCES payment_intents (id),
    -- chain:{chainId}:0x{tx}:{logIndex} for an event, wallet:{chainId}:0x{addr}@{block} for a balance.
    chain_ref   text        NULL CHECK (chain_ref <> ''),
    details     jsonb       NOT NULL CHECK (jsonb_typeof(details) = 'object'),
    created_at  timestamptz NOT NULL DEFAULT now(),
    resolved_at timestamptz NULL
);

CREATE INDEX recon_discrepancies_run_idx ON recon_discrepancies (run_id);
CREATE INDEX recon_discrepancies_open_idx ON recon_discrepancies (kind) WHERE resolved_at IS NULL;

-- A discrepancy is evidence: it is added while its run is running, and the
-- only change is marking it resolved, once.
-- +goose StatementBegin
CREATE FUNCTION recon_discrepancies_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NOT EXISTS (SELECT 1 FROM recon_runs WHERE id = NEW.run_id AND status = 'running') THEN
            RAISE EXCEPTION 'recon discrepancies can only be added to a running run (run %)', NEW.run_id
                USING ERRCODE = 'insufficient_privilege', TABLE = 'recon_discrepancies';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'DELETE' OR OLD.resolved_at IS NOT NULL OR NEW.resolved_at IS NULL
       OR (NEW.id, NEW.run_id, NEW.kind, NEW.intent_id, NEW.chain_ref, NEW.details, NEW.created_at)
          IS DISTINCT FROM (OLD.id, OLD.run_id, OLD.kind, OLD.intent_id, OLD.chain_ref, OLD.details, OLD.created_at) THEN
        RAISE EXCEPTION 'recon discrepancy % can only be resolved, once', OLD.id
            USING ERRCODE = 'insufficient_privilege', TABLE = 'recon_discrepancies';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER recon_discrepancies_guard
    BEFORE INSERT OR UPDATE OR DELETE ON recon_discrepancies
    FOR EACH ROW EXECUTE FUNCTION recon_discrepancies_guard();
CREATE TRIGGER recon_discrepancies_no_truncate
    BEFORE TRUNCATE ON recon_discrepancies
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- +goose Down
DROP TABLE recon_discrepancies;
DROP FUNCTION recon_discrepancies_guard();
DROP TABLE recon_runs;
DROP FUNCTION recon_runs_guard();
DROP TABLE indexer_cursor;
DROP FUNCTION indexer_cursor_guard();
DROP TABLE chain_events_staging;
DROP FUNCTION chain_events_staging_unfinalized();
DROP TABLE chain_events;
DROP FUNCTION chain_events_finalized();
DROP TABLE chain_blocks;
DROP FUNCTION chain_blocks_guard();
