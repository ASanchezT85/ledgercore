-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Console users (roadmap 7.2): people who sign in with email + password, the
-- roles that map to JWT scopes, one-time invitation/reset tokens, server-side
-- sessions and the progressive-lockout counters.
--
-- RLS: users, user_tokens and sessions are tenant-owned and follow the
-- api_keys model (0003): FORCE ROW LEVEL SECURITY, a tenant_isolation policy
-- for connections with app.tenant_id, and system_access for the pre-tenant
-- paths (login looks a user up by email BEFORE the tenant is known; sessions
-- are resolved by the hash of their cookie).
--
-- Column names containing "secret" or "password" are what keeps the read-only
-- role (reader-grants.sql) away from credentials, hence secret_hash and csrf_secret.
--
-- login_throttle is system-level (no RLS): its rows are keyed by a hash of an
-- email or an IP and exist whether or not an account does.

CREATE TABLE identity.users (
    id            UUID PRIMARY KEY,
    tenant_id     UUID NOT NULL REFERENCES identity.tenants (id),
    -- Unique across the platform: one person, one account, one tenant.
    email         TEXT NOT NULL UNIQUE CHECK (email = lower(email)),
    -- PHC string "$argon2id$v=19$m=...$salt$hash"; NULL until the invitation is accepted.
    password_hash TEXT,
    role          TEXT NOT NULL CHECK (role IN ('owner', 'admin', 'operator', 'viewer', 'auditor')),
    status        TEXT NOT NULL CHECK (status IN ('invited', 'active', 'disabled')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    activated_at  TIMESTAMPTZ,
    last_login_at TIMESTAMPTZ
);
CREATE INDEX users_tenant_idx ON identity.users (tenant_id);

-- One-time tokens (invitation and password reset). Only the SHA-256 of the
-- token is stored; "used_at" is set by the atomic UPDATE that consumes it.
CREATE TABLE identity.user_tokens (
    id         UUID PRIMARY KEY,
    tenant_id  UUID NOT NULL REFERENCES identity.tenants (id),
    user_id    UUID NOT NULL REFERENCES identity.users (id) ON DELETE CASCADE,
    kind       TEXT NOT NULL CHECK (kind IN ('invite', 'reset')),
    secret_hash BYTEA NOT NULL UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX user_tokens_user_idx ON identity.user_tokens (user_id, kind);

-- Server-side sessions. The cookie carries a random token; only its SHA-256 is
-- stored. "state" is the hook for a second factor (7.3): login creates the
-- session as 'password_verified' when a second factor is required and it only
-- becomes 'active' once that factor is proven; only 'active' sessions authorize
-- anything.
CREATE TABLE identity.sessions (
    id           UUID PRIMARY KEY,
    tenant_id    UUID NOT NULL REFERENCES identity.tenants (id),
    user_id      UUID NOT NULL REFERENCES identity.users (id) ON DELETE CASCADE,
    secret_hash  BYTEA NOT NULL UNIQUE,
    csrf_secret TEXT NOT NULL,
    state        TEXT NOT NULL CHECK (state IN ('password_verified', 'active')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at   TIMESTAMPTZ NOT NULL  -- absolute lifetime; idle expiry is last_seen_at + idle timeout
);
CREATE INDEX sessions_user_idx ON identity.sessions (user_id);

CREATE TABLE identity.login_throttle (
    scope           TEXT NOT NULL CHECK (scope IN ('account', 'ip')),
    key             TEXT NOT NULL,
    failures        INTEGER NOT NULL DEFAULT 0,
    last_failure_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    locked_until    TIMESTAMPTZ,
    PRIMARY KEY (scope, key)
);

ALTER TABLE identity.users ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.users FORCE ROW LEVEL SECURITY;
ALTER TABLE identity.user_tokens ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.user_tokens FORCE ROW LEVEL SECURITY;
ALTER TABLE identity.sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.sessions FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON identity.users
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.users
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

CREATE POLICY tenant_isolation ON identity.user_tokens
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.user_tokens
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

CREATE POLICY tenant_isolation ON identity.sessions
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.sessions
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- +goose Down
DROP TABLE IF EXISTS identity.login_throttle;
DROP TABLE IF EXISTS identity.sessions;
DROP TABLE IF EXISTS identity.user_tokens;
DROP TABLE IF EXISTS identity.users;
