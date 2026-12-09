-- Batch-settlement payment channels (ADR-0007).
--
-- A channel is an escrow on the x402BatchSettlement contract, funded by the
-- agent wallet (EIP-3009 deposits through the ERC3009DepositCollector) and
-- spent by cumulative vouchers the agent key signs. The money model:
--
--   deposit         escrow:{ch} Dr       / wallet:{payer} Cr   before the deposit is signed (I3)
--   deposit_void    wallet:{payer} Dr    / escrow:{ch} Cr      the deposit can no longer execute
--   channel_hold    escrow_held:{ch} Dr  / escrow:{ch} Cr      before a voucher is signed (budget: held)
--   channel_claim   expense:{origin} Dr  / escrow_held:{ch} Cr finalized Claimed (budget: held -> spent)
--   channel_release escrow:{ch} Dr       / escrow_held:{ch} Cr exposure lowered on finalized state
--   channel_refund  wallet:{payer} Dr    / escrow:{ch} Cr      finalized Refunded / WithdrawFinalized
--
-- I13, checked at COMMIT for every touched channel:
--   committed            = deposit_reserved - deposit_voided - refunded
--   bal(escrow_held:{ch}) = greatest(0, least(signed_ceiling, committed) - claimed)
--   bal(escrow:{ch})      = committed - claimed - bal(escrow_held:{ch}) >= 0
-- and claimed <= signed_ceiling is a CHECK.
--
-- Deviation from the R2 contract: ledger_transactions gains an amount column
-- for the channel kinds. The budget projection and the policy backstop run
-- AFTER INSERT on the header, before its entries exist, so the header must
-- carry the amount; ledger_channel_shape checks at COMMIT that the entries
-- move exactly that amount.

-- +goose Up

-- Lock time on a large ledger: the CHECK constraints this migration widens
-- on existing tables (ledger_accounts, ledger_transactions,
-- recon_discrepancies) are added NOT VALID, so the ALTERs do not scan the
-- tables while holding their ACCESS EXCLUSIVE lock. Every existing row
-- satisfies them: each replaces a narrower check (old kinds, old account
-- codes), and the new columns are NULL on old rows. New rows are checked
-- as usual. `ALTER TABLE ... VALIDATE CONSTRAINT ...` can be run online
-- later (SHARE UPDATE EXCLUSIVE) to mark them validated.

-- escrow_held:{channel} has an underscore in its prefix.
ALTER TABLE ledger_accounts
    DROP CONSTRAINT ledger_accounts_code_check,
    ADD CONSTRAINT ledger_accounts_code_check CHECK (code ~ '^[a-z_]+:.+$') NOT VALID;

CREATE TABLE channels (
    id                      bytea         PRIMARY KEY CHECK (octet_length(id) = 32),
    agent_id                uuid          NOT NULL REFERENCES agents (id),
    network                 text          NOT NULL CHECK (network <> ''),
    chain_id                bigint        NOT NULL CHECK (chain_id > 0),
    contract                bytea         NOT NULL CHECK (octet_length(contract) = 20),
    payer                   bytea         NOT NULL CHECK (octet_length(payer) = 20),
    payer_authorizer        bytea         NOT NULL CHECK (octet_length(payer_authorizer) = 20),
    receiver                bytea         NOT NULL CHECK (octet_length(receiver) = 20),
    receiver_authorizer     bytea         NOT NULL CHECK (octet_length(receiver_authorizer) = 20),
    token                   bytea         NOT NULL CHECK (octet_length(token) = 20),
    withdraw_delay          integer       NOT NULL CHECK (withdraw_delay BETWEEN 900 AND 2592000),
    salt                    bytea         NOT NULL CHECK (octet_length(salt) = 32),
    salt_index              integer       NOT NULL CHECK (salt_index >= 0),
    -- The counterparty the channel's claims are booked to (expense:{origin}).
    origin                  text          NOT NULL CHECK (origin <> ''),
    -- closed: the finalized balance equals totalClaimed (nothing left to claim or refund).
    status                  text          NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'closed')),
    deposit_reserved        numeric(39,0) NOT NULL DEFAULT 0,
    deposit_voided          numeric(39,0) NOT NULL DEFAULT 0,
    deposit_final           numeric(39,0) NOT NULL DEFAULT 0,
    refunded                numeric(39,0) NOT NULL DEFAULT 0,
    signed_ceiling          numeric(39,0) NOT NULL DEFAULT 0,
    claimed                 numeric(39,0) NOT NULL DEFAULT 0,
    -- Raw finalized mirrors of the contract state (recon only).
    onchain_total_claimed   numeric(39,0) NOT NULL DEFAULT 0,
    onchain_balance         numeric(39,0) NOT NULL DEFAULT 0,
    withdraw_finalize_after bigint        NOT NULL DEFAULT 0,
    -- The SDK client's local session; never read by accounting.
    sdk_state               jsonb         NULL,
    lease_token             uuid          NULL,
    lease_until             timestamptz   NULL,
    created_at              timestamptz   NOT NULL DEFAULT now(),
    updated_at              timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT channels_config_key UNIQUE (agent_id, network, token, receiver, receiver_authorizer, withdraw_delay, salt_index),
    CONSTRAINT channels_claimed_le_ceiling CHECK (claimed <= signed_ceiling),
    CONSTRAINT channels_amounts CHECK (
        deposit_reserved >= 0 AND deposit_voided >= 0 AND deposit_final >= 0 AND refunded >= 0
        AND signed_ceiling >= 0 AND claimed >= 0 AND onchain_total_claimed >= 0 AND onchain_balance >= 0
        AND deposit_reserved <= 340282366920938463463374607431768211455
        AND signed_ceiling <= 340282366920938463463374607431768211455
        AND onchain_total_claimed <= 340282366920938463463374607431768211455
        AND onchain_balance <= 340282366920938463463374607431768211455),
    CONSTRAINT channels_deposits CHECK (deposit_voided <= deposit_reserved
        AND deposit_final + deposit_voided <= deposit_reserved),
    CONSTRAINT channels_refunded CHECK (refunded <= deposit_final),
    CONSTRAINT channels_lease CHECK ((lease_token IS NULL) = (lease_until IS NULL))
);

