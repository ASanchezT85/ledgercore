-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Movement transit residuals (ADR-019 section 4). ledger.movement.closed with a
-- non-empty transit_residual opens an exception of this kind on the tenant's
-- system source, high by default; ledger.movement.transit_cleared resolves it.
-- details.key is the movement id. A movement holds at most one residual in its
-- life, so the unique index spans every status: it keeps redeliveries and
-- out-of-order events from opening a second exception.
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch', 'provider_backing_break',
        'movement_transit_residual'));

CREATE UNIQUE INDEX discrepancies_movement_residual_idx
    ON recon.discrepancies (tenant_id, (details->>'key'))
    WHERE kind = 'movement_transit_residual';

-- +goose Down
DROP INDEX recon.discrepancies_movement_residual_idx;
DELETE FROM recon.discrepancies WHERE kind = 'movement_transit_residual';
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch', 'provider_backing_break'));
