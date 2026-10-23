-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Reconciliation exceptions: a discrepancy gets a severity, an owner, an SLA
-- deadline (due_at) and the time it was resolved, so its age and whether it
-- breached its SLA can be read off the row. The SLA table lives in
-- domain.SLA (critical 4h, high 24h, medium 72h, low 7d) and is repeated in
-- the backfill below; the app always writes due_at, the database only checks
-- it is not before created_at.
--
-- The backfill runs as the owner, which FORCE ROW LEVEL SECURITY would leave
-- with zero visible rows (no app.tenant_id is set), so RLS is lifted on the
-- two tables it reads for this transaction only, as in ledger-core 0011.
ALTER TABLE recon.discrepancies NO FORCE ROW LEVEL SECURITY;
ALTER TABLE recon.audit_log     NO FORCE ROW LEVEL SECURITY;

ALTER TABLE recon.discrepancies
    ADD COLUMN severity    VARCHAR(16) NOT NULL DEFAULT 'medium'
                           CHECK (severity IN ('low', 'medium', 'high', 'critical')),
    ADD COLUMN owner       VARCHAR(128) NULL
                           CHECK (owner ~ '^[A-Za-z0-9._:-]{1,128}$'),
    ADD COLUMN due_at      TIMESTAMPTZ NULL,
    ADD COLUMN resolved_at TIMESTAMPTZ NULL;

UPDATE recon.discrepancies
SET severity = CASE WHEN kind IN ('amount_mismatch', 'duplicate') THEN 'high' ELSE 'medium' END;

UPDATE recon.discrepancies
SET due_at = created_at + CASE severity
        WHEN 'critical' THEN interval '4 hours'
        WHEN 'high'     THEN interval '24 hours'
        WHEN 'low'      THEN interval '7 days'
        ELSE interval '72 hours'
    END;

-- Resolved rows take the time of their last audited move to resolved; rows
-- resolved before the audit log existed (0003) fall back to created_at.
UPDATE recon.discrepancies d
SET resolved_at = COALESCE((
        SELECT max(a.occurred_at) FROM recon.audit_log a
        WHERE a.tenant_id = d.tenant_id
          AND a.action = 'discrepancy.update'
          AND a.resource_id = d.id::text
          AND a.after ->> 'status' = 'resolved'
    ), d.created_at)
WHERE status = 'resolved';

ALTER TABLE recon.discrepancies
    ALTER COLUMN due_at SET NOT NULL,
    ADD CONSTRAINT discrepancies_due_after_created CHECK (due_at >= created_at),
    ADD CONSTRAINT discrepancies_resolved_at_iff_resolved
        CHECK ((status = 'resolved') = (resolved_at IS NOT NULL));

-- The overdue queue: unresolved exceptions by deadline.
CREATE INDEX discrepancies_due_idx ON recon.discrepancies (tenant_id, due_at)
    WHERE status <> 'resolved';

ALTER TABLE recon.discrepancies FORCE ROW LEVEL SECURITY;
ALTER TABLE recon.audit_log     FORCE ROW LEVEL SECURITY;

-- +goose Down
DROP INDEX IF EXISTS recon.discrepancies_due_idx;
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT IF EXISTS discrepancies_resolved_at_iff_resolved,
    DROP CONSTRAINT IF EXISTS discrepancies_due_after_created,
    DROP COLUMN IF EXISTS resolved_at,
    DROP COLUMN IF EXISTS due_at,
    DROP COLUMN IF EXISTS owner,
    DROP COLUMN IF EXISTS severity;