CREATE INDEX channels_agent_idx ON channels (agent_id, network, token);

-- Identity columns are immutable; every counter only grows; rows are never
-- deleted. A closed channel opens again only with a new deposit (ours, or
-- one observed onchain).
-- +goose StatementBegin
CREATE FUNCTION channels_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF (NEW.deposit_reserved, NEW.deposit_voided, NEW.deposit_final, NEW.refunded, NEW.signed_ceiling,
            NEW.claimed, NEW.onchain_total_claimed, NEW.onchain_balance) IS DISTINCT FROM (0, 0, 0, 0, 0, 0, 0, 0)
           OR NEW.status <> 'open' THEN
            RAISE EXCEPTION 'channel 0x% must be inserted open with zero counters', encode(NEW.id, 'hex')
                USING ERRCODE = 'check_violation', CONSTRAINT = 'channels_monotonic';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.id, NEW.agent_id, NEW.network, NEW.chain_id, NEW.contract, NEW.payer, NEW.payer_authorizer,
        NEW.receiver, NEW.receiver_authorizer, NEW.token, NEW.withdraw_delay, NEW.salt, NEW.salt_index,
        NEW.origin, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.agent_id, OLD.network, OLD.chain_id, OLD.contract, OLD.payer, OLD.payer_authorizer,
        OLD.receiver, OLD.receiver_authorizer, OLD.token, OLD.withdraw_delay, OLD.salt, OLD.salt_index,
        OLD.origin, OLD.created_at) THEN
        RAISE EXCEPTION 'channel 0x% configuration is immutable', encode(OLD.id, 'hex')
            USING ERRCODE = 'insufficient_privilege', TABLE = 'channels';
    END IF;
    IF NEW.deposit_reserved < OLD.deposit_reserved OR NEW.deposit_voided < OLD.deposit_voided
       OR NEW.deposit_final < OLD.deposit_final OR NEW.refunded < OLD.refunded
       OR NEW.signed_ceiling < OLD.signed_ceiling OR NEW.claimed < OLD.claimed
       OR NEW.onchain_total_claimed < OLD.onchain_total_claimed THEN
        RAISE EXCEPTION 'channel 0x%: deposit, refund, ceiling and claim counters never decrease', encode(OLD.id, 'hex')
            USING ERRCODE = 'check_violation', CONSTRAINT = 'channels_monotonic';
    END IF;
    IF OLD.status = 'closed' AND NEW.status = 'open'
       AND NEW.deposit_reserved = OLD.deposit_reserved AND NEW.onchain_balance <= OLD.onchain_balance THEN
        RAISE EXCEPTION 'channel 0x% opens again only with a deposit', encode(OLD.id, 'hex')
            USING ERRCODE = 'check_violation', CONSTRAINT = 'channels_monotonic';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER channels_guard
    BEFORE INSERT OR UPDATE ON channels
    FOR EACH ROW EXECUTE FUNCTION channels_guard();
