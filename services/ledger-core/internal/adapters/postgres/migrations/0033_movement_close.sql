-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Staged movements, step 3 (ADR-019, roadmap 6.36): the close and the stage
-- `correct`. The close itself needs no new column (0027 already has closed_at
-- and transit_residual); this migration only
--
--   - lets a transaction be written at stage `correct`, the write that brings
--     the transit residual of a closed movement back to zero (holds never take
--     it: a close releases the movement's holds);
--   - pins the shape of transit_residual: NULL, or a non-empty array of
--     {asset, amount}. "No residual" is always NULL, never [] (I-14).

ALTER TABLE transactions
    DROP CONSTRAINT transactions_movement_stage_check,
    ADD CONSTRAINT transactions_movement_stage_check
        CHECK ((movement_id IS NULL) = (movement_stage IS NULL)
               AND (movement_stage IS NULL OR movement_stage IN ('authorize', 'capture', 'dispatch', 'complete', 'fail', 'correct')));

COMMENT ON COLUMN transactions.movement_stage IS 'ADR-019: the stage the transaction was written in (authorize, capture, dispatch, complete, fail, correct). Immutable; covered by entry_hash (v6).';

ALTER TABLE movements
    ADD CONSTRAINT movements_residual_shape
        CHECK (transit_residual IS NULL
               OR (jsonb_typeof(transit_residual) = 'array' AND jsonb_array_length(transit_residual) > 0));

-- +goose Down
ALTER TABLE movements DROP CONSTRAINT IF EXISTS movements_residual_shape;

ALTER TABLE transactions
    DROP CONSTRAINT transactions_movement_stage_check,
    ADD CONSTRAINT transactions_movement_stage_check
        CHECK ((movement_id IS NULL) = (movement_stage IS NULL)
               AND (movement_stage IS NULL OR movement_stage IN ('authorize', 'capture', 'dispatch', 'complete', 'fail')));

COMMENT ON COLUMN transactions.movement_stage IS 'ADR-019: the stage the transaction was written in (authorize, capture, dispatch, complete, fail). Immutable; covered by entry_hash (v6).';
