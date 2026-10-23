-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Maker-checker for adjustments: an adjustment (a transaction with
-- adjusts_period_id, migration 0016) is only written by executing an
-- adjustment request that two actors other than its maker approved.
--
--   1. The maker creates the request: the complete proposed transaction
--      (postings, metadata, effective_at, adjusts_period_id) plus the
--      request_hash this migration computes over its canonical form. From then
--      on the content never changes.
--   2. Two distinct approvers, neither of them the maker, each approve the
--      request_hash they reviewed. The second approval moves the request to
--      approved.
--   3. One execution writes the transaction through the normal posting path
--      (periods, metadata allowlist, hash chain) and links it to the request.
--      A second execution finds it executed and returns that transaction.
--
-- Status only moves forward: pending -> approved -> executed, pending ->
-- rejected, pending|approved -> cancelled. Actors are the authenticated
-- identities the API records (audit.ActorFromContext): the database cannot
-- tell who is behind a connection, so it enforces the structure — maker and
-- approvers distinct, approvals bound to the hash, order of the steps — and
-- the API supplies the identities.

CREATE TABLE adjustment_requests (
    id                UUID PRIMARY KEY,
    tenant_id         UUID NOT NULL,
    ledger_id         UUID NOT NULL REFERENCES ledgers (id),
    idempotency_key   TEXT NOT NULL CHECK (idempotency_key <> ''),
    reference         TEXT NOT NULL DEFAULT '',
    description       TEXT NOT NULL DEFAULT '',
    effective_at      TIMESTAMPTZ NOT NULL,
    adjusts_period_id UUID,
    metadata          JSONB NOT NULL DEFAULT '{}',
    -- [{"account_id": uuid, "direction": "DEBIT"|"CREDIT", "asset": text, "amount": integer}, ...]
    postings          JSONB NOT NULL CHECK (jsonb_typeof(postings) = 'array' AND jsonb_array_length(postings) >= 2),
    request_hash      BYTEA NOT NULL, -- set by adjustment_requests_hash, never by the writer
    maker             TEXT NOT NULL CHECK (maker <> ''),
    status            TEXT NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'approved', 'executed', 'rejected', 'cancelled')),
    transaction_id    UUID UNIQUE,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT adjustment_requests_idempotency_key UNIQUE (tenant_id, idempotency_key),
    -- Target of the approvals' foreign key: an approval names the hash and the
    -- maker of the request it approves.
    CONSTRAINT adjustment_requests_approval_ref UNIQUE (id, request_hash, maker),
    CONSTRAINT adjustment_requests_adjusts_period_fkey
        FOREIGN KEY (ledger_id, adjusts_period_id) REFERENCES accounting_periods (ledger_id, id),
    -- Deferred: execution links the request first and inserts the transaction
    -- right after, in the same database transaction.
    CONSTRAINT adjustment_requests_transaction_fkey
        FOREIGN KEY (transaction_id) REFERENCES transactions (id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT adjustment_requests_executed_has_transaction
        CHECK ((status = 'executed') = (transaction_id IS NOT NULL))
);

COMMENT ON TABLE adjustment_requests IS 'Maker-checker requests for adjustments: immutable proposed transaction + request_hash; status moves forward only.';

CREATE INDEX adjustment_requests_ledger_idx ON adjustment_requests (ledger_id, created_at, id);

ALTER TABLE adjustment_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE adjustment_requests FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON adjustment_requests
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

CREATE TABLE adjustment_approvals (
    request_id   UUID NOT NULL,
    tenant_id    UUID NOT NULL,
    request_hash BYTEA NOT NULL,
    maker        TEXT NOT NULL,
    approver     TEXT NOT NULL CHECK (approver <> ''),
    approved_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- One approval per actor and request: the two approvals come from two actors.
    PRIMARY KEY (request_id, approver),
    -- The approval is of the hash the request has, and names its real maker.
    CONSTRAINT adjustment_approvals_request_fkey
        FOREIGN KEY (request_id, request_hash, maker) REFERENCES adjustment_requests (id, request_hash, maker),
    CONSTRAINT adjustment_approvals_not_maker CHECK (approver <> maker)
);

COMMENT ON TABLE adjustment_approvals IS 'Append-only approvals of adjustment requests, bound to the request_hash the approver reviewed.';

