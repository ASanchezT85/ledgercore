-- +goose Up
-- Chargebacks and refunds as lines of a settlement batch (6.13, ADR-011).
-- net = gross - fees - chargebacks - refunds; reversed is the ledger side
-- (credits of linked reversals tagged with the batch) at the last evaluation.
-- reverses_id on the mirror carries the link of a (partial) reversal to its
-- original; rows mirrored before this migration keep NULL and never count.
ALTER TABLE recon.ledger_entries_mirror ADD COLUMN reverses_id UUID NULL;

ALTER TABLE recon.settlement_batches
    ADD COLUMN chargebacks BIGINT NOT NULL DEFAULT 0 CHECK (chargebacks >= 0),
    ADD COLUMN refunds     BIGINT NOT NULL DEFAULT 0 CHECK (refunds >= 0),
    ADD COLUMN reversed    BIGINT NULL,
    DROP COLUMN net;
ALTER TABLE recon.settlement_batches
    ADD COLUMN net BIGINT GENERATED ALWAYS AS (gross - fees - chargebacks - refunds) STORED,
    ADD CONSTRAINT settlement_batches_deductions_check CHECK (fees + chargebacks + refunds <= gross);

-- +goose Down
ALTER TABLE recon.settlement_batches
    DROP CONSTRAINT IF EXISTS settlement_batches_deductions_check,
    DROP COLUMN net,
    DROP COLUMN reversed,
    DROP COLUMN refunds,
    DROP COLUMN chargebacks;
ALTER TABLE recon.settlement_batches
    ADD COLUMN net BIGINT GENERATED ALWAYS AS (gross - fees) STORED;
ALTER TABLE recon.ledger_entries_mirror DROP COLUMN IF EXISTS reverses_id;
