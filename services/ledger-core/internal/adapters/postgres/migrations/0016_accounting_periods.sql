-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Accounting periods per ledger: open -> soft_closed -> hard_closed.
--
-- A period covers [starts_at, ends_at). The periods of a ledger are contiguous
-- by construction: the first one may start anywhere, every next one starts
-- exactly where the last one ends, and none is ever deleted or resized. So
-- they can neither overlap nor leave gaps. Dates outside every period (before
-- the first, after the last, or in a ledger without periods) are not governed:
-- entries there behave as before this migration.
--
-- Entries are judged by effective_at, when they are written (INSERT, draft or
-- posted) and when a draft is posted:
--   open         anything;
--   soft_closed  only an adjustment of that same period (adjusts_period_id);
--   hard_closed  nothing — the entry is rejected (transaction_period_closed).
-- A later correction of a closed period is an adjustment posted in an open
-- period with adjusts_period_id naming the period it corrects. The referenced
-- period must belong to the same ledger, must be closed, and must not start
-- after the adjustment's effective_at.
--
-- The application checks the same rules first (domain.CheckPeriod) to answer
-- with a typed error; the triggers below are what holds for every writer,
-- direct SQL included. Closing a period takes its row FOR UPDATE and every
-- entry dated in it takes the row FOR SHARE, so a close waits for the entries
-- in flight and no entry lands after the close commits.

CREATE TABLE accounting_periods (
    id         UUID PRIMARY KEY,
    tenant_id  UUID NOT NULL,
    ledger_id  UUID NOT NULL REFERENCES ledgers (id),
    name       TEXT NOT NULL CHECK (name <> ''),
    starts_at  TIMESTAMPTZ NOT NULL,
    ends_at    TIMESTAMPTZ NOT NULL,
    status     TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'soft_closed', 'hard_closed')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT accounting_periods_range CHECK (starts_at < ends_at),
    CONSTRAINT accounting_periods_ledger_start_key UNIQUE (ledger_id, starts_at),
    CONSTRAINT accounting_periods_ledger_id_key UNIQUE (ledger_id, id)
);

COMMENT ON TABLE accounting_periods IS 'Contiguous accounting periods of a ledger, [starts_at, ends_at). Status only moves forward: open -> soft_closed -> hard_closed.';

ALTER TABLE accounting_periods ENABLE ROW LEVEL SECURITY;
ALTER TABLE accounting_periods FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON accounting_periods
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- A new period must start where the ledger's last period ends. The per-ledger
-- advisory lock serialises concurrent creations, so two of them cannot both
-- read the same last period and overlap.
-- +goose StatementBegin
CREATE FUNCTION accounting_periods_contiguous() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
DECLARE
    v_last_end timestamptz;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('ledgercore.periods:' || NEW.ledger_id::text, 0));
    SELECT max(ends_at) INTO v_last_end FROM accounting_periods WHERE ledger_id = NEW.ledger_id;
    IF v_last_end IS NOT NULL AND NEW.starts_at <> v_last_end THEN
        RAISE EXCEPTION 'accounting periods of a ledger are contiguous: the next one must start at %', v_last_end
            USING ERRCODE = 'check_violation', CONSTRAINT = 'accounting_periods_contiguous';
    END IF;
    IF NEW.status <> 'open' THEN
        RAISE EXCEPTION 'an accounting period is created open'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'accounting_periods_created_open';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER accounting_periods_contiguous
    BEFORE INSERT ON accounting_periods
    FOR EACH ROW EXECUTE FUNCTION accounting_periods_contiguous();

-- Only status (and updated_at with it) may change, and only forward. A period
-- is never deleted, except by the sanctioned tenant purge (maintenance hatch).
-- +goose StatementBegin
CREATE FUNCTION accounting_periods_guard() RETURNS trigger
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
        RAISE EXCEPTION 'accounting periods cannot be deleted';
    END IF;

    IF NEW.id         IS DISTINCT FROM OLD.id
       OR NEW.tenant_id  IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id  IS DISTINCT FROM OLD.ledger_id
       OR NEW.name       IS DISTINCT FROM OLD.name
       OR NEW.starts_at  IS DISTINCT FROM OLD.starts_at
       OR NEW.ends_at    IS DISTINCT FROM OLD.ends_at
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'accounting periods: only status may change';
    END IF;

    IF array_position(ARRAY['open', 'soft_closed', 'hard_closed'], NEW.status)
       < array_position(ARRAY['open', 'soft_closed', 'hard_closed'], OLD.status) THEN
        RAISE EXCEPTION 'accounting period % cannot go back from % to %', OLD.id, OLD.status, NEW.status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'accounting_periods_forward_only';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER accounting_periods_guard
    BEFORE UPDATE OR DELETE ON accounting_periods
    FOR EACH ROW EXECUTE FUNCTION accounting_periods_guard();