CREATE TRIGGER channels_no_delete
    BEFORE DELETE ON channels
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER channels_no_truncate
    BEFORE TRUNCATE ON channels
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- EIP-3009 deposit authorizations (receiveWithAuthorization to the
-- collector). The nonce is keccak256(abi.encode(channelId, salt)), with the
-- salt the SDK generates; it is recorded before the agent key signs (I3).
CREATE TABLE channel_deposits (
    id           uuid          PRIMARY KEY DEFAULT gen_random_uuid(),
    channel_id   bytea         NOT NULL REFERENCES channels (id),
    intent_id    uuid          NOT NULL REFERENCES payment_intents (id),
    from_addr    bytea         NOT NULL CHECK (octet_length(from_addr) = 20),
    collector    bytea         NOT NULL CHECK (octet_length(collector) = 20),
    amount       numeric(39,0) NOT NULL CHECK (amount > 0 AND amount <= 340282366920938463463374607431768211455),
    nonce        bytea         NOT NULL CHECK (octet_length(nonce) = 32),
    valid_after  bigint        NOT NULL CHECK (valid_after >= 0),
    valid_before bigint        NOT NULL,
    signature    bytea         NULL CHECK (signature IS NULL OR octet_length(signature) = 65),
    state        text          NOT NULL DEFAULT 'reserved' CHECK (state IN ('reserved', 'deposited', 'voided')),
    deposit_tx   bytea         NULL CHECK (deposit_tx IS NULL OR octet_length(deposit_tx) = 32),
    created_at   timestamptz   NOT NULL DEFAULT now(),
    signed_at    timestamptz   NULL,
    updated_at   timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT channel_deposits_window CHECK (valid_before > valid_after),
    CONSTRAINT channel_deposits_signed CHECK ((signature IS NULL) = (signed_at IS NULL)),
    -- I4: a nonce is never reused for the same payer (also across authorizations, below).
    CONSTRAINT channel_deposits_from_nonce_key UNIQUE (from_addr, nonce)
);

CREATE INDEX channel_deposits_channel_idx ON channel_deposits (channel_id);
CREATE INDEX channel_deposits_intent_idx ON channel_deposits (intent_id);
CREATE INDEX channel_deposits_open_idx ON channel_deposits (state) WHERE state = 'reserved';

-- I3/I4 for deposits: inserted reserved and unsigned with a nonce no
-- exact authorization uses; the signature is attached once, while reserved
-- and after the deposit's ledger transaction exists; the state moves
-- reserved -> deposited | voided only.
-- +goose StatementBegin
CREATE FUNCTION channel_deposits_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'reserved' OR NEW.signature IS NOT NULL OR NEW.deposit_tx IS NOT NULL THEN
            RAISE EXCEPTION 'channel deposit % must be inserted reserved and unsigned', NEW.id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'channel_deposits_signable';
        END IF;
        IF EXISTS (SELECT 1 FROM authorizations WHERE from_addr = NEW.from_addr AND nonce = NEW.nonce) THEN
            RAISE EXCEPTION 'channel deposit %: nonce 0x% is already used by an authorization of 0x%',
                NEW.id, encode(NEW.nonce, 'hex'), encode(NEW.from_addr, 'hex')
                USING ERRCODE = 'unique_violation', CONSTRAINT = 'channel_deposits_from_nonce_key';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.id, NEW.channel_id, NEW.intent_id, NEW.from_addr, NEW.collector, NEW.amount, NEW.nonce,
        NEW.valid_after, NEW.valid_before, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.channel_id, OLD.intent_id, OLD.from_addr, OLD.collector, OLD.amount, OLD.nonce,
        OLD.valid_after, OLD.valid_before, OLD.created_at)
       OR (OLD.signature IS NOT NULL AND NEW.signature IS DISTINCT FROM OLD.signature)
       OR (OLD.deposit_tx IS NOT NULL AND NEW.deposit_tx IS DISTINCT FROM OLD.deposit_tx) THEN
        RAISE EXCEPTION 'channel deposit % is immutable except for its signature, state and deposit tx (each set once)', OLD.id
            USING ERRCODE = 'insufficient_privilege', TABLE = 'channel_deposits';
    END IF;
    IF OLD.signature IS NULL AND NEW.signature IS NOT NULL
       AND (OLD.state <> 'reserved' OR NEW.state <> 'reserved'
            OR NOT EXISTS (SELECT 1 FROM ledger_transactions
                           WHERE kind = 'deposit' AND external_ref = 'bs:deposit:' || OLD.id::text)
            OR (SELECT state FROM payment_intents WHERE id = OLD.intent_id FOR SHARE) IS DISTINCT FROM 'authorized') THEN
        RAISE EXCEPTION 'channel deposit % cannot be signed: it is %, has no ledger deposit, or its intent is not authorized', OLD.id, OLD.state
            USING ERRCODE = 'check_violation', CONSTRAINT = 'channel_deposits_signable';
    END IF;
    IF NEW.state IS DISTINCT FROM OLD.state AND OLD.state <> 'reserved' THEN
        RAISE EXCEPTION 'channel deposit %: % is final', OLD.id, OLD.state
            USING ERRCODE = 'check_violation', CONSTRAINT = 'channel_deposits_transition';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER channel_deposits_guard
    BEFORE INSERT OR UPDATE ON channel_deposits
    FOR EACH ROW EXECUTE FUNCTION channel_deposits_guard();
