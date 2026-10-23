-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- IP allow-list per API credential (roadmap 7.7). api_credentials.allowed_cidrs
-- (0007) now holds the list; an empty list still means "any address". ip_mode
-- says what a request from an address outside a non-empty list gets:
--   observe  passes, and the address is recorded and counted;
--   enforce  403 ip_not_allowed, and the address is recorded and counted too.
ALTER TABLE identity.api_credentials
    ADD COLUMN ip_mode TEXT NOT NULL DEFAULT 'observe' CHECK (ip_mode IN ('observe', 'enforce'));

-- Distinct addresses seen outside a credential's list, with a hit counter, so a
-- noisy client costs one row (not one per request). Only a caller that already
-- proved it holds the secret reaches this table, which bounds who can add rows.
-- Same RLS model as api_credentials: tenant_isolation for console reads,
-- system_access for the verification path that writes before a tenant is known.
CREATE TABLE identity.api_credential_ip_events (
    credential_id UUID NOT NULL REFERENCES identity.api_credentials (id) ON DELETE CASCADE,
    tenant_id     UUID NOT NULL REFERENCES identity.tenants (id),
    ip            TEXT NOT NULL,
    outcome       TEXT NOT NULL CHECK (outcome IN ('observed', 'rejected')),
    hits          BIGINT NOT NULL DEFAULT 1,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (credential_id, ip, outcome)
);
CREATE INDEX api_credential_ip_events_recent_idx
    ON identity.api_credential_ip_events (tenant_id, credential_id, last_seen_at DESC);

ALTER TABLE identity.api_credential_ip_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE identity.api_credential_ip_events FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON identity.api_credential_ip_events
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_access ON identity.api_credential_ip_events
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

-- +goose Down
DROP TABLE IF EXISTS identity.api_credential_ip_events;
ALTER TABLE identity.api_credentials DROP COLUMN IF EXISTS ip_mode;
