-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Custody balances and settlement batches (ADR-011).
--
-- Both raise discrepancies that no run produced, so a discrepancy now names
-- its source directly and run_id becomes optional. The backfill reads the
-- run of every existing row; the owner running this is subject to FORCE ROW
-- LEVEL SECURITY with no app.tenant_id set, so RLS is lifted on the two
-- tables for this transaction only, as in ledger-core 0011.
ALTER TABLE recon.discrepancies       NO FORCE ROW LEVEL SECURITY;
ALTER TABLE recon.reconciliation_runs NO FORCE ROW LEVEL SECURITY;

ALTER TABLE recon.discrepancies ADD COLUMN source_id UUID NULL REFERENCES recon.sources (id);
UPDATE recon.discrepancies d SET source_id = r.source_id
FROM recon.reconciliation_runs r WHERE r.id = d.run_id;
ALTER TABLE recon.discrepancies
    ALTER COLUMN source_id SET NOT NULL,
    ALTER COLUMN run_id DROP NOT NULL,
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate',
        'balance_mismatch', 'settlement_mismatch'));
CREATE INDEX discrepancies_source_idx ON recon.discrepancies (tenant_id, source_id);

ALTER TABLE recon.discrepancies       FORCE ROW LEVEL SECURITY;
ALTER TABLE recon.reconciliation_runs FORCE ROW LEVEL SECURITY;

-- custody_balances: what the custodian (bank, PSP) says it holds for us on
-- one ledger account at as_of, next to the balance the posting mirror gives
-- for the same account and cut-off (debits − credits). Append-only: a
-- snapshot is evidence, a correction is a new snapshot.
CREATE TABLE recon.custody_balances (
    id             UUID PRIMARY KEY,
    tenant_id      UUID NOT NULL,
    source_id      UUID NOT NULL REFERENCES recon.sources (id),
    account_id     UUID NOT NULL,
    asset          VARCHAR(12) NOT NULL,
    as_of          TIMESTAMPTZ NOT NULL,
    reported       BIGINT NOT NULL,
    ledger         BIGINT NOT NULL,
    discrepancy_id UUID NULL REFERENCES recon.discrepancies (id),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((reported = ledger) = (discrepancy_id IS NULL))
);
ALTER TABLE recon.custody_balances ENABLE ROW LEVEL SECURITY;
ALTER TABLE recon.custody_balances FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON recon.custody_balances
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);
CREATE INDEX custody_balances_source_idx ON recon.custody_balances (tenant_id, source_id, created_at);

-- +goose StatementBegin
CREATE FUNCTION recon.custody_balances_append_only() RETURNS trigger
LANGUAGE plpgsql SET search_path = recon, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'custody_balances is append-only: record a new snapshot instead';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER custody_balances_no_update
    BEFORE UPDATE ON recon.custody_balances
    FOR EACH ROW EXECUTE FUNCTION recon.custody_balances_append_only();

-- settlement_batches: a PSP settlement report (gross captured, fees, net
-- paid out). A batch is open until the payout shows up on the source's
-- statement, then settled or mismatched, both final. captured is the sum of
-- the ledger captures tagged with the batch (metadata_key = batch_ref) on
-- the clearing account, as of the last evaluation.
CREATE TABLE recon.settlement_batches (
    id                 UUID PRIMARY KEY,
    tenant_id          UUID NOT NULL,
    source_id          UUID NOT NULL REFERENCES recon.sources (id),
    batch_ref          VARCHAR(255) NOT NULL,
    account_id         UUID NOT NULL,
    metadata_key       VARCHAR(64) NOT NULL,
    asset              VARCHAR(12) NOT NULL,
    gross              BIGINT NOT NULL CHECK (gross >= 0),
    fees               BIGINT NOT NULL CHECK (fees >= 0 AND fees <= gross),
    net                BIGINT GENERATED ALWAYS AS (gross - fees) STORED,
    status             VARCHAR(16) NOT NULL DEFAULT 'open'
                       CHECK (status IN ('open', 'settled', 'mismatched')),
    captured           BIGINT NULL,
    payout_external_id UUID NULL REFERENCES recon.external_transactions (id),
    discrepancy_id     UUID NULL REFERENCES recon.discrepancies (id),
    evaluated_at       TIMESTAMPTZ NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (source_id, batch_ref),
    CHECK ((status = 'mismatched') = (discrepancy_id IS NOT NULL)),
    CHECK (status = 'open' OR evaluated_at IS NOT NULL)
);
ALTER TABLE recon.settlement_batches ENABLE ROW LEVEL SECURITY;
ALTER TABLE recon.settlement_batches FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON recon.settlement_batches
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);
CREATE INDEX settlement_batches_open_idx ON recon.settlement_batches (tenant_id, source_id)
    WHERE status = 'open';

-- +goose Down
DROP TABLE IF EXISTS recon.settlement_batches;
DROP TABLE IF EXISTS recon.custody_balances;
DROP FUNCTION IF EXISTS recon.custody_balances_append_only();
DROP INDEX IF EXISTS recon.discrepancies_source_idx;
ALTER TABLE recon.discrepancies
    DROP CONSTRAINT discrepancies_kind_check,
    ADD CONSTRAINT discrepancies_kind_check CHECK (kind IN (
        'missing_internal', 'missing_external', 'amount_mismatch', 'duplicate')),
    ALTER COLUMN run_id SET NOT NULL,
    DROP COLUMN IF EXISTS source_id;
