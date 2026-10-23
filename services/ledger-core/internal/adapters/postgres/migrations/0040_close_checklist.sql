-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Period close checklist (6.19, ADR-029).
--
--   accounts.suspense  marks an account that parks money not yet identified
--                      (unidentified deposits). The checklist reports the age
--                      of its balance. Changeable with PATCH, audited as
--                      account.update.
--
-- The checklist reads open movements, active holds and pending adjustment
-- requests by ledger; these partial indexes keep it off full scans.
ALTER TABLE accounts ADD COLUMN suspense BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN accounts.suspense IS
    '6.19: true marks an account that parks unidentified money; the period close checklist reports the age of its balance.';

CREATE INDEX adjustment_requests_open_idx ON adjustment_requests (ledger_id, effective_at)
    WHERE status IN ('pending', 'approved');
CREATE INDEX holds_ledger_active_idx ON holds (ledger_id, created_at) WHERE status = 'active';
CREATE INDEX movements_ledger_open_idx ON movements (ledger_id, opened_at) WHERE closed_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS movements_ledger_open_idx;
DROP INDEX IF EXISTS holds_ledger_active_idx;
DROP INDEX IF EXISTS adjustment_requests_open_idx;
ALTER TABLE accounts DROP COLUMN IF EXISTS suspense;
