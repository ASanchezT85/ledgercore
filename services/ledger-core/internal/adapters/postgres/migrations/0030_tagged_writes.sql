-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Staged movements, step 2 (ADR-019, roadmap 6.36): the writes that name a
-- movement.
--
--   transactions.movement_id / movement_stage
--   holds.movement_id / movement_stage
--                 the movement a write belongs to and the stage it was written
--                 in. Immutable. On a transaction they are covered by entry_hash
--                 (canonical form v6). The movement is in the write's own
--                 ledger (composite foreign key to movements (id, ledger_id)).
--   postings      a posting on a transit account needs a transaction that names a
--                 movement (movement_required), whoever wrote it: the balance of
--                 each transit account is then the sum of the transits of its
--                 movements (ADR-019 §3).
--
-- The stage values are the ones a write can carry in this step. `correct`
-- (step 3) widens the check in its own migration.

ALTER TABLE transactions
    ADD COLUMN movement_id    UUID,
    ADD COLUMN movement_stage TEXT;

ALTER TABLE transactions
    ADD CONSTRAINT transactions_movement_fkey
        FOREIGN KEY (movement_id, ledger_id) REFERENCES movements (id, ledger_id),
    ADD CONSTRAINT transactions_movement_stage_check
        CHECK ((movement_id IS NULL) = (movement_stage IS NULL)
               AND (movement_stage IS NULL OR movement_stage IN ('authorize', 'capture', 'dispatch', 'complete', 'fail'))),
    -- A movement accounts for money that moved: only posted entries carry it.
    ADD CONSTRAINT transactions_movement_not_draft
        CHECK (movement_id IS NULL OR status <> 'draft');

COMMENT ON COLUMN transactions.movement_id IS 'ADR-019: the movement this transaction belongs to. Immutable; covered by entry_hash (v6).';
COMMENT ON COLUMN transactions.movement_stage IS 'ADR-019: the stage the transaction was written in (authorize, capture, dispatch, complete, fail). Immutable; covered by entry_hash (v6).';

-- Not unique: a movement has a handful of transactions; this is how its transit
-- and its figures are read.
CREATE INDEX transactions_movement_idx ON transactions (movement_id) WHERE movement_id IS NOT NULL;

ALTER TABLE holds
    ADD COLUMN movement_id    UUID,
    ADD COLUMN movement_stage TEXT;

ALTER TABLE holds
    ADD CONSTRAINT holds_movement_fkey
        FOREIGN KEY (movement_id, ledger_id) REFERENCES movements (id, ledger_id),
    ADD CONSTRAINT holds_movement_stage_check
        CHECK ((movement_id IS NULL) = (movement_stage IS NULL)
               AND (movement_stage IS NULL OR movement_stage IN ('authorize', 'capture', 'dispatch', 'complete', 'fail')));

COMMENT ON COLUMN holds.movement_id IS 'ADR-019: the movement this hold belongs to. Immutable.';
COMMENT ON COLUMN holds.movement_stage IS 'ADR-019: the stage the hold was created in. Immutable.';

-- Close releases the active holds of a movement (step 3); the index finds them.
CREATE INDEX holds_movement_idx ON holds (movement_id) WHERE movement_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION holds_movement_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'holds.movement_id and movement_stage are set at creation and never changed';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER holds_movement_immutable
    BEFORE UPDATE OF movement_id, movement_stage ON holds
    FOR EACH ROW WHEN (NEW.movement_id IS DISTINCT FROM OLD.movement_id
                       OR NEW.movement_stage IS DISTINCT FROM OLD.movement_stage)
    EXECUTE FUNCTION holds_movement_guard();

-- A posting on a transit account belongs to a movement. BEFORE INSERT on the
-- posting: the transaction row is written first, so its movement_id is there to
-- read. Every path that writes postings (raw transactions, posting groups and
-- rules, reversals, ledger transfers, adjustments) goes through it.
-- +goose StatementBegin
CREATE FUNCTION postings_transit_movement_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM accounts a, transactions t
        WHERE a.id = NEW.account_id AND a.transit
          AND t.id = NEW.transaction_id AND t.movement_id IS NULL
    ) THEN
        RAISE EXCEPTION 'a posting on transit account % needs a transaction that names a movement', NEW.account_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'movement_required';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER postings_transit_movement
    BEFORE INSERT ON postings
    FOR EACH ROW EXECUTE FUNCTION postings_transit_movement_guard();

