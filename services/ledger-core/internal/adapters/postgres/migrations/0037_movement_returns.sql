-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Staged movements, step 6 (ADR-019 §5, §6, roadmap 6.36): a movement's
-- figures add those of its returns, found by parent_movement_id (0027).
CREATE INDEX movements_parent_idx ON movements (parent_movement_id) WHERE parent_movement_id IS NOT NULL;

-- +goose Down
DROP INDEX movements_parent_idx;
