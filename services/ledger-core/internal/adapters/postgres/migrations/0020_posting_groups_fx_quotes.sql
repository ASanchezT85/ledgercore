-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Posting groups and immutable FX quotes (ADR-013).
--
--   fx_quotes       a rate between two assets, per tenant, never edited.
--   posting_groups  N single-asset transactions written in one database
--                   transaction, optionally citing a quote and the
--                   conversion account it prices. Never edited.
--   transactions.posting_group_id
--                   membership, set at insert, immutable, covered by
--                   entry_hash (canonical form v3).
--
-- The database enforces immutability and single-asset members. The rate check
-- (the conversion account's legs agree with the quote) is the application's,
-- in the same database transaction: asset exponents live in Go.

-- Shared guard: rows of fx_quotes and posting_groups are written once. Only the
-- sanctioned purge (ledgercore_maint + ledger.allow_maintenance) removes them.
-- +goose StatementBegin
CREATE FUNCTION immutable_row_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% rows are immutable (% forbidden)', TG_TABLE_NAME, TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TABLE fx_quotes (
    id          UUID PRIMARY KEY,
    tenant_id   UUID NOT NULL,
    base_asset  TEXT NOT NULL CHECK (base_asset ~ '^[A-Z0-9]{1,12}$'),
    quote_asset TEXT NOT NULL CHECK (quote_asset ~ '^[A-Z0-9]{1,12}$'),
    -- 1 unit of base = rate units of quote (major units). Unconstrained
    -- NUMERIC keeps the scale the client sent.
    rate        NUMERIC NOT NULL CHECK (rate > 0 AND scale(rate) <= 18 AND rate < 1e20),
    source      TEXT NOT NULL CHECK (source <> '' AND length(source) <= 64),
    quoted_at   TIMESTAMPTZ NOT NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fx_quotes_distinct_assets CHECK (base_asset <> quote_asset),
    CONSTRAINT fx_quotes_expires_after_quoted CHECK (expires_at > quoted_at)
);

COMMENT ON TABLE fx_quotes IS 'Immutable FX rates (ADR-013): 1 base = rate quote. Cited by posting groups until expires_at.';

ALTER TABLE fx_quotes ENABLE ROW LEVEL SECURITY;
ALTER TABLE fx_quotes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON fx_quotes
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

CREATE TRIGGER fx_quotes_immutable
    BEFORE UPDATE OR DELETE ON fx_quotes
    FOR EACH ROW EXECUTE FUNCTION immutable_row_guard();

CREATE TABLE posting_groups (
    id              UUID PRIMARY KEY,
    tenant_id       UUID NOT NULL,
    ledger_id       UUID NOT NULL REFERENCES ledgers (id),
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    request_hash    BYTEA NOT NULL,
    reference       TEXT NOT NULL DEFAULT '',
    description     TEXT NOT NULL DEFAULT '',
    fx_quote_id     UUID REFERENCES fx_quotes (id),
    fx_account_id   UUID,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT posting_groups_idempotency_key UNIQUE (tenant_id, idempotency_key),
    -- Target of the members' composite foreign key: a member is in its
    -- group's ledger.
    CONSTRAINT posting_groups_id_ledger UNIQUE (id, ledger_id),
    -- The conversion account is an account of the group's ledger.
    CONSTRAINT posting_groups_fx_account_fkey
        FOREIGN KEY (fx_account_id, ledger_id) REFERENCES accounts (id, ledger_id),
    CONSTRAINT posting_groups_fx_complete CHECK ((fx_quote_id IS NULL) = (fx_account_id IS NULL))
);

COMMENT ON TABLE posting_groups IS 'Immutable groups of single-asset transactions written atomically (ADR-013), optionally priced by an FX quote.';

CREATE INDEX posting_groups_fx_quote_idx ON posting_groups (fx_quote_id) WHERE fx_quote_id IS NOT NULL;

ALTER TABLE posting_groups ENABLE ROW LEVEL SECURITY;
ALTER TABLE posting_groups FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON posting_groups
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

