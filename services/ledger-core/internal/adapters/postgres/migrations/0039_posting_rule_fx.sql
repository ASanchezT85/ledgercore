-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Converting posting rules (ADR-028).
--
--   posting_rules.fx           {"account_id": uuid} or {"account": role}: the
--                              conversion account of a rule that books a
--                              posting group citing the event's quote. NULL
--                              for every other rule.
--   posting_events.posting_group_id
--                              the group such an event booked;
--                              transaction_id is its first member. NULL for
--                              events booked as one transaction.
--
-- ADD COLUMN without a default fires no UPDATE trigger, so the immutability
-- triggers stay as they are.
ALTER TABLE posting_rules
    ADD COLUMN fx JSONB CHECK (fx IS NULL OR jsonb_typeof(fx) = 'object');

ALTER TABLE posting_events
    ADD COLUMN posting_group_id UUID REFERENCES posting_groups (id);

-- +goose Down
ALTER TABLE posting_events DROP COLUMN posting_group_id;
ALTER TABLE posting_rules DROP COLUMN fx;
