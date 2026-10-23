-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Computed amounts of a posting rule (ADR-027): [{"name", "each", "op", "of",
-- "factor", "rounding"}, ...], evaluated in order before the lines. Existing
-- rules get [] and evaluate as before. Lines may now also carry "each",
-- "signed" and a negative account; the lines column is unchanged.
-- ADD COLUMN with a constant default fires no UPDATE trigger, so the
-- immutability trigger stays as it is.
ALTER TABLE posting_rules
    ADD COLUMN computed JSONB NOT NULL DEFAULT '[]'
        CHECK (jsonb_typeof(computed) = 'array');

-- +goose Down
ALTER TABLE posting_rules DROP COLUMN computed;