-- 0022's body plus movement_id and movement_stage among the immutable columns.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION transactions_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        RETURN NEW;
    END IF;

    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ledger transactions are append-only (DELETE forbidden)';
    END IF;

    IF NEW.id                IS DISTINCT FROM OLD.id
       OR NEW.tenant_id         IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id         IS DISTINCT FROM OLD.ledger_id
       OR NEW.reference         IS DISTINCT FROM OLD.reference
       OR NEW.description       IS DISTINCT FROM OLD.description
       OR NEW.idempotency_key   IS DISTINCT FROM OLD.idempotency_key
       OR NEW.effective_at      IS DISTINCT FROM OLD.effective_at
       OR NEW.reverses_id       IS DISTINCT FROM OLD.reverses_id
       OR NEW.adjusts_period_id IS DISTINCT FROM OLD.adjusts_period_id
       OR NEW.posting_group_id  IS DISTINCT FROM OLD.posting_group_id
       OR NEW.posting_rule_id   IS DISTINCT FROM OLD.posting_rule_id
       OR NEW.transfer_id       IS DISTINCT FROM OLD.transfer_id
       OR NEW.movement_id       IS DISTINCT FROM OLD.movement_id
       OR NEW.movement_stage    IS DISTINCT FROM OLD.movement_stage
       OR NEW.metadata          IS DISTINCT FROM OLD.metadata
       OR NEW.created_at        IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'ledger transactions: only status, posted_at and reversed_by_id may change';
    END IF;

    IF NEW.journal_number IS DISTINCT FROM OLD.journal_number
       OR NEW.prev_hash   IS DISTINCT FROM OLD.prev_hash
       OR NEW.entry_hash  IS DISTINCT FROM OLD.entry_hash THEN
        IF OLD.journal_number IS NULL AND OLD.prev_hash IS NULL AND OLD.entry_hash IS NULL
           AND NEW.status IN ('posted', 'reversed')
           AND NEW.status         IS NOT DISTINCT FROM OLD.status
           AND NEW.posted_at      IS NOT DISTINCT FROM OLD.posted_at
           AND NEW.reversed_by_id IS NOT DISTINCT FROM OLD.reversed_by_id THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'ledger transactions: the journal chain is set once, when the entry is posted, and never changes';
    END IF;

    IF OLD.status = 'draft' AND NEW.status = 'posted'
       AND OLD.posted_at IS NULL AND NEW.posted_at IS NOT NULL
       AND NEW.reversed_by_id IS NOT DISTINCT FROM OLD.reversed_by_id THEN
        RETURN NEW;
    END IF;

    IF OLD.status = 'draft' AND NEW.status = 'discarded'
       AND NEW.posted_at IS NULL AND NEW.reversed_by_id IS NULL THEN
        RETURN NEW;
    END IF;

    IF OLD.status = 'posted' AND NEW.status = 'reversed'
       AND OLD.reversed_by_id IS NULL AND NEW.reversed_by_id IS NOT NULL
       AND NEW.posted_at IS NOT DISTINCT FROM OLD.posted_at THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'invalid transaction transition % -> % (allowed: draft->posted, draft->discarded, posted->reversed)',
        OLD.status, NEW.status;
END;
$$;
-- +goose StatementEnd

