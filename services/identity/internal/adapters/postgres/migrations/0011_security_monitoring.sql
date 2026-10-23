-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Security monitoring (roadmap 7.10): which addresses each credential has been
-- used from, rejection counters per window, and the alerts raised from both.

-- Addresses a credential has been used from. The first row of a credential is
-- its first use; any later row is a new address. Rows are written only after a
-- request proved the HMAC, so who can add one is bounded by who holds a secret.
CREATE TABLE identity.credential_ips (
    credential_id UUID NOT NULL REFERENCES identity.api_credentials (id) ON DELETE CASCADE,
    tenant_id     UUID NOT NULL REFERENCES identity.tenants (id),
    ip            TEXT NOT NULL,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (credential_id, ip)
);

-- Rejections per 5-minute window and key ("ip" or "credential"), a counter and
-- not a row per attempt, so a flood costs one row. System context only: it is
-- written before a tenant is known and read by nobody but the monitor.
CREATE TABLE identity.auth_rejection_counters (
    window_start TIMESTAMPTZ NOT NULL,
    scope        TEXT NOT NULL CHECK (scope IN ('ip', 'credential')),
    key          TEXT NOT NULL,
    hits         INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (window_start, scope, key)
);

-- Append-only like audit_log. tenant_id is NULL for an alert that cannot be
-- attributed to a tenant (a burst of unknown keys); those are visible only to
-- the system context, i.e. to the operator.
CREATE TABLE identity.security_alerts (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    tenant_id     UUID REFERENCES identity.tenants (id),
    kind          TEXT NOT NULL CHECK (kind IN ('credential_first_use', 'credential_new_ip', 'rejection_burst')),
    severity      TEXT NOT NULL CHECK (severity IN ('info', 'warning', 'high')),
    credential_id UUID,
    client_ip     TEXT,
    details       JSONB NOT NULL DEFAULT '{}'
);
CREATE INDEX security_alerts_tenant_time_idx ON identity.security_alerts (tenant_id, occurred_at DESC);

-- +goose StatementBegin
DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['credential_ips', 'security_alerts'] LOOP
        EXECUTE format('ALTER TABLE identity.%I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE identity.%I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format($p$CREATE POLICY tenant_isolation ON identity.%I
            USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
            WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)$p$, t);
        EXECUTE format($p$CREATE POLICY system_access ON identity.%I
            USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
            WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)$p$, t);
    END LOOP;
END $$;
-- +goose StatementEnd

ALTER TABLE identity.auth_rejection_counters ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.auth_rejection_counters FORCE ROW LEVEL SECURITY;
CREATE POLICY system_access ON identity.auth_rejection_counters
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- +goose StatementBegin
CREATE FUNCTION identity.security_alerts_append_only() RETURNS trigger
LANGUAGE plpgsql SET search_path = identity, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'security_alerts is append-only: % is not allowed', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER security_alerts_no_update_delete
    BEFORE UPDATE OR DELETE ON identity.security_alerts
    FOR EACH ROW EXECUTE FUNCTION identity.security_alerts_append_only();
CREATE TRIGGER security_alerts_no_truncate
    BEFORE TRUNCATE ON identity.security_alerts
    FOR EACH STATEMENT EXECUTE FUNCTION identity.security_alerts_append_only();

-- +goose Down
DROP TABLE IF EXISTS identity.security_alerts;
DROP FUNCTION IF EXISTS identity.security_alerts_append_only();
DROP TABLE IF EXISTS identity.auth_rejection_counters;
DROP TABLE IF EXISTS identity.credential_ips;