CREATE TRIGGER posting_groups_immutable
    BEFORE UPDATE OR DELETE ON posting_groups
    FOR EACH ROW EXECUTE FUNCTION immutable_row_guard();

ALTER TABLE transactions
    ADD COLUMN posting_group_id UUID,
    ADD CONSTRAINT transactions_posting_group_fkey
        FOREIGN KEY (posting_group_id, ledger_id) REFERENCES posting_groups (id, ledger_id);

COMMENT ON COLUMN transactions.posting_group_id IS 'Set on a member of a posting group (ADR-013). Immutable; covered by entry_hash (v3).';

CREATE INDEX transactions_posting_group_idx ON transactions (posting_group_id) WHERE posting_group_id IS NOT NULL;

-- A member of a group holds one asset. A posting's transaction exists before
-- the posting (foreign key) and its posting_group_id never changes, so
-- checking each posting against the ones already written is enough.
-- +goose StatementBegin
CREATE FUNCTION postings_group_single_asset() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM transactions t
        JOIN postings p ON p.transaction_id = t.id
        WHERE t.id = NEW.transaction_id
          AND t.posting_group_id IS NOT NULL
          AND p.asset <> NEW.asset
    ) THEN
        RAISE EXCEPTION 'transaction % is a posting group member and holds one asset only', NEW.transaction_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_group_member_single_asset';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER postings_group_single_asset
    AFTER INSERT ON postings
    FOR EACH ROW EXECUTE FUNCTION postings_group_single_asset();

-- 0019's body plus posting_group_id among the immutable columns.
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

-- The hash covers membership. A member serializes as format v3: the v2 lines
-- (adjusts_period only when set) plus "posting_group=<uuid>" right after,
-- under the version line "ledgercore.entry.v3". Every other entry keeps its
-- v1/v2 bytes, so no existing entry_hash changes (docs/ledger-hash-chain.md).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION entry_canonical(p_tx uuid, p_journal_number bigint, p_prev_hash bytea) RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    SELECT CASE WHEN t.posting_group_id IS NOT NULL THEN 'ledgercore.entry.v3'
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
    'Canonical serialization (v1; v2 for adjustments; v3 for posting group members) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

-- The tenant purge learns the new tables: groups after the transactions that
-- reference them, quotes after the groups. The rest of the body is 0018's.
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

    DELETE FROM ledger.postings             WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.idempotency_keys     WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.holds                WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.account_balances     WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.adjustment_approvals WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.adjustment_requests  WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.transactions         WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.posting_groups       WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.fx_quotes            WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.accounting_periods   WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.accounts             WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.ledgers              WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.outbox               WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;

    RETURN v_deleted;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Refused while a group exists: its members' entry_hash covers posting_group_id.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM transactions WHERE posting_group_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back 0020: posting group members exist and their entry_hash covers posting_group_id';
    END IF;
END;
$$;
-- +goose StatementEnd

-- 0018's purge.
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

    DELETE FROM ledger.postings             WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.idempotency_keys     WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.holds                WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.account_balances     WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.adjustment_approvals WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.adjustment_requests  WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.transactions         WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.accounting_periods   WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.accounts             WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.ledgers              WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.outbox               WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;

    RETURN v_deleted;
END;
$$;
-- +goose StatementEnd

-- 0016's canonical form.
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

-- 0019's guard.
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

DROP TRIGGER IF EXISTS postings_group_single_asset ON postings;
DROP FUNCTION IF EXISTS postings_group_single_asset();
DROP INDEX IF EXISTS transactions_posting_group_idx;
ALTER TABLE transactions
    DROP CONSTRAINT IF EXISTS transactions_posting_group_fkey,
    DROP COLUMN IF EXISTS posting_group_id;
DROP TABLE IF EXISTS posting_groups;
DROP TABLE IF EXISTS fx_quotes;
DROP FUNCTION IF EXISTS immutable_row_guard();
