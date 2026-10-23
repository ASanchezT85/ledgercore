-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Provider backing breaks (ADR-020 section 2). The ledger publishes
-- ledger.provider_backing.broken when customer funds are not backed (a
-- ledger-level shortfall, or a provider with negative customer custody); each
-- opens an exception of this kind on the tenant's system source, critical by
-- default. details.key identifies the break (ledger|kind|provider|asset); the
-- partial unique index keeps one unresolved exception per break.
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch', 'provider_backing_break'));

CREATE UNIQUE INDEX discrepancies_backing_open_idx
    ON recon.discrepancies (tenant_id, (details->>'key'))
    WHERE kind = 'provider_backing_break' AND status <> 'resolved';

-- +goose Down
DROP INDEX recon.discrepancies_backing_open_idx;
DELETE FROM recon.discrepancies WHERE kind = 'provider_backing_break';
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch'));
