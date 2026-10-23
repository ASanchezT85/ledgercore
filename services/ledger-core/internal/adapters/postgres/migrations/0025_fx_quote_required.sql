-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Conversions outside posting groups (ADR-018).
--
-- ledgers.require_fx_quote: when true, a transaction that holds more than one
-- asset, and a transfer between ledgers that moves more than one, is refused
-- unless a quote prices it (fx_quote_required). Existing ledgers stay false, so
-- nothing that works today starts failing.
ALTER TABLE ledgers
    ADD COLUMN require_fx_quote BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN ledgers.require_fx_quote IS
    'ADR-018: true refuses a multi-asset transaction or ledger transfer that cites no FX quote.';

-- A transfer may cite the quote that priced its conversion, as a posting group
-- does (ADR-013). The conversion account is one of the accounts of either side.
ALTER TABLE ledger_transfers
    ADD COLUMN fx_quote_id   UUID REFERENCES fx_quotes (id),
    ADD COLUMN fx_account_id UUID REFERENCES accounts (id),
    ADD CONSTRAINT ledger_transfers_fx_complete CHECK ((fx_quote_id IS NULL) = (fx_account_id IS NULL));

CREATE INDEX ledger_transfers_fx_quote_idx ON ledger_transfers (fx_quote_id) WHERE fx_quote_id IS NOT NULL;

-- +goose Down
DROP INDEX ledger_transfers_fx_quote_idx;
ALTER TABLE ledger_transfers
    DROP CONSTRAINT ledger_transfers_fx_complete,
    DROP COLUMN fx_account_id,
    DROP COLUMN fx_quote_id;
ALTER TABLE ledgers DROP COLUMN require_fx_quote;
