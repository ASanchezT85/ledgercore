-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Accounts form a tree by path: "assets:cash:usd" is a child of "assets:cash"
-- and of "assets". An account with descendants is an aggregate: it cannot
-- receive postings or holds, and its balance is the sum of its subtree.
--
-- The descendants of P are exactly the paths in the byte range
-- [P || ':', P || ';') — ';' is the byte after ':' — but only under the "C"
-- collation; a linguistic collation may order punctuation differently. This
-- index makes that range scan (used on every posting and on every balance read
-- of a parent) an index lookup instead of a scan of the ledger's accounts.
CREATE INDEX accounts_ledger_path_c_idx ON accounts (ledger_id, path COLLATE "C");

-- +goose Down
DROP INDEX IF EXISTS accounts_ledger_path_c_idx;