-- ---- adjustments ------------------------------------------------------------

ALTER TABLE transactions
    ADD COLUMN adjusts_period_id UUID,
    ADD CONSTRAINT transactions_adjusts_period_fkey
        FOREIGN KEY (ledger_id, adjusts_period_id) REFERENCES accounting_periods (ledger_id, id);

COMMENT ON COLUMN transactions.adjusts_period_id IS 'Set on an adjustment: the closed period of the same ledger it corrects. Immutable; covered by entry_hash.';

CREATE INDEX transactions_adjusts_period_idx ON transactions (adjusts_period_id) WHERE adjusts_period_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION transactions_period_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
DECLARE
    v_period  accounting_periods%ROWTYPE;
    v_adjusts accounting_periods%ROWTYPE;
BEGIN
    IF NEW.adjusts_period_id IS NOT NULL THEN
        SELECT * INTO v_adjusts FROM accounting_periods
        WHERE id = NEW.adjusts_period_id AND ledger_id = NEW.ledger_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'adjusted period % does not exist in ledger %', NEW.adjusts_period_id, NEW.ledger_id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transaction_adjustment_reference';
        END IF;
        IF v_adjusts.status = 'open' THEN
            RAISE EXCEPTION 'adjusted period % is open: post a regular entry instead', v_adjusts.id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transaction_adjustment_reference';
        END IF;
        IF NEW.effective_at < v_adjusts.starts_at THEN
            RAISE EXCEPTION 'an adjustment cannot be dated before the period % it adjusts', v_adjusts.id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transaction_adjustment_reference';
        END IF;
    END IF;

    SELECT * INTO v_period FROM accounting_periods
    WHERE ledger_id = NEW.ledger_id AND starts_at <= NEW.effective_at AND NEW.effective_at < ends_at
    FOR SHARE;
    IF NOT FOUND OR v_period.status = 'open' THEN
        RETURN NEW;
    END IF;
    IF v_period.status = 'soft_closed' AND NEW.adjusts_period_id = v_period.id THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'accounting period % (%) is %: effective_at % is closed', v_period.id, v_period.name, v_period.status, NEW.effective_at
        USING ERRCODE = 'check_violation', CONSTRAINT = 'transaction_period_closed';
END;
$$;
-- +goose StatementEnd

-- Written entries are judged on INSERT, a draft again when it is posted. The
-- chain link (0014) and posted -> reversed do not change effective_at, so they
-- are not re-judged: an entry of a closed period can still be reversed, by a
-- new entry dated in an open period.
CREATE TRIGGER transactions_period_guard
    BEFORE INSERT ON transactions
    FOR EACH ROW EXECUTE FUNCTION transactions_period_guard();
CREATE TRIGGER transactions_period_guard_on_post
    BEFORE UPDATE OF status ON transactions
    FOR EACH ROW
    WHEN (OLD.status = 'draft' AND NEW.status = 'posted')
    EXECUTE FUNCTION transactions_period_guard();

-- adjusts_period_id joins the immutable columns. The rest of the body is
-- 0014's.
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

    IF OLD.status = 'posted' AND NEW.status = 'reversed'
       AND OLD.reversed_by_id IS NULL AND NEW.reversed_by_id IS NOT NULL
       AND NEW.posted_at IS NOT DISTINCT FROM OLD.posted_at THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'invalid transaction transition % -> % (allowed: draft->posted, posted->reversed)',
        OLD.status, NEW.status;
END;
$$;
-- +goose StatementEnd