-- The hash covers the movement. An entry written under a movement serializes as
-- format v6: the v5 rules (adjusts_period, posting_group, posting_rule and
-- transfer lines only when set) plus "movement=<uuid>" and
-- "movement_stage=<stage>" right after, under "ledgercore.entry.v6". Every
-- other entry keeps its bytes (docs/ledger-hash-chain.md).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION entry_canonical(p_tx uuid, p_journal_number bigint, p_prev_hash bytea) RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    SELECT CASE WHEN t.movement_id IS NOT NULL THEN 'ledgercore.entry.v6'
                WHEN t.transfer_id IS NOT NULL THEN 'ledgercore.entry.v5'
                WHEN t.posting_rule_id IS NOT NULL THEN 'ledgercore.entry.v4'
                WHEN t.posting_group_id IS NOT NULL THEN 'ledgercore.entry.v3'
                WHEN t.adjusts_period_id IS NOT NULL THEN 'ledgercore.entry.v2'
                ELSE 'ledgercore.entry.v1' END || E'\n'
        || 'id=' || t.id || E'\n'
        || 'ledger=' || t.ledger_id || E'\n'
        || 'journal_number=' || p_journal_number || E'\n'
        || 'prev_hash=' || encode(p_prev_hash, 'hex') || E'\n'
        || 'effective_at=' || to_char(t.effective_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') || E'\n'
        || 'reverses=' || COALESCE(t.reverses_id::text, '') || E'\n'
        || COALESCE('adjusts_period=' || t.adjusts_period_id || E'\n', '')
        || COALESCE('posting_group=' || t.posting_group_id || E'\n', '')
        || COALESCE('posting_rule=' || t.posting_rule_id || E'\n', '')
        || COALESCE('transfer=' || t.transfer_id || E'\n', '')
        || COALESCE('movement=' || t.movement_id || E'\n' || 'movement_stage=' || t.movement_stage || E'\n', '')
        || 'reference=' || encode(convert_to(t.reference, 'UTF8'), 'hex') || E'\n'
        || 'description=' || encode(convert_to(t.description, 'UTF8'), 'hex') || E'\n'
        || COALESCE((
            SELECT string_agg(l.line, '' ORDER BY l.line COLLATE "C")
            FROM (
                SELECT 'posting=' || p.account_id || '|' || p.asset || '|' || p.direction || '|' || p.amount || E'\n' AS line
                FROM postings p WHERE p.transaction_id = t.id
            ) l), '')
        || COALESCE((
            SELECT string_agg(l.line, '' ORDER BY l.line COLLATE "C")
            FROM (
                SELECT 'meta=' || encode(convert_to(m.key, 'UTF8'), 'hex') || '|'
                    || encode(convert_to(m.value, 'UTF8'), 'hex') || E'\n' AS line
                FROM jsonb_each_text(t.metadata) m
            ) l), '')
    FROM transactions t
    WHERE t.id = p_tx;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION entry_canonical(uuid, bigint, bytea) IS
    'Canonical serialization (v1; v2 adjustments; v3 posting group members; v4 entries booked from a posting rule; v5 sides of a ledger transfer; v6 entries written under a movement) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

-- +goose Down
-- Refused while a tagged entry exists: its entry_hash covers movement_id.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM transactions WHERE movement_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back 0030: entries written under a movement exist and their entry_hash covers movement_id';
    END IF;
END;
$$;
-- +goose StatementEnd

-- 0022's canonical form and guard.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION entry_canonical(p_tx uuid, p_journal_number bigint, p_prev_hash bytea) RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    SELECT CASE WHEN t.transfer_id IS NOT NULL THEN 'ledgercore.entry.v5'
                WHEN t.posting_rule_id IS NOT NULL THEN 'ledgercore.entry.v4'
                WHEN t.posting_group_id IS NOT NULL THEN 'ledgercore.entry.v3'
                WHEN t.adjusts_period_id IS NOT NULL THEN 'ledgercore.entry.v2'
                ELSE 'ledgercore.entry.v1' END || E'\n'
        || 'id=' || t.id || E'\n'
        || 'ledger=' || t.ledger_id || E'\n'
        || 'journal_number=' || p_journal_number || E'\n'
        || 'prev_hash=' || encode(p_prev_hash, 'hex') || E'\n'
        || 'effective_at=' || to_char(t.effective_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') || E'\n'
        || 'reverses=' || COALESCE(t.reverses_id::text, '') || E'\n'
        || COALESCE('adjusts_period=' || t.adjusts_period_id || E'\n', '')
        || COALESCE('posting_group=' || t.posting_group_id || E'\n', '')
        || COALESCE('posting_rule=' || t.posting_rule_id || E'\n', '')
        || COALESCE('transfer=' || t.transfer_id || E'\n', '')
        || 'reference=' || encode(convert_to(t.reference, 'UTF8'), 'hex') || E'\n'
        || 'description=' || encode(convert_to(t.description, 'UTF8'), 'hex') || E'\n'
        || COALESCE((
            SELECT string_agg(l.line, '' ORDER BY l.line COLLATE "C")
            FROM (
                SELECT 'posting=' || p.account_id || '|' || p.asset || '|' || p.direction || '|' || p.amount || E'\n' AS line
                FROM postings p WHERE p.transaction_id = t.id
            ) l), '')
        || COALESCE((
            SELECT string_agg(l.line, '' ORDER BY l.line COLLATE "C")
            FROM (
                SELECT 'meta=' || encode(convert_to(m.key, 'UTF8'), 'hex') || '|'
                    || encode(convert_to(m.value, 'UTF8'), 'hex') || E'\n' AS line
                FROM jsonb_each_text(t.metadata) m
            ) l), '')
    FROM transactions t
    WHERE t.id = p_tx;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION transactions_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        RETURN NEW;
    END IF;

    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ledger transactions are append-only (DELETE forbidden)';
    END IF;

    IF NEW.id                IS DISTINCT FROM OLD.id
       OR NEW.tenant_id         IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id         IS DISTINCT FROM OLD.ledger_id
       OR NEW.reference         IS DISTINCT FROM OLD.reference
       OR NEW.description       IS DISTINCT FROM OLD.description
       OR NEW.idempotency_key   IS DISTINCT FROM OLD.idempotency_key
       OR NEW.effective_at      IS DISTINCT FROM OLD.effective_at
       OR NEW.reverses_id       IS DISTINCT FROM OLD.reverses_id
       OR NEW.adjusts_period_id IS DISTINCT FROM OLD.adjusts_period_id
       OR NEW.posting_group_id  IS DISTINCT FROM OLD.posting_group_id
       OR NEW.posting_rule_id   IS DISTINCT FROM OLD.posting_rule_id
       OR NEW.transfer_id       IS DISTINCT FROM OLD.transfer_id
       OR NEW.metadata          IS DISTINCT FROM OLD.metadata
       OR NEW.created_at        IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'ledger transactions: only status, posted_at and reversed_by_id may change';
    END IF;

    IF NEW.journal_number IS DISTINCT FROM OLD.journal_number
       OR NEW.prev_hash   IS DISTINCT FROM OLD.prev_hash
       OR NEW.entry_hash  IS DISTINCT FROM OLD.entry_hash THEN
        IF OLD.journal_number IS NULL AND OLD.prev_hash IS NULL AND OLD.entry_hash IS NULL
           AND NEW.status IN ('posted', 'reversed')
           AND NEW.status         IS NOT DISTINCT FROM OLD.status
           AND NEW.posted_at      IS NOT DISTINCT FROM OLD.posted_at
           AND NEW.reversed_by_id IS NOT DISTINCT FROM OLD.reversed_by_id THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'ledger transactions: the journal chain is set once, when the entry is posted, and never changes';
    END IF;

    IF OLD.status = 'draft' AND NEW.status = 'posted'
       AND OLD.posted_at IS NULL AND NEW.posted_at IS NOT NULL
       AND NEW.reversed_by_id IS NOT DISTINCT FROM OLD.reversed_by_id THEN
        RETURN NEW;
    END IF;

    IF OLD.status = 'draft' AND NEW.status = 'discarded'
       AND NEW.posted_at IS NULL AND NEW.reversed_by_id IS NULL THEN
        RETURN NEW;
    END IF;

    IF OLD.status = 'posted' AND NEW.status = 'reversed'
       AND OLD.reversed_by_id IS NULL AND NEW.reversed_by_id IS NOT NULL
       AND NEW.posted_at IS NOT DISTINCT FROM OLD.posted_at THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'invalid transaction transition % -> % (allowed: draft->posted, draft->discarded, posted->reversed)',
        OLD.status, NEW.status;
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION entry_canonical(uuid, bigint, bytea) IS
    'Canonical serialization (v1; v2 adjustments; v3 posting group members; v4 entries booked from a posting rule; v5 sides of a ledger transfer) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

DROP TRIGGER IF EXISTS postings_transit_movement ON postings;
DROP FUNCTION IF EXISTS postings_transit_movement_guard();
DROP TRIGGER IF EXISTS holds_movement_immutable ON holds;
DROP FUNCTION IF EXISTS holds_movement_guard();
DROP INDEX IF EXISTS holds_movement_idx;
ALTER TABLE holds
    DROP CONSTRAINT IF EXISTS holds_movement_stage_check,
    DROP CONSTRAINT IF EXISTS holds_movement_fkey,
    DROP COLUMN IF EXISTS movement_stage,
    DROP COLUMN IF EXISTS movement_id;
DROP INDEX IF EXISTS transactions_movement_idx;
ALTER TABLE transactions
    DROP CONSTRAINT IF EXISTS transactions_movement_not_draft,
    DROP CONSTRAINT IF EXISTS transactions_movement_stage_check,
    DROP CONSTRAINT IF EXISTS transactions_movement_fkey,
    DROP COLUMN IF EXISTS movement_stage,
    DROP COLUMN IF EXISTS movement_id;
