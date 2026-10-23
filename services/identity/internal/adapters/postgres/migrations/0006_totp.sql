-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Mandatory TOTP second factor for console users (roadmap 7.3).
--
-- user_totp: one authenticator per user. secret_enc is the base32 secret sealed
-- with LEDGERCORE_MASTER_KEY (keycrypt, AAD = the user id), never plaintext in
-- a deployment that has the key. confirmed_at stays NULL while the enrolment is
-- pending: the pending secret is kept so repeating the enrolment request shows
-- the same QR. last_counter is the highest 30-second step already accepted;
-- the UPDATE that advances it is what makes a code single-use.
--
-- user_recovery_codes: ten single-use codes per user, only their SHA-256 kept.
--
-- Both tables follow the users model (0005): FORCE RLS, tenant_isolation for
-- connections with app.tenant_id and system_access for the pre-tenant paths.
-- Column names with "secret" keep the read-only role away from them.
CREATE TABLE identity.user_totp (
    user_id      UUID PRIMARY KEY REFERENCES identity.users (id) ON DELETE CASCADE,
    tenant_id    UUID NOT NULL REFERENCES identity.tenants (id),
    secret_enc   TEXT NOT NULL,
    confirmed_at TIMESTAMPTZ,
    last_counter BIGINT NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE identity.user_recovery_codes (
    id          UUID PRIMARY KEY,
    tenant_id   UUID NOT NULL REFERENCES identity.tenants (id),
    user_id     UUID NOT NULL REFERENCES identity.users (id) ON DELETE CASCADE,
    secret_hash BYTEA NOT NULL,
    used_at     TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, secret_hash)
);

ALTER TABLE identity.user_totp ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.user_totp FORCE ROW LEVEL SECURITY;
ALTER TABLE identity.user_recovery_codes ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.user_recovery_codes FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON identity.user_totp
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.user_totp
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

CREATE POLICY tenant_isolation ON identity.user_recovery_codes
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.user_recovery_codes
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- Sessions opened before this migration never proved a second factor: close them.
DELETE FROM identity.sessions;

-- +goose Down
DROP TABLE IF EXISTS identity.user_recovery_codes;
DROP TABLE IF EXISTS identity.user_totp;