-- The hash covers the adjustment reference. An adjustment serializes as format
-- v2: v1 plus an "adjusts_period=<uuid>" line right after "reverses=", under
-- the version line "ledgercore.entry.v2". Every other entry stays v1, byte for
-- byte as in 0014, so no existing entry_hash changes (docs/ledger-hash-chain.md).
-- The period an entry falls in is not hashed: it is derived from effective_at,
-- which is.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION entry_canonical(p_tx uuid, p_journal_number bigint, p_prev_hash bytea) RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    SELECT CASE WHEN t.adjusts_period_id IS NULL THEN 'ledgercore.entry.v1' ELSE 'ledgercore.entry.v2' END || E'\n'
        || 'id=' || t.id || E'\n'
        || 'ledger=' || t.ledger_id || E'\n'
        || 'journal_number=' || p_journal_number || E'\n'
        || 'prev_hash=' || encode(p_prev_hash, 'hex') || E'\n'
        || 'effective_at=' || to_char(t.effective_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') || E'\n'
        || 'reverses=' || COALESCE(t.reverses_id::text, '') || E'\n'
        || COALESCE('adjusts_period=' || t.adjusts_period_id || E'\n', '')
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
    'Canonical serialization (v1; v2 for adjustments) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

-- The tenant purge learns the new table: periods go after the transactions
-- that reference them and before the ledgers they belong to. The rest of the
-- body is 0007's; CREATE OR REPLACE keeps the ledgercore_maint ownership.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION purge_expired_sandbox_tenant(p_tenant uuid) RETURNS bigint
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_temp AS $$
DECLARE
    v_live    integer;
    v_deleted bigint := 0;
    v_n       bigint;
BEGIN
    IF p_tenant IS NULL THEN
        RAISE EXCEPTION 'purge_expired_sandbox_tenant: tenant id is required';
    END IF;

    -- RLS context pinned to the target tenant (0007).
    PERFORM set_config('app.tenant_id', p_tenant::text, true);

    SELECT count(*) INTO v_live FROM ledger.ledgers WHERE tenant_id = p_tenant AND environment = 'live';
    IF v_live > 0 THEN
        RAISE EXCEPTION 'refusing to purge tenant %: it owns % live ledger(s)', p_tenant, v_live;
    END IF;

    PERFORM set_config('ledger.allow_maintenance', '1', true);

    DELETE FROM ledger.postings           WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.idempotency_keys   WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.holds              WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.account_balances   WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.transactions       WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.accounting_periods WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.accounts           WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.ledgers            WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.outbox             WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;

    RETURN v_deleted;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Restores 0007's purge and 0014's guard and canonical form. Refused while an
-- adjustment exists: its entry_hash covers adjusts_period_id, so dropping the
-- column would break the chain.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM transactions WHERE adjusts_period_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back 0016: adjustments exist and their entry_hash covers adjusts_period_id';
    END IF;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION purge_expired_sandbox_tenant(p_tenant uuid) RETURNS bigint
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_temp AS $$
DECLARE
    v_live    integer;
    v_deleted bigint := 0;
    v_n       bigint;
BEGIN
    IF p_tenant IS NULL THEN
        RAISE EXCEPTION 'purge_expired_sandbox_tenant: tenant id is required';
    END IF;

    PERFORM set_config('app.tenant_id', p_tenant::text, true);

    SELECT count(*) INTO v_live FROM ledger.ledgers WHERE tenant_id = p_tenant AND environment = 'live';
    IF v_live > 0 THEN
        RAISE EXCEPTION 'refusing to purge tenant %: it owns % live ledger(s)', p_tenant, v_live;
    END IF;

    PERFORM set_config('ledger.allow_maintenance', '1', true);

    DELETE FROM ledger.postings         WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.idempotency_keys WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.holds            WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.account_balances WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.transactions     WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.accounts         WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.ledgers          WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.outbox           WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;

    RETURN v_deleted;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION entry_canonical(p_tx uuid, p_journal_number bigint, p_prev_hash bytea) RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    SELECT 'ledgercore.entry.v1' || E'\n'
        || 'id=' || t.id || E'\n'
        || 'ledger=' || t.ledger_id || E'\n'
        || 'journal_number=' || p_journal_number || E'\n'
        || 'prev_hash=' || encode(p_prev_hash, 'hex') || E'\n'
        || 'effective_at=' || to_char(t.effective_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') || E'\n'
        || 'reverses=' || COALESCE(t.reverses_id::text, '') || E'\n'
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

    IF NEW.id              IS DISTINCT FROM OLD.id
       OR NEW.tenant_id       IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id       IS DISTINCT FROM OLD.ledger_id
       OR NEW.reference       IS DISTINCT FROM OLD.reference
       OR NEW.description     IS DISTINCT FROM OLD.description
       OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key
       OR NEW.effective_at    IS DISTINCT FROM OLD.effective_at
       OR NEW.reverses_id     IS DISTINCT FROM OLD.reverses_id
       OR NEW.metadata        IS DISTINCT FROM OLD.metadata
       OR NEW.created_at      IS DISTINCT FROM OLD.created_at THEN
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

    IF OLD.status = 'posted' AND NEW.status = 'reversed'
       AND OLD.reversed_by_id IS NULL AND NEW.reversed_by_id IS NOT NULL
       AND NEW.posted_at IS NOT DISTINCT FROM OLD.posted_at THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'invalid transaction transition % -> % (allowed: draft->posted, posted->reversed)',
        OLD.status, NEW.status;
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION entry_canonical(uuid, bigint, bytea) IS
    'Canonical serialization (v1) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

DROP TRIGGER IF EXISTS transactions_period_guard_on_post ON transactions;
DROP TRIGGER IF EXISTS transactions_period_guard ON transactions;
DROP FUNCTION IF EXISTS transactions_period_guard();
ALTER TABLE transactions
    DROP CONSTRAINT IF EXISTS transactions_adjusts_period_fkey,
    DROP COLUMN IF EXISTS adjusts_period_id;
DROP TABLE IF EXISTS accounting_periods;
DROP FUNCTION IF EXISTS accounting_periods_guard();
DROP FUNCTION IF EXISTS accounting_periods_contiguous();

