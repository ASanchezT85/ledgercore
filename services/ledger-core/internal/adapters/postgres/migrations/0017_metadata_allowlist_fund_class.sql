-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Per-ledger metadata allowlist and per-account fund class
-- (docs/metadata-y-cobertura.md).
--
-- metadata_*_keys: the metadata keys a ledger accepts on new transactions and
-- holds, and on new accounts. NULL means "no allowlist configured": any key is
-- accepted (values still have to be scalars within the size limits and free
-- of obvious PII, which the API checks for every ledger). An empty array
-- accepts no key at all. Existing ledgers stay NULL, so nothing that works
-- today starts failing.
ALTER TABLE ledgers
    ADD COLUMN metadata_transaction_keys TEXT[],
    ADD COLUMN metadata_account_keys     TEXT[];

COMMENT ON COLUMN ledgers.metadata_transaction_keys IS
    'Metadata keys accepted on new transactions and holds of the ledger. NULL: any key.';
COMMENT ON COLUMN ledgers.metadata_account_keys IS
    'Metadata keys accepted on new accounts of the ledger. NULL: any key.';

-- fund_class: whose money an account holds. customer = funds owed to or held
-- for customers; own = the operator's own money. The coverage report compares
-- customer-class assets against customer-class liabilities.
--
-- Existing accounts get the same default as new ones (domain.DefaultFundClass):
-- liabilities are customer, everything else is own. It is the conservative
-- side: every obligation counts as owed to customers until an operator says
-- otherwise, while no asset counts as backing them until an operator marks
-- it, so coverage can only be under-reported, never over-reported.
ALTER TABLE accounts
    ADD COLUMN fund_class TEXT NOT NULL DEFAULT 'own'
        CONSTRAINT accounts_fund_class_check CHECK (fund_class IN ('customer', 'own'));

UPDATE accounts SET fund_class = 'customer' WHERE type = 'liability';

COMMENT ON COLUMN accounts.fund_class IS
    'customer (funds held for customers) or own (the operator''s money). Only asset and liability accounts enter the coverage report.';

-- +goose Down
ALTER TABLE accounts DROP COLUMN fund_class;
ALTER TABLE ledgers
    DROP COLUMN metadata_account_keys,
    DROP COLUMN metadata_transaction_keys;
