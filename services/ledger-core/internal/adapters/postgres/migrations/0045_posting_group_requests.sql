-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Approval of a large batch before it books (6.32). A posting group (ADR-013)
-- of up to 5,000 members can be proposed as a request instead of written: the
-- complete group input is stored as it was sent, with its request_hash; two
-- actors other than the maker approve that hash; one execution writes the
-- group, all members or none, through the normal group path. Same lifecycle and
-- guards as adjustment_requests (0018): pending -> approved -> executed,
-- pending -> rejected, pending|approved -> cancelled.

CREATE TABLE posting_group_requests (
    id              UUID PRIMARY KEY,
    tenant_id       UUID NOT NULL,
    ledger_id       UUID NOT NULL REFERENCES ledgers (id) ON DELETE CASCADE,
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    payload         JSONB NOT NULL,   -- the group as sent (app.CreatePostingGroupInput)
    members         INTEGER NOT NULL CHECK (members >= 2),
    request_hash    BYTEA NOT NULL,   -- the group fingerprint, set by the app at creation
    maker           TEXT NOT NULL CHECK (maker <> ''),
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'approved', 'executed', 'rejected', 'cancelled')),
    group_id        UUID UNIQUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT posting_group_requests_idempotency_key UNIQUE (tenant_id, idempotency_key),
    CONSTRAINT posting_group_requests_approval_ref UNIQUE (id, request_hash, maker),
    CONSTRAINT posting_group_requests_executed_has_group CHECK ((status = 'executed') = (group_id IS NOT NULL))
);

COMMENT ON TABLE posting_group_requests IS 'Maker-checker requests for large posting groups (6.32): immutable proposed group + request_hash; status moves forward only.';

CREATE INDEX posting_group_requests_ledger_idx ON posting_group_requests (ledger_id, created_at, id);

ALTER TABLE posting_group_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE posting_group_requests FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON posting_group_requests
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

CREATE TABLE posting_group_approvals (
    request_id   UUID NOT NULL REFERENCES posting_group_requests (id) ON DELETE CASCADE,
    tenant_id    UUID NOT NULL,
    request_hash BYTEA NOT NULL,
    maker        TEXT NOT NULL,
    approver     TEXT NOT NULL CHECK (approver <> ''),
    approved_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (request_id, approver),
    CONSTRAINT posting_group_approvals_request_fkey
        FOREIGN KEY (request_id, request_hash, maker) REFERENCES posting_group_requests (id, request_hash, maker) ON DELETE CASCADE,
    CONSTRAINT posting_group_approvals_not_maker CHECK (approver <> maker)
);

COMMENT ON TABLE posting_group_approvals IS 'Append-only approvals of posting group requests, bound to the request_hash the approver reviewed.';

ALTER TABLE posting_group_approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE posting_group_approvals FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON posting_group_approvals
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- After creation only status, group_id and updated_at change, and only forward;
-- approved needs two approvals. Deleted only by the sanctioned tenant purge
-- (through the ledger's cascade).
-- +goose StatementBegin
CREATE FUNCTION posting_group_requests_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'pending' OR NEW.group_id IS NOT NULL THEN
            RAISE EXCEPTION 'a posting group request is created pending and unexecuted'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_group_requests_forward_only';
        END IF;
        RETURN NEW;
    END IF;

    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        RETURN NEW;
    END IF;

    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'posting group requests cannot be deleted';
    END IF;

    IF NEW.id              IS DISTINCT FROM OLD.id
       OR NEW.tenant_id       IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id       IS DISTINCT FROM OLD.ledger_id
       OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key
       OR NEW.payload         IS DISTINCT FROM OLD.payload
       OR NEW.members         IS DISTINCT FROM OLD.members
       OR NEW.request_hash    IS DISTINCT FROM OLD.request_hash
       OR NEW.maker           IS DISTINCT FROM OLD.maker
       OR NEW.created_at      IS DISTINCT FROM OLD.created_at
       OR (OLD.group_id IS NOT NULL AND NEW.group_id IS DISTINCT FROM OLD.group_id) THEN
        RAISE EXCEPTION 'posting group requests are immutable: only status, group_id and updated_at may change';
    END IF;

    IF NEW.status = OLD.status THEN
        RETURN NEW;
    END IF;
    IF (OLD.status = 'pending' AND NEW.status IN ('approved', 'rejected', 'cancelled'))
       OR (OLD.status = 'approved' AND NEW.status IN ('executed', 'cancelled')) THEN
        IF NEW.status = 'approved'
           AND (SELECT count(*) FROM posting_group_approvals WHERE request_id = NEW.id) < 2 THEN
            RAISE EXCEPTION 'posting group request % needs two approvals', NEW.id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_group_requests_forward_only';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'posting group request % cannot go from % to %', OLD.id, OLD.status, NEW.status
        USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_group_requests_forward_only';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER posting_group_requests_guard
    BEFORE INSERT OR UPDATE OR DELETE ON posting_group_requests
    FOR EACH ROW EXECUTE FUNCTION posting_group_requests_guard();

-- +goose StatementBegin
CREATE FUNCTION posting_group_approvals_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NOT EXISTS (SELECT 1 FROM posting_group_requests WHERE id = NEW.request_id AND status = 'pending') THEN
            RAISE EXCEPTION 'posting group request % is not pending', NEW.request_id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_group_approvals_pending_only';
        END IF;
        RETURN NEW;
    END IF;
    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' AND TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'posting group approvals are append-only: % is not allowed', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER posting_group_approvals_guard
    BEFORE INSERT OR UPDATE OR DELETE ON posting_group_approvals
    FOR EACH ROW EXECUTE FUNCTION posting_group_approvals_guard();

-- +goose Down
DROP TABLE IF EXISTS posting_group_approvals;
DROP TABLE IF EXISTS posting_group_requests;
DROP FUNCTION IF EXISTS posting_group_approvals_guard();
DROP FUNCTION IF EXISTS posting_group_requests_guard();
