-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Staged movements, step 5 (ADR-019 §8, roadmap 6.36): age of open movements.
--
--   ledgers.stale_movement_after
--               how long a movement may stay open (not terminal) before it is
--               stale. NULL (the default) turns the check off.
--   movements.stale_at
--               when the sweeper found the movement stale and emitted
--               ledger.movement.stale. Set once: the sweeper only picks
--               movements where it is NULL, so the event goes out once per
--               movement.
--
-- Like due_holds() (0023), the sweeper finds the due movements across tenants
-- through due_stale_movements(), a SECURITY DEFINER function owned by
-- ledgercore_maint (infra/postgres/migrate/grants.sql) that returns ids only;
-- marking each one runs in its tenant's transaction.

ALTER TABLE ledgers
    ADD COLUMN stale_movement_after INTERVAL
        CONSTRAINT ledgers_stale_movement_after_positive CHECK (stale_movement_after > interval '0');

COMMENT ON COLUMN ledgers.stale_movement_after IS
    'ADR-019 §8: age after which an open movement is stale (ledger.movement.stale); NULL = off.';

ALTER TABLE movements ADD COLUMN stale_at TIMESTAMPTZ;

COMMENT ON COLUMN movements.stale_at IS
    'ADR-019 §8: when the sweeper emitted ledger.movement.stale for the movement; set once.';
COMMENT ON TABLE movements IS 'Staged movements (ADR-019): one operation of a tenant in one ledger, from open to a terminal status. Only status, last_stage_at, closed_at, transit_residual and stale_at change.';

-- Read-only, role-gated: true only inside due_stale_movements().
CREATE POLICY maintenance_read ON movements FOR SELECT
    USING (current_user = 'ledgercore_maint');
CREATE POLICY maintenance_read ON ledgers FOR SELECT
    USING (current_user = 'ledgercore_maint');

-- +goose StatementBegin
CREATE FUNCTION due_stale_movements(p_now timestamptz, p_limit int)
RETURNS TABLE (tenant_id uuid, id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = ledger, pg_temp AS $$
    SELECT m.tenant_id, m.id
    FROM movements m
    JOIN ledgers l ON l.id = m.ledger_id
    WHERE m.closed_at IS NULL AND m.stale_at IS NULL
      AND l.stale_movement_after IS NOT NULL
      AND m.opened_at + l.stale_movement_after <= p_now
    ORDER BY m.opened_at, m.id
    LIMIT p_limit
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION due_stale_movements(timestamptz, int) IS
    'ADR-019 §8: sanctioned cross-tenant listing of open movements past their ledger''s stale_movement_after, for the stale sweeper. Owned by ledgercore_maint (SECURITY DEFINER); returns ids only.';

-- +goose Down
DROP FUNCTION due_stale_movements(timestamptz, int);
DROP POLICY maintenance_read ON ledgers;
DROP POLICY maintenance_read ON movements;
COMMENT ON TABLE movements IS 'Staged movements (ADR-019): one operation of a tenant in one ledger, from open to a terminal status. Only status, last_stage_at, closed_at and transit_residual change.';
ALTER TABLE movements DROP COLUMN stale_at;
ALTER TABLE ledgers DROP COLUMN stale_movement_after;
