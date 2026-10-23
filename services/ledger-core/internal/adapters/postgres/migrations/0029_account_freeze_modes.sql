-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Freeze modes, reason and case reference (roadmap 6.17). A frozen account
-- refuses every posting (all), only its DEBIT postings (debits) or only its
-- CREDIT postings (credits); reason and case_ref say why. All three are NULL
-- unless the account is frozen. Rows frozen before this migration are all,
-- which is what they always did.
--
-- The history of each change is in audit_log (account.freeze,
-- account.unfreeze, or account.update for a bare PATCH of status).

ALTER TABLE accounts
    ADD COLUMN freeze_mode     TEXT,
    ADD COLUMN freeze_reason   TEXT,
    ADD COLUMN freeze_case_ref TEXT,
    ADD CONSTRAINT accounts_freeze_mode_valid CHECK (freeze_mode IN ('all', 'debits', 'credits')),
    ADD CONSTRAINT accounts_freeze_only_when_frozen CHECK (
        status = 'frozen' OR (freeze_mode IS NULL AND freeze_reason IS NULL AND freeze_case_ref IS NULL));

UPDATE accounts SET freeze_mode = 'all' WHERE status = 'frozen';

COMMENT ON COLUMN accounts.freeze_mode IS
    'Which postings a frozen account refuses: all, debits or credits (6.17). NULL unless status = frozen.';

-- +goose Down
ALTER TABLE accounts
    DROP CONSTRAINT IF EXISTS accounts_freeze_only_when_frozen,
    DROP CONSTRAINT IF EXISTS accounts_freeze_mode_valid,
    DROP COLUMN IF EXISTS freeze_case_ref,
    DROP COLUMN IF EXISTS freeze_reason,
    DROP COLUMN IF EXISTS freeze_mode;
