-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Append-only audit log of privileged actions: who (actor), what (action on a
-- resource, with the minimum before/after state), when, for which tenant and
-- under which request. libs/go/audit.Record writes each row in the SAME
-- transaction as the action it records, so neither can commit without the
-- other. before/after never hold secrets or PII.
--
-- Immutable at the database level: the trigger below rejects UPDATE, DELETE
-- and TRUNCATE for every role, the owner and ledgercore_maint included (there
-- is no maintenance hatch, unlike the posting guards: a tenant purge leaves its
-- audit trail behind). The function pins its search_path like every guard
-- since ledger-core 0009.
CREATE TABLE audit_log (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    tenant_id     UUID NOT NULL,
    actor         TEXT NOT NULL,   -- "api_key:<id>", "admin", "operator", "system"
    action        TEXT NOT NULL,   -- e.g. "account.update"
    resource_type TEXT NOT NULL,
    resource_id   TEXT NOT NULL,
    before        JSONB,
    after         JSONB,
    request_id    TEXT
);

CREATE INDEX audit_log_tenant_time_idx ON audit_log (tenant_id, occurred_at);

ALTER TABLE audit_log ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_log FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON audit_log
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- Identity's admin API and sandbox sweeper run without a tenant context (see
-- 0001: the registry is the root of the tenant model), like api_keys.
CREATE POLICY system_access ON audit_log
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- +goose StatementBegin
CREATE FUNCTION audit_log_append_only() RETURNS trigger
LANGUAGE plpgsql SET search_path = identity, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'audit_log is append-only: % is not allowed', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER audit_log_no_update_delete
    BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_append_only();
CREATE TRIGGER audit_log_no_truncate
    BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION audit_log_append_only();

-- +goose Down
DROP TABLE IF EXISTS audit_log;
DROP FUNCTION IF EXISTS audit_log_append_only();
