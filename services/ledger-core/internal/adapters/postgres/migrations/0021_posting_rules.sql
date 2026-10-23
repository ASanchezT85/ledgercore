-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Versioned posting rules (ADR-014).
--
--   posting_rules   immutable line templates per ledger and event type; a new
--                   version is a new row.
--   posting_events  immutable canonical events: parameters, the rule version
--                   applied and the transaction it produced.
--   transactions.posting_rule_id
--                   set on an entry booked from a rule, immutable, covered by
--                   entry_hash (canonical form v4).

CREATE TABLE posting_rules (
    id          UUID PRIMARY KEY,
    tenant_id   UUID NOT NULL,
    ledger_id   UUID NOT NULL REFERENCES ledgers (id),
    event_type  TEXT NOT NULL CHECK (event_type ~ '^[a-z0-9][a-z0-9._-]{0,63}$'),
    version     INTEGER NOT NULL CHECK (version > 0),
    description TEXT NOT NULL DEFAULT '',
    -- [{"account_id": uuid | "account": role, "direction": "DEBIT"|"CREDIT",
    --   "amount": name, "asset": code (optional)}, ...]
    lines       JSONB NOT NULL CHECK (jsonb_typeof(lines) = 'array' AND jsonb_array_length(lines) >= 2),
    rule_hash   BYTEA NOT NULL CHECK (length(rule_hash) = 32),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT posting_rules_version UNIQUE (ledger_id, event_type, version),
    -- Target of the composite foreign keys: an entry or event uses a rule of
    -- its own ledger.
    CONSTRAINT posting_rules_id_ledger UNIQUE (id, ledger_id)
);

COMMENT ON TABLE posting_rules IS 'Immutable, versioned posting rules (ADR-014): canonical event type -> line templates.';

ALTER TABLE posting_rules ENABLE ROW LEVEL SECURITY;
ALTER TABLE posting_rules FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON posting_rules
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

CREATE TRIGGER posting_rules_immutable
    BEFORE UPDATE OR DELETE ON posting_rules
    FOR EACH ROW EXECUTE FUNCTION immutable_row_guard();

ALTER TABLE transactions
    ADD COLUMN posting_rule_id UUID,
    ADD CONSTRAINT transactions_posting_rule_fkey
        FOREIGN KEY (posting_rule_id, ledger_id) REFERENCES posting_rules (id, ledger_id);

COMMENT ON COLUMN transactions.posting_rule_id IS 'Set on an entry booked from a posting rule (ADR-014). Immutable; covered by entry_hash (v4).';

CREATE INDEX transactions_posting_rule_idx ON transactions (posting_rule_id) WHERE posting_rule_id IS NOT NULL;

CREATE TABLE posting_events (
    id              UUID PRIMARY KEY,
    tenant_id       UUID NOT NULL,
    ledger_id       UUID NOT NULL,
    event_type      TEXT NOT NULL,
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    request_hash    BYTEA NOT NULL,
    rule_id         UUID NOT NULL,
    -- {"asset": code, "amounts": {name: "int"}, "accounts": {role: uuid}}
    params          JSONB NOT NULL,
    transaction_id  UUID NOT NULL UNIQUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT posting_events_idempotency_key UNIQUE (tenant_id, idempotency_key),
    CONSTRAINT posting_events_rule_fkey FOREIGN KEY (rule_id, ledger_id) REFERENCES posting_rules (id, ledger_id),
    CONSTRAINT posting_events_transaction_fkey FOREIGN KEY (transaction_id) REFERENCES transactions (id)
);

COMMENT ON TABLE posting_events IS 'Immutable canonical events booked through a posting rule (ADR-014), with the transaction they produced.';

ALTER TABLE posting_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE posting_events FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON posting_events
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

CREATE TRIGGER posting_events_immutable
    BEFORE UPDATE OR DELETE ON posting_events
    FOR EACH ROW EXECUTE FUNCTION immutable_row_guard();

-- 0020's body plus posting_rule_id among the immutable columns.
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

-- The hash covers the rule. An entry booked from a rule serializes as format
-- v4: the v3 rules (adjusts_period and posting_group lines only when set) plus
-- "posting_rule=<uuid>" right after, under "ledgercore.entry.v4". Every other
-- entry keeps its v1/v2/v3 bytes (docs/ledger-hash-chain.md).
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

COMMENT ON FUNCTION entry_canonical(uuid, bigint, bytea) IS
    'Canonical serialization (v1; v2 adjustments; v3 posting group members; v4 entries booked from a posting rule) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

-- The tenant purge learns the new tables: events before the transactions
-- they reference, rules after them. The rest of the body is 0020's.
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

-- +goose Down
-- Refused while an entry was booked from a rule: its entry_hash covers posting_rule_id.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM transactions WHERE posting_rule_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back 0021: entries booked from posting rules exist and their entry_hash covers posting_rule_id';
    END IF;
END;
$$;
-- +goose StatementEnd

-- 0020's purge, canonical form and guard.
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

COMMENT ON FUNCTION entry_canonical(uuid, bigint, bytea) IS
    'Canonical serialization (v1; v2 for adjustments; v3 for posting group members) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

DROP TABLE IF EXISTS posting_events;
DROP INDEX IF EXISTS transactions_posting_rule_idx;
ALTER TABLE transactions
    DROP CONSTRAINT IF EXISTS transactions_posting_rule_fkey,
    DROP COLUMN IF EXISTS posting_rule_id;
DROP TABLE IF EXISTS posting_rules;
