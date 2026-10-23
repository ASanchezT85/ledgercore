-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Passkeys (WebAuthn) as a second 2FA method next to TOTP (roadmap D2, P2).
--
-- user_passkeys: any number per user. credential is the library's credential
-- record as JSON (public key, sign counter, flags); no private material ever
-- reaches the server. A revoked passkey keeps its row (revoked_at) so the audit
-- trail still resolves its id, but it never verifies again.
--
-- passkey_ceremonies: the server half of a registration or assertion
-- ceremony. Single use (deleted when consumed) and short lived.
--
-- Both follow the users model (0005): FORCE RLS, tenant_isolation and
-- system_access.
CREATE TABLE identity.user_passkeys (
    id            UUID PRIMARY KEY,
    tenant_id     UUID NOT NULL REFERENCES identity.tenants (id),
    user_id       UUID NOT NULL REFERENCES identity.users (id) ON DELETE CASCADE,
    credential_id BYTEA NOT NULL UNIQUE,
    credential    JSONB NOT NULL,
    name          TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at  TIMESTAMPTZ,
    revoked_at    TIMESTAMPTZ
);
CREATE INDEX user_passkeys_user_idx ON identity.user_passkeys (user_id);

CREATE TABLE identity.passkey_ceremonies (
    id           UUID PRIMARY KEY,
    tenant_id    UUID NOT NULL REFERENCES identity.tenants (id),
    user_id      UUID NOT NULL REFERENCES identity.users (id) ON DELETE CASCADE,
    kind         TEXT NOT NULL CHECK (kind IN ('registration', 'assertion')),
    session_data JSONB NOT NULL,
    expires_at   TIMESTAMPTZ NOT NULL
);

ALTER TABLE identity.user_passkeys ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.user_passkeys FORCE ROW LEVEL SECURITY;
ALTER TABLE identity.passkey_ceremonies ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.passkey_ceremonies FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON identity.user_passkeys
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.user_passkeys
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

CREATE POLICY tenant_isolation ON identity.passkey_ceremonies
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.passkey_ceremonies
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- +goose Down
DROP TABLE IF EXISTS identity.passkey_ceremonies;
DROP TABLE IF EXISTS identity.user_passkeys;
