-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Intercompany breaks (ADR-015, roadmap 6.22). The ledger checks the due
-- accounts of every ledger transfer on an interval and publishes
-- ledger.intercompany.checked with the transfers that do not eliminate per
-- asset; each opens an exception of this kind on the tenant's system source,
-- critical by default, and one that is no longer listed closes by itself.
-- details.key identifies the break (transfer|asset); the partial unique index
-- keeps one unresolved exception per break.
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch', 'provider_backing_break',
        'movement_transit_residual', 'movement_stale', 'intercompany_break'));

CREATE UNIQUE INDEX discrepancies_intercompany_open_idx
    ON recon.discrepancies (tenant_id, (details->>'key'))
    WHERE kind = 'intercompany_break' AND status <> 'resolved';

-- +goose Down
DROP INDEX recon.discrepancies_intercompany_open_idx;
DELETE FROM recon.discrepancies WHERE kind = 'intercompany_break';
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch', 'provider_backing_break',
        'movement_transit_residual', 'movement_stale'));
