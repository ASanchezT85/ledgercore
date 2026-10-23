-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Credentials of LedgerCore's own integrations (SMTP, SMS, IPinfo; roadmap 7.9,
-- ADR-026): one row per provider, environment and key name, the value sealed
-- with the master key (AES-256-GCM, the same envelope as the TOTP secrets and
-- the reconciliation callback secrets) and bound to its row as AAD. The table
-- belongs to the platform, not to a tenant: only the system_access policy
-- exists, so a connection that carries a tenant context sees nothing.
CREATE TABLE identity.integration_secrets (
    provider    TEXT NOT NULL CHECK (provider ~ '^[a-z][a-z0-9_]{1,31}$'),
    environment TEXT NOT NULL CHECK (environment IN ('sandbox', 'live')),
    name        TEXT NOT NULL CHECK (name ~ '^[a-z][a-z0-9_]{0,63}$'),
    secret_enc  TEXT NOT NULL CHECK (secret_enc LIKE 'enc:v1:%'),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    rotated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    rotated_by  TEXT NOT NULL,
    PRIMARY KEY (provider, environment, name)
);

ALTER TABLE identity.integration_secrets ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.integration_secrets FORCE ROW LEVEL SECURITY;
CREATE POLICY system_access ON identity.integration_secrets
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- +goose Down
DROP TABLE IF EXISTS identity.integration_secrets;
