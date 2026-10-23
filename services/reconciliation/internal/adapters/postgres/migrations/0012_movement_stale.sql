-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Stale movements (ADR-019 section 8). ledger.movement.stale opens an exception
-- of this kind on the tenant's system source; the movement's
-- ledger.movement.closed resolves it. details.key is the movement id. The
-- ledger reports a movement stale at most once, so the unique index spans
-- every status, like movement_transit_residual.
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch', 'provider_backing_break',
        'movement_transit_residual', 'movement_stale'));

CREATE UNIQUE INDEX discrepancies_movement_stale_idx
    ON recon.discrepancies (tenant_id, (details->>'key'))
    WHERE kind = 'movement_stale';

-- +goose Down
DROP INDEX recon.discrepancies_movement_stale_idx;
DELETE FROM recon.discrepancies WHERE kind = 'movement_stale';
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch', 'provider_backing_break',
        'movement_transit_residual'));
