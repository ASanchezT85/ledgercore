-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Onboarding with verification before operating (roadmap 7.4, ADR-024).
--
-- tenant_accounts: one row per tenant holding where it is in the verification
-- state machine plus the company/person data it gave at signup. The row is the
-- gate: a tenant WITHOUT a row, or whose status is not 'approved', never gets
-- live credentials (fail closed). Profile columns are NULL for tenants that did
-- not go through the signup form (admin-created and legacy sandbox tenants).
--
-- verification_codes (secret_hash keeps the read-only role away): one-time 6-digit codes for the email and phone steps.
-- Only a salted SHA-256 is kept; a code dies at expires_at, after
-- max attempts, when consumed, or when a newer one is issued (revoked_at).
--
-- Both follow the users model (0005): FORCE RLS, tenant_isolation for
-- connections with app.tenant_id, system_access for the pre-tenant paths (the
-- email step runs before any session exists; the back office reads across
-- tenants).
CREATE TABLE identity.tenant_accounts (
    tenant_id           UUID PRIMARY KEY REFERENCES identity.tenants (id) ON DELETE CASCADE,
    status              TEXT NOT NULL CHECK (status IN (
        'registered', 'email_verified', 'mfa_enrolled', 'sandbox',
        'under_review', 'approved', 'rejected', 'suspended')),
    kind                TEXT CHECK (kind IN ('company', 'person')),
    legal_name          TEXT,
    registration_number TEXT,
    tax_id              TEXT,
    country             TEXT CHECK (country ~ '^[A-Z]{2}$'),
    region              TEXT,
    city                TEXT,
    address_line        TEXT,
    postal_code         TEXT,
    website             TEXT,
    phone               TEXT,
    email_verified_at   TIMESTAMPTZ,
    phone_verified_at   TIMESTAMPTZ,
    submitted_at        TIMESTAMPTZ,
    decided_at          TIMESTAMPTZ,
    decided_by          TEXT,
    decision_reason     TEXT,
    status_changed_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX tenant_accounts_status_idx ON identity.tenant_accounts (status, submitted_at);

CREATE TABLE identity.verification_codes (
    id         UUID PRIMARY KEY,
    tenant_id  UUID NOT NULL REFERENCES identity.tenants (id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES identity.users (id) ON DELETE CASCADE,
    channel    TEXT NOT NULL CHECK (channel IN ('email', 'phone')),
    -- SHA-256(id || ':' || code). Short-lived and attempt-limited, so the
    -- exposure of this hash is bounded by the TTL, not by the code's entropy.
    secret_hash BYTEA NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    attempts   INTEGER NOT NULL DEFAULT 0,
    consumed_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX verification_codes_user_idx ON identity.verification_codes (user_id, channel, created_at DESC);

ALTER TABLE identity.tenant_accounts ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.tenant_accounts FORCE ROW LEVEL SECURITY;
ALTER TABLE identity.verification_codes ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.verification_codes FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON identity.tenant_accounts
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.tenant_accounts
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

CREATE POLICY tenant_isolation ON identity.verification_codes
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.verification_codes
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- Tenants that exist today keep working: the ones without a TTL were created
-- by the admin API (trusted, 'approved'); the public-sandbox ones ('sandbox')
-- have sandbox keys only and never live ones.
INSERT INTO identity.tenant_accounts (tenant_id, status)
SELECT id, CASE WHEN expires_at IS NULL THEN 'approved' ELSE 'sandbox' END
FROM identity.tenants;

-- +goose Down
DROP TABLE IF EXISTS identity.verification_codes;
DROP TABLE IF EXISTS identity.tenant_accounts;
