-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Transfers between ledgers (ADR-015): a correlated pair of transactions, one
-- per ledger, never one cross-ledger transaction (I-1a still holds).
--
--   ledger_transfers  immutable pair header: both ledgers and their
--                     inter-ledger (due-to / due-from) accounts.
--   transactions.transfer_id
--                     set on both sides, immutable, covered by entry_hash
--                     (canonical form v5).
--
-- At COMMIT a deferred trigger checks, whoever wrote the rows, that a transfer
-- has exactly two posted members, one in each of its ledgers, and that its
-- due accounts eliminate: per asset the two nets sum to zero, and something
-- moved.

CREATE TABLE ledger_transfers (
    id                    UUID PRIMARY KEY,
    tenant_id             UUID NOT NULL,
    idempotency_key       TEXT NOT NULL CHECK (idempotency_key <> ''),
    request_hash          BYTEA NOT NULL,
    reference             TEXT NOT NULL DEFAULT '',
    description           TEXT NOT NULL DEFAULT '',
    source_ledger_id      UUID NOT NULL,
    source_due_account_id UUID NOT NULL,
    target_ledger_id      UUID NOT NULL,
    target_due_account_id UUID NOT NULL,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT ledger_transfers_idempotency_key UNIQUE (tenant_id, idempotency_key),
    CONSTRAINT ledger_transfers_two_ledgers CHECK (source_ledger_id <> target_ledger_id),
    CONSTRAINT ledger_transfers_source_due_fkey
        FOREIGN KEY (source_due_account_id, source_ledger_id) REFERENCES accounts (id, ledger_id),
    CONSTRAINT ledger_transfers_target_due_fkey
        FOREIGN KEY (target_due_account_id, target_ledger_id) REFERENCES accounts (id, ledger_id)
);

COMMENT ON TABLE ledger_transfers IS 'Immutable transfers between two ledgers of a tenant (ADR-015): one posted transaction per ledger, correlated by transfer_id.';

ALTER TABLE ledger_transfers ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger_transfers FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ledger_transfers
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

CREATE TRIGGER ledger_transfers_immutable
    BEFORE UPDATE OR DELETE ON ledger_transfers
    FOR EACH ROW EXECUTE FUNCTION immutable_row_guard();

ALTER TABLE transactions
    ADD COLUMN transfer_id UUID REFERENCES ledger_transfers (id);

COMMENT ON COLUMN transactions.transfer_id IS 'Set on both sides of a transfer between ledgers (ADR-015). Immutable; covered by entry_hash (v5).';

CREATE INDEX transactions_transfer_idx ON transactions (transfer_id) WHERE transfer_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION check_ledger_transfer(p_transfer uuid) RETURNS void
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
DECLARE
    v_t       ledger_transfers%ROWTYPE;
    v_members integer;
    v_source  integer;
    v_target  integer;
    v_moved   boolean;
