-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Inbox of provider callbacks with deduplication. A source sees each provider
-- event id once (UNIQUE): a redelivery with the same canonical payload only
-- bumps duplicates, the same id with another payload is refused by the app
-- (payload_hash differs). A "transaction" callback becomes a statement row of
-- its source (external_id), ready for the next run like an imported one.
CREATE TABLE recon.provider_callbacks (
    id                UUID PRIMARY KEY,
    tenant_id         UUID NOT NULL,
    source_id         UUID NOT NULL REFERENCES recon.sources (id),
    event_id          VARCHAR(255) NOT NULL,
    event_type        VARCHAR(64) NOT NULL CHECK (event_type ~ '^[a-z0-9._-]{1,64}$'),
    occurred_at       TIMESTAMPTZ NOT NULL,
    data              JSONB NOT NULL,
    payload_hash      CHAR(64) NOT NULL,
    status            VARCHAR(16) NOT NULL CHECK (status IN ('processed', 'ignored')),
    external_id       UUID NULL REFERENCES recon.external_transactions (id),
    duplicates        INTEGER NOT NULL DEFAULT 0 CHECK (duplicates >= 0),
    last_duplicate_at TIMESTAMPTZ NULL,
    received_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (source_id, event_id),
    CHECK ((status = 'processed') = (external_id IS NOT NULL)),
    CHECK ((duplicates = 0) = (last_duplicate_at IS NULL))
);
ALTER TABLE recon.provider_callbacks ENABLE ROW LEVEL SECURITY;
ALTER TABLE recon.provider_callbacks FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON recon.provider_callbacks
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);
CREATE INDEX provider_callbacks_source_idx ON recon.provider_callbacks (tenant_id, source_id, received_at);

-- Only the duplicate counter may change: the event itself is evidence.
-- +goose StatementBegin
CREATE FUNCTION recon.provider_callbacks_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = recon, pg_temp AS $$
BEGIN
    IF (NEW.id, NEW.tenant_id, NEW.source_id, NEW.event_id, NEW.event_type, NEW.occurred_at,
        NEW.data, NEW.payload_hash, NEW.status, NEW.external_id, NEW.received_at)
       IS DISTINCT FROM
       (OLD.id, OLD.tenant_id, OLD.source_id, OLD.event_id, OLD.event_type, OLD.occurred_at,
        OLD.data, OLD.payload_hash, OLD.status, OLD.external_id, OLD.received_at) THEN
        RAISE EXCEPTION 'provider_callbacks: only duplicates and last_duplicate_at may change';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER provider_callbacks_guard
    BEFORE UPDATE ON recon.provider_callbacks
    FOR EACH ROW EXECUTE FUNCTION recon.provider_callbacks_guard();

-- +goose Down
DROP TABLE IF EXISTS recon.provider_callbacks;
DROP FUNCTION IF EXISTS recon.provider_callbacks_guard();
