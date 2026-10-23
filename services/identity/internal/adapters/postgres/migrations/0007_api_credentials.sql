-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- API credentials (roadmap 7.6, ADR-023): a public key id plus a secret that
-- never travels, used to sign every request. They live next to api_keys (the
-- old "lk_" keys keep working until their sunset date) and follow the same RLS
-- model (0003): FORCE ROW LEVEL SECURITY, tenant_isolation for connections with
-- app.tenant_id, system_access for the signature-verification path, which looks
-- a credential up by its key id before any tenant is known.
--
-- secret_enc holds the secret ENCRYPTED with the master key (keycrypt,
-- AES-256-GCM, additional data = the credential id), not hashed: the server has
-- to recompute the HMAC. The column name contains "secret", which keeps the
-- read-only role (reader-grants.sql) away from it.
CREATE TABLE identity.api_credentials (
    id            UUID PRIMARY KEY,
    tenant_id     UUID NOT NULL REFERENCES identity.tenants (id),
    environment   TEXT NOT NULL CHECK (environment IN ('sandbox', 'live')),
    name          TEXT NOT NULL,
    -- Public identifier "ak_<env>_<20 base62>"; not a secret.
    api_key       TEXT NOT NULL UNIQUE,
    secret_enc    TEXT NOT NULL,
    -- Closed set, validated by the service; never empty, never the wildcard.
    scopes        TEXT[] NOT NULL CHECK (cardinality(scopes) > 0),
    -- Reserved for the IP allow-list (roadmap 7.7). Stored, NOT enforced yet:
    -- an empty list means "any address".
    allowed_cidrs TEXT[] NOT NULL DEFAULT '{}',
    created_by    TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL,
    revoked_at    TIMESTAMPTZ,
    -- Set when a rotation created the successor; expires_at of this row is then
    -- the end of the overlap window.
    rotated_to    UUID REFERENCES identity.api_credentials (id)
);
CREATE INDEX api_credentials_tenant_idx ON identity.api_credentials (tenant_id, created_at DESC);

ALTER TABLE identity.api_credentials ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.api_credentials FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON identity.api_credentials
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.api_credentials
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- One-use nonces of signed requests. The primary key IS the replay guard: the
-- verifier inserts, and "no row inserted" means the nonce was already used.
-- Rows are kept 600 s (twice the 300 s timestamp window) and then swept.
-- System-level (no RLS), like login_throttle: only the verification path
-- touches it and it holds no tenant data.
CREATE TABLE identity.signature_nonces (
    credential_id UUID NOT NULL REFERENCES identity.api_credentials (id) ON DELETE CASCADE,
    nonce         TEXT NOT NULL,
    expires_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (credential_id, nonce)
);
CREATE INDEX signature_nonces_expires_idx ON identity.signature_nonces (expires_at);

-- +goose Down
DROP TABLE IF EXISTS identity.signature_nonces;
DROP TABLE IF EXISTS identity.api_credentials;