CREATE TRIGGER channel_deposits_no_delete
    BEFORE DELETE ON channel_deposits
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER channel_deposits_no_truncate
    BEFORE TRUNCATE ON channel_deposits
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- The other direction of the nonce check.
-- +goose StatementBegin
CREATE FUNCTION authorizations_nonce_not_deposit() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM channel_deposits WHERE from_addr = NEW.from_addr AND nonce = NEW.nonce) THEN
        RAISE EXCEPTION 'authorization for intent %: nonce 0x% is already used by a channel deposit',
            NEW.intent_id, encode(NEW.nonce, 'hex')
            USING ERRCODE = 'unique_violation', CONSTRAINT = 'authorizations_from_nonce_key';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER authorizations_nonce_not_deposit
    BEFORE INSERT ON authorizations
    FOR EACH ROW EXECUTE FUNCTION authorizations_nonce_not_deposit();

-- Vouchers the gateway reserved for signing: one per intent and attempt
-- (a corrective 402 allows a second). increment is what the ceiling added to
-- the channel's high-water mark, and what was held.
CREATE TABLE channel_vouchers (
    id               bigint        GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    channel_id       bytea         NOT NULL REFERENCES channels (id),
    intent_id        uuid          NOT NULL REFERENCES payment_intents (id),
    attempt          smallint      NOT NULL CHECK (attempt IN (1, 2)),
    ceiling_before   numeric(39,0) NOT NULL CHECK (ceiling_before >= 0),
    ceiling          numeric(39,0) NOT NULL CHECK (ceiling > 0 AND ceiling <= 340282366920938463463374607431768211455),
    increment        numeric(39,0) NOT NULL,
    signature        bytea         NULL CHECK (signature IS NULL OR octet_length(signature) = 65),
    -- The seller's extra.chargedAmount for this payment (untrusted).
    reported_charged numeric(39,0) NULL CHECK (reported_charged IS NULL OR reported_charged >= 0),
    created_at       timestamptz   NOT NULL DEFAULT now(),
    signed_at        timestamptz   NULL,
    CONSTRAINT channel_vouchers_attempt_key UNIQUE (intent_id, attempt),
    CONSTRAINT channel_vouchers_increment CHECK (increment = greatest(0, ceiling - ceiling_before)),
    CONSTRAINT channel_vouchers_signed CHECK ((signature IS NULL) = (signed_at IS NULL))
);

CREATE INDEX channel_vouchers_channel_idx ON channel_vouchers (channel_id);

-- +goose StatementBegin
CREATE FUNCTION channel_vouchers_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.signature IS NOT NULL OR NEW.reported_charged IS NOT NULL THEN
            RAISE EXCEPTION 'channel voucher must be inserted unsigned'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'channel_vouchers_signable';
        END IF;
        IF NEW.ceiling > (SELECT signed_ceiling FROM channels WHERE id = NEW.channel_id) THEN
            RAISE EXCEPTION 'channel voucher: ceiling % is above the channel''s reserved ceiling', NEW.ceiling
                USING ERRCODE = 'check_violation', CONSTRAINT = 'channel_vouchers_signable';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.id, NEW.channel_id, NEW.intent_id, NEW.attempt, NEW.ceiling_before, NEW.ceiling, NEW.increment, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.channel_id, OLD.intent_id, OLD.attempt, OLD.ceiling_before, OLD.ceiling, OLD.increment, OLD.created_at)
       OR (OLD.signature IS NOT NULL AND NEW.signature IS DISTINCT FROM OLD.signature)
       OR (OLD.reported_charged IS NOT NULL AND NEW.reported_charged IS DISTINCT FROM OLD.reported_charged) THEN
        RAISE EXCEPTION 'channel voucher % is immutable except for its signature and reported charge (each set once)', OLD.id
            USING ERRCODE = 'insufficient_privilege', TABLE = 'channel_vouchers';
    END IF;
    -- I3/I13: no voucher signature above the reserved (and held) ceiling,
    -- nor for an intent that is no longer authorized (the intent row is
    -- share-locked, as for authorizations).
    IF OLD.signature IS NULL AND NEW.signature IS NOT NULL
       AND (OLD.ceiling > (SELECT signed_ceiling FROM channels WHERE id = OLD.channel_id FOR SHARE)
            OR (SELECT state FROM payment_intents WHERE id = OLD.intent_id FOR SHARE) IS DISTINCT FROM 'authorized') THEN
        RAISE EXCEPTION 'channel voucher % cannot be signed: ceiling above the reserved one, or the intent is not authorized', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'channel_vouchers_signable';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER channel_vouchers_guard
    BEFORE INSERT OR UPDATE ON channel_vouchers
    FOR EACH ROW EXECUTE FUNCTION channel_vouchers_guard();
