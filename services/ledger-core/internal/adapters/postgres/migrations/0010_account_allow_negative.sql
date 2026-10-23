-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Per-account overdraft policy. When false, a posting that lowers the account
-- may not leave its available balance (posted net minus active holds) below
-- zero; the check runs in the same database transaction as the posting, after
-- the balance row is locked by the write.
--
-- Existing accounts get TRUE: they were created when nothing checked the
-- balance, so flipping them to strict would start rejecting flows that worked
-- yesterday. New accounts created through the API get a default by type
-- instead (see domain.DefaultAllowNegative): liabilities — customer wallets,
-- the money the ledger owes — default to FALSE.
ALTER TABLE accounts ADD COLUMN allow_negative BOOLEAN NOT NULL DEFAULT true;

COMMENT ON COLUMN accounts.allow_negative IS
    'When false, a posting may not leave the available balance (posted net minus held, signed by normal_balance) below zero. Existing rows default to true.';

-- +goose Down
ALTER TABLE accounts DROP COLUMN allow_negative;
