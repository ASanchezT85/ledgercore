-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- A transaction never crosses ledgers, enforced by PostgreSQL itself.
--
-- Until now only the application checked that every posting's account lives
-- in the transaction's ledger (lockPostingAccounts). A direct SQL write, or a
-- bug in that check, could attach a posting to an account of another ledger
-- and silently move value between two charts of accounts that are supposed to
-- be isolated.
--
-- Mechanism: postings get a denormalized ledger_id and two composite foreign
-- keys that both have to hold on every row:
--   (transaction_id, ledger_id) -> transactions (id, ledger_id)
--   (account_id,     ledger_id) -> accounts     (id, ledger_id)
-- A single ledger_id cannot match two different ledgers, so the account and
-- the transaction of a posting are forced into the same one. A plain foreign
-- key is checked on every insert, cannot be bypassed by the session and costs
-- an index lookup, where a trigger would have needed its own search_path and
-- maintenance-hatch care. Postings are append-only, so the copied value can
-- never drift from its source.
--
-- Existing data: the migration refuses to run if any posting already crosses
-- ledgers, and names the count; the API has always rejected such writes, so
-- none are expected. The backfill updates postings, so the append-only and
-- balance guards on that table are disabled for this one statement (ALTER
-- TABLE holds an ACCESS EXCLUSIVE lock until COMMIT, so no other session can
-- write in that window). Row-level security is lifted for the same window
-- because the owner running migrations is subject to FORCE ROW LEVEL SECURITY
-- and, with no app.tenant_id set, would otherwise see zero rows and backfill
-- nothing.

ALTER TABLE accounts     NO FORCE ROW LEVEL SECURITY;
ALTER TABLE transactions NO FORCE ROW LEVEL SECURITY;
ALTER TABLE postings     NO FORCE ROW LEVEL SECURITY;

-- +goose StatementBegin
DO $$
DECLARE
    v_bad bigint;
BEGIN
    SELECT count(*) INTO v_bad
    FROM postings p
    JOIN transactions t ON t.id = p.transaction_id
    JOIN accounts a     ON a.id = p.account_id
    WHERE a.ledger_id <> t.ledger_id;
    IF v_bad > 0 THEN
        RAISE EXCEPTION '0011_postings_same_ledger: % posting(s) belong to an account of another ledger than their transaction; repair them before migrating', v_bad;
    END IF;
END;
$$;
-- +goose StatementEnd

ALTER TABLE accounts     ADD CONSTRAINT accounts_id_ledger_key     UNIQUE (id, ledger_id);
ALTER TABLE transactions ADD CONSTRAINT transactions_id_ledger_key UNIQUE (id, ledger_id);

ALTER TABLE postings ADD COLUMN ledger_id UUID;

ALTER TABLE postings DISABLE TRIGGER postings_append_only;
ALTER TABLE postings DISABLE TRIGGER postings_balance_guard;
UPDATE postings p SET ledger_id = t.ledger_id FROM transactions t WHERE t.id = p.transaction_id;
ALTER TABLE postings ENABLE TRIGGER postings_append_only;
ALTER TABLE postings ENABLE TRIGGER postings_balance_guard;

ALTER TABLE postings ALTER COLUMN ledger_id SET NOT NULL;
ALTER TABLE postings
    ADD CONSTRAINT postings_transaction_ledger_fkey
        FOREIGN KEY (transaction_id, ledger_id) REFERENCES transactions (id, ledger_id),
    ADD CONSTRAINT postings_account_ledger_fkey
        FOREIGN KEY (account_id, ledger_id) REFERENCES accounts (id, ledger_id);

COMMENT ON COLUMN postings.ledger_id IS
    'Ledger of the posting, copied from its transaction. The composite foreign keys to transactions and accounts force both into this ledger.';

ALTER TABLE accounts     FORCE ROW LEVEL SECURITY;
ALTER TABLE transactions FORCE ROW LEVEL SECURITY;
ALTER TABLE postings     FORCE ROW LEVEL SECURITY;

-- +goose Down
ALTER TABLE postings DROP CONSTRAINT IF EXISTS postings_account_ledger_fkey;
ALTER TABLE postings DROP CONSTRAINT IF EXISTS postings_transaction_ledger_fkey;
ALTER TABLE postings DROP COLUMN IF EXISTS ledger_id;
ALTER TABLE transactions DROP CONSTRAINT IF EXISTS transactions_id_ledger_key;
ALTER TABLE accounts DROP CONSTRAINT IF EXISTS accounts_id_ledger_key;