CREATE TRIGGER channel_vouchers_no_delete
    BEFORE DELETE ON channel_vouchers
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER channel_vouchers_no_truncate
    BEFORE TRUNCATE ON channel_vouchers
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- The payloads sent to sellers, so a retry re-sends instead of re-signing (I4).
CREATE TABLE intent_payloads (
    intent_id  uuid        NOT NULL REFERENCES payment_intents (id),
    attempt    smallint    NOT NULL CHECK (attempt IN (1, 2)),
    payload    jsonb       NOT NULL CHECK (jsonb_typeof(payload) = 'object'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (intent_id, attempt)
);

CREATE TRIGGER intent_payloads_append_only
    BEFORE UPDATE OR DELETE ON intent_payloads
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER intent_payloads_no_truncate
    BEFORE TRUNCATE ON intent_payloads
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- Finalized events of the batch-settlement contract for the agents'
-- channels; immutable like chain_events.
CREATE TABLE channel_events (
    chain_id       bigint        NOT NULL,
    tx_hash        bytea         NOT NULL CHECK (octet_length(tx_hash) = 32),
    log_index      integer       NOT NULL CHECK (log_index >= 0),
    block_number   bigint        NOT NULL,
    block_hash     bytea         NOT NULL,
    contract       bytea         NOT NULL CHECK (octet_length(contract) = 20),
    kind           text          NOT NULL CHECK (kind IN ('deposited', 'claimed', 'refunded',
                                     'withdraw_initiated', 'withdraw_finalized', 'channel_closed')),
    channel_id     bytea         NOT NULL CHECK (octet_length(channel_id) = 32),
    sender         bytea         NULL CHECK (sender IS NULL OR octet_length(sender) = 20),
    amount         numeric(39,0) NULL CHECK (amount IS NULL OR amount >= 0),
    new_total      numeric(39,0) NULL CHECK (new_total IS NULL OR new_total >= 0),
    finalize_after bigint        NULL,
    indexed_at     timestamptz   NOT NULL DEFAULT now(),
    PRIMARY KEY (chain_id, tx_hash, log_index),
    FOREIGN KEY (chain_id, block_number, block_hash) REFERENCES chain_blocks (chain_id, number, hash)
);

CREATE INDEX channel_events_channel_idx ON channel_events (channel_id, block_number, log_index);

CREATE TRIGGER channel_events_finalized
    BEFORE INSERT ON channel_events
    FOR EACH ROW EXECUTE FUNCTION chain_events_finalized();
CREATE TRIGGER channel_events_append_only
    BEFORE UPDATE OR DELETE ON channel_events
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER channel_events_no_truncate
    BEFORE TRUNCATE ON channel_events
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- Ledger: the channel kinds.
ALTER TABLE ledger_transactions
    DROP CONSTRAINT ledger_transactions_kind_check,
    DROP CONSTRAINT ledger_transactions_intent_kind,
    ADD COLUMN channel_id   bytea         NULL,
    ADD COLUMN period_start date          NULL,
    ADD COLUMN amount       numeric(78,0) NULL,
    ADD CONSTRAINT ledger_transactions_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels (id) NOT VALID,
    ADD CONSTRAINT ledger_transactions_amount_check CHECK (amount IS NULL OR amount > 0) NOT VALID,
    ADD CONSTRAINT ledger_transactions_kind_check CHECK (kind IN (
        'fund', 'hold', 'post', 'void', 'adjust',
        'deposit', 'deposit_void', 'channel_hold', 'channel_claim', 'channel_release', 'channel_refund')) NOT VALID,
    ADD CONSTRAINT ledger_transactions_intent_kind CHECK (CASE
        WHEN kind IN ('hold', 'post', 'void', 'deposit', 'deposit_void') THEN intent_id IS NOT NULL
        WHEN kind = 'channel_hold' THEN true -- NULL: a re-exposure hold without a voucher
        ELSE intent_id IS NULL END) NOT VALID,
    ADD CONSTRAINT ledger_transactions_channel_kind CHECK (
        (kind IN ('deposit', 'deposit_void', 'channel_hold', 'channel_claim', 'channel_release', 'channel_refund'))
            = (channel_id IS NOT NULL)
        AND (channel_id IS NULL) = (amount IS NULL)) NOT VALID,
    ADD CONSTRAINT ledger_transactions_channel_period CHECK (
        (kind IN ('channel_hold', 'channel_claim', 'channel_release')) = (period_start IS NOT NULL)) NOT VALID;

CREATE INDEX ledger_transactions_channel_idx ON ledger_transactions (channel_id, period_start) WHERE channel_id IS NOT NULL;
CREATE INDEX ledger_transactions_channel_hold_intent_idx ON ledger_transactions (intent_id) WHERE kind = 'channel_hold';

-- Every channel transaction is exactly the two-entry shape of its kind on
-- the channel's (network, token), for the header's amount; an intent it
-- names is a batch-settlement payment of the channel's agent to its receiver.
-- +goose StatementBegin
CREATE FUNCTION ledger_check_channel() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    ch     record;
    escrow text;
    held   text;
    wallet text;
    dr     text;
    cr     text;
BEGIN
    SELECT * INTO ch FROM channels WHERE id = NEW.channel_id;
    escrow := 'escrow:0x' || encode(ch.id, 'hex');
    held := 'escrow_held:0x' || encode(ch.id, 'hex');
    wallet := 'wallet:0x' || encode(ch.payer, 'hex');
    CASE NEW.kind
        WHEN 'deposit' THEN dr := escrow; cr := wallet;
        WHEN 'deposit_void' THEN dr := wallet; cr := escrow;
        WHEN 'channel_hold' THEN dr := held; cr := escrow;
        WHEN 'channel_claim' THEN dr := 'expense:' || ch.origin; cr := held;
        WHEN 'channel_release' THEN dr := escrow; cr := held;
        ELSE dr := wallet; cr := escrow; -- channel_refund
    END CASE;
    IF (SELECT count(*) FROM ledger_entries WHERE tx_id = NEW.id) <> 2
       OR NOT EXISTS (
           SELECT 1 FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
           WHERE e.tx_id = NEW.id AND e.direction = 'debit' AND a.code = dr
             AND a.network = ch.network AND a.asset = ch.token AND e.amount = NEW.amount)
       OR NOT EXISTS (
           SELECT 1 FROM ledger_entries e JOIN ledger_accounts a ON a.id = e.account_id
           WHERE e.tx_id = NEW.id AND e.direction = 'credit' AND a.code = cr
             AND a.network = ch.network AND a.asset = ch.token AND e.amount = NEW.amount) THEN
        RAISE EXCEPTION 'ledger % % must be exactly debit % / credit % for %', NEW.kind, NEW.id, dr, cr, NEW.amount
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_channel_shape';
    END IF;
    IF NEW.intent_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM payment_intents
        WHERE id = NEW.intent_id AND agent_id = ch.agent_id AND scheme = 'batch-settlement'
          AND network = ch.network AND asset = ch.token AND pay_to = ch.receiver) THEN
        RAISE EXCEPTION 'ledger % %: intent % is not a batch-settlement payment on channel 0x%',
            NEW.kind, NEW.id, NEW.intent_id, encode(ch.id, 'hex')
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_channel_shape';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER ledger_channel_shape
    AFTER INSERT ON ledger_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.channel_id IS NOT NULL)
    EXECUTE FUNCTION ledger_check_channel();

