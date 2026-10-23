-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Account liquidity (roadmap 6.27): whether a customer asset is cash that can
-- back what is owed now (liquid) or a claim that may take years to collect
-- (claim). The coverage report counts liquid customer assets as backing and
-- reports claims apart (customer_claims), so a claim against a failed provider
-- no longer shows as money in the bank.
--
-- Existing accounts are liquid: nothing that was backing customers stops
-- backing them until an operator marks an account as a claim. Only asset
-- accounts may be claims (domain.CheckLiquidity).
--
-- The history that GET /coverage?as_of= reads comes from audit_log, like
-- fund_class (see 0017 and 0026): every account.update row carries the
-- liquidity in force before the change.

ALTER TABLE accounts
    ADD COLUMN liquidity TEXT NOT NULL DEFAULT 'liquid',
    ADD CONSTRAINT accounts_liquidity_valid CHECK (liquidity IN ('liquid', 'claim'));

COMMENT ON COLUMN accounts.liquidity IS
    'liquid: cash that can back customer liabilities now. claim: a customer asset that may take years to collect; reported apart by coverage (6.27).';

-- +goose Down
ALTER TABLE accounts
    DROP CONSTRAINT IF EXISTS accounts_liquidity_valid,
    DROP COLUMN IF EXISTS liquidity;
