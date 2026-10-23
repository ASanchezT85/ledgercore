-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Exact key/value lookups on transaction metadata (6.7): GET /v1/transactions,
-- /v1/statements and /v1/accounts/{id}/entries filter with `metadata @> {...}`,
-- which jsonb_path_ops serves. Metadata is string-valued, so containment is
-- exactly equality.
CREATE INDEX transactions_metadata_gin_idx ON transactions USING gin (metadata jsonb_path_ops);

-- +goose Down
DROP INDEX IF EXISTS transactions_metadata_gin_idx;