-- I13 (see the header).
-- +goose StatementBegin
CREATE FUNCTION channels_assert_consistent(p_id bytea) RETURNS void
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

-- +goose StatementBegin
CREATE FUNCTION channels_check_consistent() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'channels' THEN
        PERFORM channels_assert_consistent(NEW.id);
    ELSE
        PERFORM channels_assert_consistent(NEW.channel_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER channels_ledger_consistent
    AFTER UPDATE OF deposit_reserved, deposit_voided, refunded, signed_ceiling, claimed ON channels
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION channels_check_consistent();
CREATE CONSTRAINT TRIGGER ledger_channels_consistent
    AFTER INSERT ON ledger_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.channel_id IS NOT NULL)
    EXECUTE FUNCTION channels_check_consistent();

-- I12 per budget slice: what a channel holds in a period is claimed or
-- released at most once.
-- +goose StatementBegin
CREATE FUNCTION channel_period_check() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (SELECT coalesce(sum(CASE kind WHEN 'channel_hold' THEN amount ELSE -amount END), 0)
        FROM ledger_transactions
        WHERE channel_id = NEW.channel_id AND period_start = NEW.period_start
          AND kind IN ('channel_hold', 'channel_claim', 'channel_release')) < 0 THEN
        RAISE EXCEPTION 'channel 0x% period %: claims and releases exceed holds', encode(NEW.channel_id, 'hex'), NEW.period_start
            USING ERRCODE = 'check_violation', CONSTRAINT = 'channel_period_nonneg';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER channel_period_nonneg
    AFTER INSERT ON ledger_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.kind IN ('channel_hold', 'channel_claim', 'channel_release'))
    EXECUTE FUNCTION channel_period_check();

-- The budget projection of the channel kinds, and the policy backstop of
-- every channel_hold (I2): batch_settlement enabled, the receiver pinned for
-- the channel's origin, daily_max and the origin's daily_max; with an
-- intent, the intent authorized under the active policy, per_payment_max
-- and the mandate threshold on the intent amount, and the increment within
-- the intent amount.
-- +goose StatementBegin
CREATE FUNCTION budgets_project_channel() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    ch          record;
    i           record;
    pol_version integer;
    pol_rules   jsonb;
    o           jsonb;
    used        numeric;
