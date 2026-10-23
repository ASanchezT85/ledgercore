-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Auto-approval by rule of reconciliation items dated in a soft-closed
-- period (6.20, ADR-029 addendum).
--
--   ledgers.auto_approve_reconciliation
--               opt-in per ledger, audited as ledger.adjustment_policy.update.
--   adjustment_requests.origin_source_id / origin_external_ref
--               the reconciliation source and statement line a request books.
--               Set at creation (only by a key with
--               ledger:reconciliation_source), immutable, outside
--               request_hash (canonical form v1 is unchanged). One live
--               request per line and ledger.
--
-- The rule's approval is one row in adjustment_approvals with the approver
-- 'system:reconciliation_rule'. The guards below accept it in place of the two
-- human approvals only when every condition of the rule holds, so no other
-- writer can use it: the request has an origin, the ledger opted in, and the
-- request is dated in the soft-closed period it adjusts.
ALTER TABLE ledgers ADD COLUMN auto_approve_reconciliation BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN ledgers.auto_approve_reconciliation IS
    '6.20: adjustment requests from a reconciliation source dated in a soft-closed period are approved by rule.';

ALTER TABLE adjustment_requests
    ADD COLUMN origin_source_id UUID,
    ADD COLUMN origin_external_ref TEXT,
    ADD CONSTRAINT adjustment_requests_origin_pair
        CHECK ((origin_source_id IS NULL) = (origin_external_ref IS NULL)),
    ADD CONSTRAINT adjustment_requests_origin_ref
        CHECK (origin_external_ref IS NULL OR length(origin_external_ref) BETWEEN 1 AND 255);

CREATE UNIQUE INDEX adjustment_requests_origin_idx
    ON adjustment_requests (ledger_id, origin_source_id, origin_external_ref)
    WHERE origin_source_id IS NOT NULL AND status NOT IN ('rejected', 'cancelled');

-- 0018's guard, plus: the origin is immutable, and the rule's approval stands
-- in for the two human ones.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION adjustment_requests_guard() RETURNS trigger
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
       OR NEW.origin_source_id    IS DISTINCT FROM OLD.origin_source_id
       OR NEW.origin_external_ref IS DISTINCT FROM OLD.origin_external_ref
       OR (OLD.transaction_id IS NOT NULL AND NEW.transaction_id IS DISTINCT FROM OLD.transaction_id) THEN
        RAISE EXCEPTION 'adjustment requests are immutable: only status, transaction_id and updated_at may change';
    END IF;

    IF NEW.status = OLD.status THEN
        RETURN NEW;
    END IF;
    IF (OLD.status = 'pending' AND NEW.status IN ('approved', 'rejected', 'cancelled'))
       OR (OLD.status = 'approved' AND NEW.status IN ('executed', 'cancelled')) THEN
        IF NEW.status = 'approved'
           AND (SELECT count(*) FROM adjustment_approvals WHERE request_id = NEW.id) < 2
           AND NOT EXISTS (SELECT 1 FROM adjustment_approvals
                           WHERE request_id = NEW.id AND approver = 'system:reconciliation_rule') THEN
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

-- 0018's guard, plus: the rule's approval only for a request the rule covers.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION adjustment_approvals_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NOT EXISTS (SELECT 1 FROM adjustment_requests WHERE id = NEW.request_id AND status = 'pending') THEN
            RAISE EXCEPTION 'adjustment request % is not pending', NEW.request_id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'adjustment_approvals_pending_only';
        END IF;
        IF NEW.approver = 'system:reconciliation_rule' AND NOT EXISTS (
            SELECT 1 FROM adjustment_requests r
            JOIN ledgers l ON l.id = r.ledger_id
            JOIN accounting_periods p ON p.id = r.adjusts_period_id
            WHERE r.id = NEW.request_id
              AND r.origin_source_id IS NOT NULL
              AND l.auto_approve_reconciliation
              AND p.status = 'soft_closed'
              AND p.starts_at <= r.effective_at AND r.effective_at < p.ends_at) THEN
            RAISE EXCEPTION 'adjustment request % is not covered by the reconciliation auto-approval rule', NEW.request_id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'adjustment_approvals_rule_only';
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

-- +goose Down
-- Refuses while a rule approval exists: 0018's guards would no longer explain it.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM adjustment_approvals WHERE approver = 'system:reconciliation_rule') THEN
        RAISE EXCEPTION 'cannot roll back 0043: requests were approved by the reconciliation rule';
    END IF;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION adjustment_approvals_guard() RETURNS trigger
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

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION adjustment_requests_guard() RETURNS trigger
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

DROP INDEX IF EXISTS adjustment_requests_origin_idx;
ALTER TABLE adjustment_requests
    DROP CONSTRAINT IF EXISTS adjustment_requests_origin_ref,
    DROP CONSTRAINT IF EXISTS adjustment_requests_origin_pair,
    DROP COLUMN IF EXISTS origin_external_ref,
    DROP COLUMN IF EXISTS origin_source_id;
ALTER TABLE ledgers DROP COLUMN IF EXISTS auto_approve_reconciliation;