BEGIN
    SELECT * INTO v_t FROM ledger_transfers WHERE id = p_transfer;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT count(*),
           count(*) FILTER (WHERE ledger_id = v_t.source_ledger_id),
           count(*) FILTER (WHERE ledger_id = v_t.target_ledger_id)
      INTO v_members, v_source, v_target
    FROM transactions
    WHERE transfer_id = p_transfer AND status IN ('posted', 'reversed');
    IF v_members <> 2 OR v_source <> 1 OR v_target <> 1
       OR EXISTS (SELECT 1 FROM transactions WHERE transfer_id = p_transfer AND status NOT IN ('posted', 'reversed')) THEN
        RAISE EXCEPTION 'transfer % must have exactly one posted transaction in each of its two ledgers', p_transfer
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transfer_pair';
    END IF;

    -- Net (debits - credits) of each due account, per asset, over the pair.
    WITH nets AS (
        SELECT p.account_id, p.asset,
               sum(CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END) AS net
        FROM postings p
        JOIN transactions t ON t.id = p.transaction_id
        WHERE t.transfer_id = p_transfer
          AND p.account_id IN (v_t.source_due_account_id, v_t.target_due_account_id)
        GROUP BY p.account_id, p.asset
    )
    SELECT bool_or(net <> 0) INTO v_moved FROM nets WHERE account_id = v_t.source_due_account_id;
    IF NOT COALESCE(v_moved, false) OR EXISTS (
        SELECT 1 FROM (
            SELECT p.asset, sum(CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END) AS net
            FROM postings p
            JOIN transactions t ON t.id = p.transaction_id
            WHERE t.transfer_id = p_transfer
              AND p.account_id IN (v_t.source_due_account_id, v_t.target_due_account_id)
            GROUP BY p.asset
        ) per_asset WHERE net <> 0
    ) THEN
        RAISE EXCEPTION 'transfer % does not eliminate: its due accounts must move opposite, equal amounts per asset', p_transfer
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transfer_eliminates';
    END IF;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger_transfers_check_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF TG_TABLE_NAME = 'ledger_transfers' THEN
        PERFORM ledger.check_ledger_transfer(NEW.id);
    ELSE
        PERFORM ledger.check_ledger_transfer(NEW.transfer_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- On the header (its pair must be complete at COMMIT) and on any transaction
-- that joins a transfer later (a third member fails the pair check).
CREATE CONSTRAINT TRIGGER ledger_transfers_check
    AFTER INSERT ON ledger_transfers
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_transfers_check_guard();

CREATE CONSTRAINT TRIGGER transactions_transfer_check
    AFTER INSERT ON transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (NEW.transfer_id IS NOT NULL)
    EXECUTE FUNCTION ledger_transfers_check_guard();

-- 0021's body plus transfer_id among the immutable columns.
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

-- The hash covers the correlation. A side of a transfer serializes as format
-- v5: the v4 rules (adjusts_period, posting_group and posting_rule lines only
-- when set) plus "transfer=<uuid>" right after, under "ledgercore.entry.v5".
-- Every other entry keeps its bytes (docs/ledger-hash-chain.md).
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

COMMENT ON FUNCTION entry_canonical(uuid, bigint, bytea) IS
    'Canonical serialization (v1; v2 adjustments; v3 posting group members; v4 entries booked from a posting rule; v5 sides of a ledger transfer) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

-- The tenant purge learns the new table: transfers after the transactions
-- that reference them. The rest of the body is 0021's.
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
    DELETE FROM ledger.posting_events       WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.adjustment_approvals WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.adjustment_requests  WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.transactions         WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.ledger_transfers     WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.posting_rules        WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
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
-- Refused while a transfer exists: its sides' entry_hash covers transfer_id.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM transactions WHERE transfer_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back 0022: transfer sides exist and their entry_hash covers transfer_id';
    END IF;
END;
$$;
-- +goose StatementEnd

-- 0021's purge, canonical form and guard.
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
    DELETE FROM ledger.posting_events       WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.adjustment_approvals WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.adjustment_requests  WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.transactions         WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.posting_rules        WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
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

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION entry_canonical(p_tx uuid, p_journal_number bigint, p_prev_hash bytea) RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    SELECT CASE WHEN t.posting_rule_id IS NOT NULL THEN 'ledgercore.entry.v4'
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
    'Canonical serialization (v1; v2 adjustments; v3 posting group members; v4 entries booked from a posting rule) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

DROP TRIGGER IF EXISTS transactions_transfer_check ON transactions;
DROP TRIGGER IF EXISTS ledger_transfers_check ON ledger_transfers;
DROP FUNCTION IF EXISTS ledger_transfers_check_guard();
DROP FUNCTION IF EXISTS check_ledger_transfer(uuid);
DROP INDEX IF EXISTS transactions_transfer_idx;
ALTER TABLE transactions DROP COLUMN IF EXISTS transfer_id;
DROP TABLE IF EXISTS ledger_transfers;
