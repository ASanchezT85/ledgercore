-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Customer funds across providers (ADR-020 §6).
--
-- ledgers.loss_allocation: how a provider's loss is shared among the holders,
-- pro_rata_pool or by_provider. There is NO default on purpose: which rule
-- applies is a legal question, so NULL (never configured) is a state the API
-- reports and acts on (409 loss_allocation_not_configured on the owner matrix),
-- not something filled in for the tenant.
ALTER TABLE ledgers
    ADD COLUMN loss_allocation TEXT
        CONSTRAINT ledgers_loss_allocation_valid CHECK (loss_allocation IN ('pro_rata_pool', 'by_provider'));

COMMENT ON COLUMN ledgers.loss_allocation IS
    'ADR-020: pro_rata_pool or by_provider; NULL until the tenant configures it (no default).';

-- +goose Down
ALTER TABLE ledgers DROP COLUMN loss_allocation;
