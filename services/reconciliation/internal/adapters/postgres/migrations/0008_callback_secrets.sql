-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Per-source signing secret for public provider callbacks (ADR-017). Secrets
-- are stored only as AES-256-GCM "enc:v1:" blobs (AAD tenant_id:source_id),
-- never in plaintext. A rotation keeps the old blob in previous_secret until
-- previous_expires_at, so a provider can switch keys without losing events.
CREATE TABLE recon.callback_secrets (
    source_id           UUID PRIMARY KEY REFERENCES recon.sources (id),
    tenant_id           UUID NOT NULL,
    secret              TEXT NOT NULL CHECK (secret LIKE 'enc:v1:%'),
    previous_secret     TEXT NULL CHECK (previous_secret LIKE 'enc:v1:%'),
    previous_expires_at TIMESTAMPTZ NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    rotated_at          TIMESTAMPTZ NULL,
    CHECK ((previous_secret IS NULL) = (previous_expires_at IS NULL)),
    CHECK ((previous_secret IS NULL) = (rotated_at IS NULL))
);
ALTER TABLE recon.callback_secrets ENABLE ROW LEVEL SECURITY;
ALTER TABLE recon.callback_secrets FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON recon.callback_secrets
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);

-- +goose Down
DROP TABLE IF EXISTS recon.callback_secrets;