ALTER TABLE adjustment_approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE adjustment_approvals FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON adjustment_approvals
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- Canonical form of a request (docs/maker-checker.md), one line per field,
-- "\n"-terminated, free text hex-encoded as in entry_canonical (0014):
--
--   ledgercore.adjustment_request.v1
--   idempotency_key=<hex>
--   ledger=<uuid>
--   effective_at=<UTC, microseconds, RFC 3339>
--   adjusts_period=<uuid or empty>
--   reference=<hex>
--   description=<hex>
--   posting=<account>|<asset>|<direction>|<amount>   (sorted, C collation)
--   meta=<hex key>|<hex value>                         (sorted, C collation)
--
-- request_hash = sha256(convert_to(adjustment_request_canonical(...), 'UTF8')).
-- The idempotency key is in it, so a replay with the same key and content
-- yields the same hash and a reuse with other content a different one.
-- +goose StatementBegin
CREATE FUNCTION adjustment_request_canonical(
    p_idempotency_key text, p_ledger uuid, p_effective_at timestamptz, p_adjusts uuid,
    p_reference text, p_description text, p_postings jsonb, p_metadata jsonb) RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    SELECT 'ledgercore.adjustment_request.v1' || E'\n'
        || 'idempotency_key=' || encode(convert_to(p_idempotency_key, 'UTF8'), 'hex') || E'\n'
        || 'ledger=' || p_ledger || E'\n'
        || 'effective_at=' || to_char(p_effective_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') || E'\n'
        || 'adjusts_period=' || COALESCE(p_adjusts::text, '') || E'\n'
        || 'reference=' || encode(convert_to(p_reference, 'UTF8'), 'hex') || E'\n'
        || 'description=' || encode(convert_to(p_description, 'UTF8'), 'hex') || E'\n'
        || COALESCE((
            SELECT string_agg(l.line, '' ORDER BY l.line COLLATE "C")
            FROM (
                SELECT 'posting=' || (e->>'account_id') || '|' || (e->>'asset') || '|'
                    || (e->>'direction') || '|' || (e->>'amount') || E'\n' AS line
                FROM jsonb_array_elements(p_postings) e
            ) l), '')
        || COALESCE((
            SELECT string_agg(l.line, '' ORDER BY l.line COLLATE "C")
            FROM (
                SELECT 'meta=' || encode(convert_to(m.key, 'UTF8'), 'hex') || '|'
                    || encode(convert_to(m.value, 'UTF8'), 'hex') || E'\n' AS line
                FROM jsonb_each_text(p_metadata) m
            ) l), '');
$$;
-- +goose StatementEnd

-- A request is born pending, unlinked, with the hash of what it contains:
-- whatever hash the writer sent is overwritten.
-- +goose StatementBegin
CREATE FUNCTION adjustment_requests_hash() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF NEW.status <> 'pending' OR NEW.transaction_id IS NOT NULL THEN
        RAISE EXCEPTION 'an adjustment request is created pending and unexecuted'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'adjustment_requests_forward_only';
    END IF;
    NEW.request_hash := sha256(convert_to(adjustment_request_canonical(
        NEW.idempotency_key, NEW.ledger_id, NEW.effective_at, NEW.adjusts_period_id,
        NEW.reference, NEW.description, NEW.postings, NEW.metadata), 'UTF8'));
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER adjustment_requests_hash
    BEFORE INSERT ON adjustment_requests
    FOR EACH ROW EXECUTE FUNCTION adjustment_requests_hash();

-- After creation only status, transaction_id and updated_at change, and only
-- forward. approved needs two approvals; executed needs the transaction link
-- (and the CHECK above). Never deleted, except by the sanctioned tenant purge.
-- +goose StatementBegin
CREATE FUNCTION adjustment_requests_guard() RETURNS trigger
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
        RAISE EXCEPTION 'adjustment requests cannot be deleted';
    END IF;

    IF NEW.id                IS DISTINCT FROM OLD.id
       OR NEW.tenant_id         IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id         IS DISTINCT FROM OLD.ledger_id
       OR NEW.idempotency_key   IS DISTINCT FROM OLD.idempotency_key
       OR NEW.reference         IS DISTINCT FROM OLD.reference
       OR NEW.description       IS DISTINCT FROM OLD.description
       OR NEW.effective_at      IS DISTINCT FROM OLD.effective_at
       OR NEW.adjusts_period_id IS DISTINCT FROM OLD.adjusts_period_id
       OR NEW.metadata          IS DISTINCT FROM OLD.metadata
       OR NEW.postings          IS DISTINCT FROM OLD.postings
       OR NEW.request_hash      IS DISTINCT FROM OLD.request_hash
       OR NEW.maker             IS DISTINCT FROM OLD.maker
       OR NEW.created_at        IS DISTINCT FROM OLD.created_at
       OR (OLD.transaction_id IS NOT NULL AND NEW.transaction_id IS DISTINCT FROM OLD.transaction_id) THEN
        RAISE EXCEPTION 'adjustment requests are immutable: only status, transaction_id and updated_at may change';
    END IF;

    IF NEW.status = OLD.status THEN
        RETURN NEW;
    END IF;
    IF (OLD.status = 'pending' AND NEW.status IN ('approved', 'rejected', 'cancelled'))
       OR (OLD.status = 'approved' AND NEW.status IN ('executed', 'cancelled')) THEN
        IF NEW.status = 'approved'
           AND (SELECT count(*) FROM adjustment_approvals WHERE request_id = NEW.id) < 2 THEN
            RAISE EXCEPTION 'adjustment request % needs two approvals', NEW.id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'adjustment_requests_forward_only';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'adjustment request % cannot go from % to %', OLD.id, OLD.status, NEW.status
        USING ERRCODE = 'check_violation', CONSTRAINT = 'adjustment_requests_forward_only';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER adjustment_requests_guard
    BEFORE UPDATE OR DELETE ON adjustment_requests
    FOR EACH ROW EXECUTE FUNCTION adjustment_requests_guard();

-- Approvals are only taken while the request is pending, and never change.
-- +goose StatementBegin
CREATE FUNCTION adjustment_approvals_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NOT EXISTS (SELECT 1 FROM adjustment_requests WHERE id = NEW.request_id AND status = 'pending') THEN
            RAISE EXCEPTION 'adjustment request % is not pending', NEW.request_id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'adjustment_approvals_pending_only';
        END IF;
        RETURN NEW;
    END IF;

    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' AND TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'adjustment approvals are append-only: % is not allowed', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER adjustment_approvals_guard
    BEFORE INSERT OR UPDATE OR DELETE ON adjustment_approvals
    FOR EACH ROW EXECUTE FUNCTION adjustment_approvals_guard();

-- An adjustment is written only by the execution of its request: the request
-- must already be executed and linked to this transaction, for the same ledger,
-- period and date. Fires after transactions_period_guard (triggers run in name
-- order), so an adjustment the period rules refuse is reported as such.
-- +goose StatementBegin
CREATE FUNCTION transactions_require_approval() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF NEW.adjusts_period_id IS NULL THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM adjustment_requests r
        WHERE r.transaction_id = NEW.id AND r.status = 'executed'
          AND r.ledger_id = NEW.ledger_id
          AND r.adjusts_period_id = NEW.adjusts_period_id
          AND r.effective_at = NEW.effective_at) THEN
        RAISE EXCEPTION 'an adjustment of period % requires an approved adjustment request (POST /v1/adjustment-requests)', NEW.adjusts_period_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'transaction_requires_approval';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER transactions_require_approval
    BEFORE INSERT ON transactions
    FOR EACH ROW EXECUTE FUNCTION transactions_require_approval();

