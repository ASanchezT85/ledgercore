-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Step-up per ledger (ADR-030).
--
--   ledgers.step_up_thresholds  {"<asset>": <minor units>, ...}: a console
--                               user must hold a fresh TOTP elevation to post
--                               a transaction whose gross amount in that asset
--                               reaches the threshold. '{}' (the default) is
--                               off.
ALTER TABLE ledgers
    ADD COLUMN step_up_thresholds JSONB NOT NULL DEFAULT '{}'
        CONSTRAINT ledgers_step_up_thresholds_object CHECK (jsonb_typeof(step_up_thresholds) = 'object');

-- +goose Down
ALTER TABLE ledgers DROP COLUMN step_up_thresholds;