BEGIN
    SELECT agent_id, origin, receiver INTO ch FROM channels WHERE id = NEW.channel_id;
    IF NEW.kind = 'channel_hold' THEN
        SELECT p.version, p.rules INTO pol_version, pol_rules FROM policies p WHERE p.agent_id = ch.agent_id AND p.active;
        IF pol_rules IS NULL OR NOT coalesce((pol_rules -> 'batch_settlement' ->> 'enabled')::boolean, false) THEN
            RAISE EXCEPTION 'channel_hold %: batch_settlement is not enabled by the active policy', NEW.id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
        END IF;
        SELECT e INTO o FROM jsonb_array_elements(pol_rules -> 'origins') e WHERE e ->> 'origin' = ch.origin;
        IF o IS NULL OR NOT ((o -> 'pay_to') ? ('0x' || encode(ch.receiver, 'hex'))) THEN
            RAISE EXCEPTION 'channel_hold %: receiver 0x% is not pinned for % in policy v%',
                NEW.id, encode(ch.receiver, 'hex'), ch.origin, pol_version
                USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
        END IF;
        IF NEW.intent_id IS NOT NULL THEN
            SELECT amount, state, policy_version INTO i FROM payment_intents WHERE id = NEW.intent_id;
            IF i.state <> 'authorized' THEN
                RAISE EXCEPTION 'channel_hold % for intent % in state %', NEW.id, NEW.intent_id, i.state
                    USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_projection';
            END IF;
            IF i.policy_version IS DISTINCT FROM pol_version THEN
                RAISE EXCEPTION 'channel_hold for intent % under policy v%, but the active policy is v%',
                    NEW.intent_id, i.policy_version, pol_version
                    USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
            END IF;
            IF i.amount > (pol_rules ->> 'per_payment_max')::numeric OR NEW.amount > i.amount THEN
                RAISE EXCEPTION 'channel_hold for intent %: amount % / increment % above per_payment_max or the request',
                    NEW.intent_id, i.amount, NEW.amount
                    USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
            END IF;
            -- All the intent's holds (every attempt, this one included) stay
            -- within the request amount: a corrective 402 cannot get a second
            -- increment for the same request.
            IF (SELECT sum(amount) FROM ledger_transactions
                WHERE intent_id = NEW.intent_id AND kind = 'channel_hold') > i.amount THEN
                RAISE EXCEPTION 'channel_hold for intent %: the holds of its vouchers exceed the request amount %',
                    NEW.intent_id, i.amount
                    USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
            END IF;
            IF pol_rules ->> 'mandate_threshold' IS NOT NULL AND i.amount > (pol_rules ->> 'mandate_threshold')::numeric
               AND NOT EXISTS (
                   SELECT 1 FROM mandates
                   WHERE intent_id = NEW.intent_id AND status = 'approved' AND consumed_at IS NOT NULL
                     AND max_amount >= i.amount) THEN
                RAISE EXCEPTION 'channel_hold for intent %: % is above mandate_threshold and no approved mandate was used',
                    NEW.intent_id, i.amount
                    USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
            END IF;
        END IF;
        UPDATE budgets SET held = held + NEW.amount, updated_at = now()
        WHERE agent_id = ch.agent_id AND period_start = NEW.period_start
        RETURNING spent + held INTO used;
    ELSIF NEW.kind = 'channel_claim' THEN
        UPDATE budgets SET held = held - NEW.amount, spent = spent + NEW.amount, updated_at = now()
        WHERE agent_id = ch.agent_id AND period_start = NEW.period_start;
    ELSE
        UPDATE budgets SET held = held - NEW.amount, updated_at = now()
        WHERE agent_id = ch.agent_id AND period_start = NEW.period_start;
    END IF;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'ledger % %: no budget for agent % on %', NEW.kind, NEW.id, ch.agent_id, NEW.period_start
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_projection';
    END IF;
    IF NEW.kind = 'channel_hold' AND used > (pol_rules ->> 'daily_max')::numeric THEN
        RAISE EXCEPTION 'channel_hold %: spent + held % is above daily_max', NEW.id, used
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
    END IF;

    IF NEW.kind = 'channel_hold' THEN
        UPDATE counterparty_usage SET held = held + NEW.amount, updated_at = now()
        WHERE agent_id = ch.agent_id AND period_start = NEW.period_start AND origin = ch.origin
        RETURNING spent + held INTO used;
    ELSIF NEW.kind = 'channel_claim' THEN
        UPDATE counterparty_usage SET held = held - NEW.amount, spent = spent + NEW.amount, updated_at = now()
        WHERE agent_id = ch.agent_id AND period_start = NEW.period_start AND origin = ch.origin;
    ELSE
        UPDATE counterparty_usage SET held = held - NEW.amount, updated_at = now()
        WHERE agent_id = ch.agent_id AND period_start = NEW.period_start AND origin = ch.origin;
    END IF;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'ledger % %: no counterparty usage for agent % on % at %',
            NEW.kind, NEW.id, ch.agent_id, NEW.period_start, ch.origin
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_projection';
    END IF;
    IF NEW.kind = 'channel_hold' AND o ->> 'daily_max' IS NOT NULL AND used > (o ->> 'daily_max')::numeric THEN
        RAISE EXCEPTION 'channel_hold %: spent + held % at % is above its daily_max', NEW.id, used, ch.origin
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_transactions_budgets_channel
    AFTER INSERT ON ledger_transactions
    FOR EACH ROW WHEN (NEW.kind IN ('channel_hold', 'channel_claim', 'channel_release'))
    EXECUTE FUNCTION budgets_project_channel();

