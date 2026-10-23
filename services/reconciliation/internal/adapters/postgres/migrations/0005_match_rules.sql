-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Versioned match rules and 1:N / N:1 matches (ADR-010).
--
-- match_rules: one immutable row per (source, version). A trigger refuses
-- UPDATE for every role; DELETE stays possible so a tenant purge can remove
-- the rows. A source without rules runs the built-in v1 rule (version 0,
-- never stored).
CREATE TABLE recon.match_rules (
    id               UUID PRIMARY KEY,
    tenant_id        UUID NOT NULL,
    source_id        UUID NOT NULL REFERENCES recon.sources (id),
    version          INTEGER NOT NULL CHECK (version >= 1),
    cardinality      VARCHAR(16) NOT NULL
                     CHECK (cardinality IN ('one_to_one', 'one_to_many', 'many_to_one')),
    group_by         VARCHAR(16) NOT NULL CHECK (group_by IN ('reference', 'metadata')),
    metadata_key     VARCHAR(64) NULL,
    account_id       UUID NULL,
    amount_tolerance BIGINT NOT NULL DEFAULT 0 CHECK (amount_tolerance >= 0),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (source_id, version),
    CHECK ((group_by = 'metadata') = (metadata_key IS NOT NULL)),
    -- A sum over both legs of a transaction is meaningless: aggregate rules
    -- are scoped to one ledger account.
    CHECK (cardinality = 'one_to_one' OR account_id IS NOT NULL)
);
ALTER TABLE recon.match_rules ENABLE ROW LEVEL SECURITY;
ALTER TABLE recon.match_rules FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON recon.match_rules
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);

-- +goose StatementBegin
CREATE FUNCTION recon.match_rules_immutable() RETURNS trigger
LANGUAGE plpgsql SET search_path = recon, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'match_rules are immutable: create a new version instead';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER match_rules_no_update
    BEFORE UPDATE ON recon.match_rules
    FOR EACH ROW EXECUTE FUNCTION recon.match_rules_immutable();

-- matches: one row per pairing. Statement rows and mirror entries point to
-- it through match_id. run_id is NULL only for the 1:1 pairs backfilled
-- below, which predate this table.
CREATE TABLE recon.matches (
    id           UUID PRIMARY KEY,
    tenant_id    UUID NOT NULL,
    run_id       UUID NULL REFERENCES recon.reconciliation_runs (id),
    rule_id      UUID NULL REFERENCES recon.match_rules (id),
    rule_version INTEGER NOT NULL DEFAULT 0,
    cardinality  VARCHAR(16) NOT NULL
                 CHECK (cardinality IN ('one_to_one', 'one_to_many', 'many_to_one')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((rule_id IS NULL) = (rule_version = 0))
);
ALTER TABLE recon.matches ENABLE ROW LEVEL SECURITY;
ALTER TABLE recon.matches FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON recon.matches
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);
CREATE INDEX matches_run_idx ON recon.matches (tenant_id, run_id);

ALTER TABLE recon.reconciliation_runs
    ADD COLUMN rule_id      UUID NULL REFERENCES recon.match_rules (id),
    ADD COLUMN rule_version INTEGER NOT NULL DEFAULT 0,
    ADD CHECK ((rule_id IS NULL) = (rule_version = 0));

ALTER TABLE recon.external_transactions
    ADD COLUMN match_id UUID NULL REFERENCES recon.matches (id);

-- metadata: the transaction metadata from ledger.transaction.posted, for
-- group_by=metadata. Rows mirrored before this migration keep '{}'.
ALTER TABLE recon.ledger_entries_mirror
    ADD COLUMN metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN match_id UUID NULL REFERENCES recon.matches (id);
-- The candidate set of every run: the tenant's free entries.
CREATE INDEX mirror_free_idx ON recon.ledger_entries_mirror (tenant_id) WHERE match_id IS NULL;

-- Backfill the existing 1:1 pairs as matches (id = the statement row id) so
-- their mirror entries stop being candidates. The owner running this is
-- subject to FORCE ROW LEVEL SECURITY with no app.tenant_id set, so RLS is
-- lifted for this transaction, as in ledger-core 0011.
ALTER TABLE recon.external_transactions NO FORCE ROW LEVEL SECURITY;
ALTER TABLE recon.ledger_entries_mirror NO FORCE ROW LEVEL SECURITY;
ALTER TABLE recon.matches               NO FORCE ROW LEVEL SECURITY;

INSERT INTO recon.matches (id, tenant_id, run_id, rule_id, rule_version, cardinality)
SELECT id, tenant_id, NULL, NULL, 0, 'one_to_one'
FROM recon.external_transactions WHERE match_status = 'matched';

UPDATE recon.external_transactions SET match_id = id WHERE match_status = 'matched';

-- Before this migration nothing stopped two runs from pairing two statement
-- rows with one entry; the entry keeps the first pairing.
UPDATE recon.ledger_entries_mirror m
SET match_id = (
    SELECT e.id FROM recon.external_transactions e
    WHERE e.matched_entry_id = m.id AND e.match_status = 'matched'
    ORDER BY e.id LIMIT 1)
WHERE EXISTS (
    SELECT 1 FROM recon.external_transactions e
    WHERE e.matched_entry_id = m.id AND e.match_status = 'matched');

ALTER TABLE recon.external_transactions
    ADD CONSTRAINT external_tx_matched_iff_match
        CHECK ((match_status = 'matched') = (match_id IS NOT NULL));

ALTER TABLE recon.external_transactions FORCE ROW LEVEL SECURITY;
ALTER TABLE recon.ledger_entries_mirror FORCE ROW LEVEL SECURITY;
ALTER TABLE recon.matches               FORCE ROW LEVEL SECURITY;

-- +goose Down
ALTER TABLE recon.external_transactions DROP CONSTRAINT IF EXISTS external_tx_matched_iff_match;
DROP INDEX IF EXISTS recon.mirror_free_idx;
ALTER TABLE recon.ledger_entries_mirror DROP COLUMN IF EXISTS match_id, DROP COLUMN IF EXISTS metadata;
ALTER TABLE recon.external_transactions DROP COLUMN IF EXISTS match_id;
ALTER TABLE recon.reconciliation_runs DROP COLUMN IF EXISTS rule_version, DROP COLUMN IF EXISTS rule_id;
DROP TABLE IF EXISTS recon.matches;
DROP TABLE IF EXISTS recon.match_rules;
DROP FUNCTION IF EXISTS recon.match_rules_immutable();
