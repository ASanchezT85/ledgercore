-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Staged movements, step 1 (ADR-019, roadmap 6.36): the movement object and the
-- transit attribute of an account. Nothing writes against a movement yet; the
-- tagged writes, the status machine and the close come in the next steps.
--
--   movements   one operation of a tenant (a remittance, a payroll run...) in
--               one ledger, opened once under an idempotency key. `type` is the
--               tenant's own label and `reference` its id for the operation;
--               the ledger knows what neither means. `status` starts at `open`
--               and walks forward (authorize -> capture -> dispatch) to a
--               terminal one (completed, failed, cancelled); only the
--               application moves it, from step 2 on.
--   accounts.transit
--               marks the account whose postings the movements' transit is
--               derived from. Set at creation and never changed: flipping it
--               on an account with postings would put money in or out of every
--               movement's transit retroactively.
--
-- Columns that later steps fill are created now so those steps need no
-- migration: parent_movement_id (returns, step 6) and transit_residual (close,
-- step 3). Neither is exposed by the API yet.

ALTER TABLE accounts ADD COLUMN transit BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN accounts.transit IS
    'ADR-019: true marks a transit account; the transit of a movement is derived from its postings. Immutable.';

-- +goose StatementBegin
CREATE FUNCTION accounts_transit_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'accounts.transit is set at creation and never changed';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER accounts_transit_immutable
    BEFORE UPDATE OF transit ON accounts
    FOR EACH ROW WHEN (NEW.transit IS DISTINCT FROM OLD.transit)
    EXECUTE FUNCTION accounts_transit_guard();

CREATE TABLE movements (
    id                 UUID PRIMARY KEY,
    tenant_id          UUID NOT NULL,
    ledger_id          UUID NOT NULL REFERENCES ledgers (id),
    idempotency_key    TEXT NOT NULL CHECK (idempotency_key <> ''),
    request_hash       BYTEA NOT NULL,
    type               TEXT NOT NULL CHECK (type ~ '^[a-z0-9][a-z0-9._-]{0,63}$'),
    reference          TEXT NOT NULL DEFAULT '' CHECK (length(reference) <= 255),
    status             TEXT NOT NULL DEFAULT 'open'
                       CHECK (status IN ('open', 'authorized', 'captured', 'dispatched', 'completed', 'failed', 'cancelled')),
    parent_movement_id UUID,
    fx_quote_id        UUID REFERENCES fx_quotes (id),
    opened_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_stage_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at          TIMESTAMPTZ,
    transit_residual   JSONB,
    metadata           JSONB NOT NULL DEFAULT '{}'::jsonb,
    CONSTRAINT movements_idempotency_key UNIQUE (tenant_id, idempotency_key),
    -- Target of the composite foreign keys of the tagged writes (step 2): a
    -- write is in its movement's ledger.
    CONSTRAINT movements_id_ledger UNIQUE (id, ledger_id),
    -- A return is a movement of the same ledger as the one it returns.
    CONSTRAINT movements_parent_fkey FOREIGN KEY (parent_movement_id, ledger_id) REFERENCES movements (id, ledger_id),
    CONSTRAINT movements_closed_iff_terminal
        CHECK ((closed_at IS NOT NULL) = (status IN ('completed', 'failed', 'cancelled'))),
    CONSTRAINT movements_residual_only_when_closed CHECK (transit_residual IS NULL OR closed_at IS NOT NULL)
);

COMMENT ON TABLE movements IS 'Staged movements (ADR-019): one operation of a tenant in one ledger, from open to a terminal status. Only status, last_stage_at, closed_at and transit_residual change.';

CREATE INDEX movements_tenant_opened_idx ON movements (tenant_id, opened_at DESC, id DESC);
CREATE INDEX movements_ledger_opened_idx ON movements (ledger_id, opened_at DESC, id DESC);
CREATE INDEX movements_reference_idx ON movements (tenant_id, reference) WHERE reference <> '';
-- Not terminal: what the age filter and the stale sweeper (step 5) look at.
CREATE INDEX movements_open_idx ON movements (tenant_id, opened_at) WHERE closed_at IS NULL;

ALTER TABLE movements ENABLE ROW LEVEL SECURITY;
ALTER TABLE movements FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON movements
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- Like transactions: never deleted (only the sanctioned tenant purge removes
-- rows), identity and content never edited, and a terminal status is final.
-- +goose StatementBegin
CREATE FUNCTION movements_guard() RETURNS trigger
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
        RAISE EXCEPTION 'movements are append-only (DELETE forbidden)';
    END IF;

    IF NEW.id                    IS DISTINCT FROM OLD.id
       OR NEW.tenant_id          IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id          IS DISTINCT FROM OLD.ledger_id
       OR NEW.idempotency_key    IS DISTINCT FROM OLD.idempotency_key
       OR NEW.request_hash       IS DISTINCT FROM OLD.request_hash
       OR NEW.type               IS DISTINCT FROM OLD.type
       OR NEW.reference          IS DISTINCT FROM OLD.reference
       OR NEW.parent_movement_id IS DISTINCT FROM OLD.parent_movement_id
       OR NEW.fx_quote_id        IS DISTINCT FROM OLD.fx_quote_id
       OR NEW.opened_at          IS DISTINCT FROM OLD.opened_at
       OR NEW.metadata           IS DISTINCT FROM OLD.metadata THEN
        RAISE EXCEPTION 'movements: only status, last_stage_at, closed_at and transit_residual may change';
    END IF;

    IF OLD.closed_at IS NOT NULL
       AND (NEW.status IS DISTINCT FROM OLD.status OR NEW.closed_at IS DISTINCT FROM OLD.closed_at) THEN
        RAISE EXCEPTION 'movements: a terminal movement keeps its status and closed_at';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER movements_guard
    BEFORE UPDATE OR DELETE ON movements
    FOR EACH ROW EXECUTE FUNCTION movements_guard();

-- The tenant purge learns the new table: movements after the transactions and
-- holds that will reference them, before the ledgers. The rest of the body is
-- 0026's.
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
    DELETE FROM ledger.coverage_snapshots   WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.movements            WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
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
-- 0026's purge.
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
    DELETE FROM ledger.coverage_snapshots   WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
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

DROP TABLE IF EXISTS movements;
DROP FUNCTION IF EXISTS movements_guard();
DROP TRIGGER IF EXISTS accounts_transit_immutable ON accounts;
DROP FUNCTION IF EXISTS accounts_transit_guard();
ALTER TABLE accounts DROP COLUMN IF EXISTS transit;
