-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Maker-checker never writes drafts (ADR-009). An adjustment
-- (adjusts_period_id) is written posted, in one step, by executing its
-- approved request; it is never a draft. transactions_require_approval (0018)
-- already demands an executed request, but a writer that marks a request
-- executed by hand could still insert a draft adjustment. This CHECK closes
-- that for every writer.
--
-- NOT VALID: rows already in the table are not re-checked. Only a draft
-- adjustment written between 0016 and 0018 could fail. It can still be
-- posted or discarded, because the new status passes the CHECK. Every row
-- inserted or updated from here on is checked.
ALTER TABLE transactions
    ADD CONSTRAINT transactions_adjustment_not_draft
        CHECK (adjusts_period_id IS NULL OR status <> 'draft') NOT VALID;

COMMENT ON CONSTRAINT transactions_adjustment_not_draft ON transactions IS
    'ADR-009: an adjustment is written posted by executing its approved request, never as a draft.';

-- +goose Down
ALTER TABLE transactions DROP CONSTRAINT transactions_adjustment_not_draft;