-- The tenant purge learns the new tables: approvals, then requests (they
-- reference transactions, periods and ledgers), before the transactions. The
-- rest of the body is 0016's.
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
    DELETE FROM ledger.accounting_periods   WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.accounts             WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.ledgers              WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;
    DELETE FROM ledger.outbox               WHERE tenant_id = p_tenant; GET DIAGNOSTICS v_n = ROW_COUNT; v_deleted := v_deleted + v_n;

    RETURN v_deleted;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Restores 0016's purge. Refused while a request exists: the approvals are the
-- evidence behind each adjustment and must not vanish with a rollback.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM adjustment_requests) THEN
        RAISE EXCEPTION 'cannot roll back 0018: adjustment requests exist';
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

DROP TRIGGER IF EXISTS transactions_require_approval ON transactions;
DROP FUNCTION IF EXISTS transactions_require_approval();
DROP TABLE IF EXISTS adjustment_approvals;
DROP TABLE IF EXISTS adjustment_requests;
DROP FUNCTION IF EXISTS adjustment_approvals_guard();
DROP FUNCTION IF EXISTS adjustment_requests_guard();
DROP FUNCTION IF EXISTS adjustment_requests_hash();
DROP FUNCTION IF EXISTS adjustment_request_canonical(text, uuid, timestamptz, uuid, text, text, jsonb, jsonb);