-- The escrow limit: what the agent has in its open channels on the
-- deposit's (network, token), counted from the counters at COMMIT, is
-- within batch_settlement.escrow_max of the active policy.
-- +goose StatementBegin
CREATE FUNCTION channel_escrow_check() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    ch        record;
    pol_rules jsonb;
    open_sum  numeric;
BEGIN
    SELECT agent_id, network, token INTO ch FROM channels WHERE id = NEW.channel_id;
    SELECT p.rules INTO pol_rules FROM policies p WHERE p.agent_id = ch.agent_id AND p.active;
    IF pol_rules IS NULL OR pol_rules -> 'batch_settlement' ->> 'escrow_max' IS NULL THEN
        RAISE EXCEPTION 'deposit %: the active policy sets no batch_settlement.escrow_max', NEW.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
    END IF;
    SELECT coalesce(sum(deposit_reserved - deposit_voided - refunded - claimed), 0) INTO open_sum
    FROM channels WHERE agent_id = ch.agent_id AND network = ch.network AND token = ch.token;
    IF open_sum > (pol_rules -> 'batch_settlement' ->> 'escrow_max')::numeric THEN
        RAISE EXCEPTION 'deposit %: open escrow % is above batch_settlement.escrow_max', NEW.id, open_sum
            USING ERRCODE = 'check_violation', CONSTRAINT = 'budgets_policy';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER channel_escrow_limit
    AFTER INSERT ON ledger_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.kind = 'deposit')
    EXECUTE FUNCTION channel_escrow_check();

ALTER TABLE recon_discrepancies
    DROP CONSTRAINT recon_discrepancies_kind_check,
    ADD CONSTRAINT recon_discrepancies_kind_check CHECK (kind IN (
        'onchain_no_intent', 'posted_not_onchain', 'stuck_submitted',
        'amount_mismatch', 'wallet_balance_drift', 'unrecorded_inflow',
        'channel_overclaim', 'channel_balance_drift', 'channel_unknown_deposit', 'channel_overcharge')) NOT VALID;

-- +goose Down
ALTER TABLE recon_discrepancies
    DROP CONSTRAINT recon_discrepancies_kind_check,
    ADD CONSTRAINT recon_discrepancies_kind_check CHECK (kind IN (
        'onchain_no_intent', 'posted_not_onchain', 'stuck_submitted',
        'amount_mismatch', 'wallet_balance_drift', 'unrecorded_inflow'));
DROP TRIGGER channel_escrow_limit ON ledger_transactions;
DROP FUNCTION channel_escrow_check();
DROP TRIGGER ledger_transactions_budgets_channel ON ledger_transactions;
DROP FUNCTION budgets_project_channel();
DROP TRIGGER channel_period_nonneg ON ledger_transactions;
DROP FUNCTION channel_period_check();
DROP TRIGGER ledger_channels_consistent ON ledger_transactions;
DROP TRIGGER channels_ledger_consistent ON channels;
DROP FUNCTION channels_check_consistent();
DROP FUNCTION channels_assert_consistent(bytea);
DROP TRIGGER ledger_channel_shape ON ledger_transactions;
DROP FUNCTION ledger_check_channel();
DROP INDEX ledger_transactions_channel_hold_intent_idx;
DROP INDEX ledger_transactions_channel_idx;
ALTER TABLE ledger_transactions
    DROP CONSTRAINT ledger_transactions_channel_period,
    DROP CONSTRAINT ledger_transactions_channel_kind,
    DROP CONSTRAINT ledger_transactions_intent_kind,
    DROP CONSTRAINT ledger_transactions_kind_check,
    DROP COLUMN amount,
    DROP COLUMN period_start,
    DROP COLUMN channel_id,
    ADD CONSTRAINT ledger_transactions_kind_check CHECK (kind IN ('fund', 'hold', 'post', 'void', 'adjust')),
    ADD CONSTRAINT ledger_transactions_intent_kind CHECK ((kind IN ('hold', 'post', 'void')) = (intent_id IS NOT NULL));
DROP TABLE channel_events;
DROP TABLE intent_payloads;
DROP TABLE channel_vouchers;
DROP FUNCTION channel_vouchers_guard();
DROP TRIGGER authorizations_nonce_not_deposit ON authorizations;
DROP FUNCTION authorizations_nonce_not_deposit();
DROP TABLE channel_deposits;
DROP FUNCTION channel_deposits_guard();
DROP TABLE channels;
DROP FUNCTION channels_guard();
ALTER TABLE ledger_accounts
    DROP CONSTRAINT ledger_accounts_code_check,
    ADD CONSTRAINT ledger_accounts_code_check CHECK (code ~ '^[a-z]+:.+$');
