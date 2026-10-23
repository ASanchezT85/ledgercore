-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Journal sequence + hash chain per ledger (tamper evidence).
--
-- Every posted entry of a ledger gets:
--   journal_number  gap-free 1, 2, 3, ... per ledger, in posting order;
--   prev_hash       the entry_hash of journal_number - 1 (32 zero bytes for 1);
--   entry_hash      SHA-256 of entry_canonical(), which covers prev_hash.
-- Changing any hashed field of an entry, deleting one or reordering them breaks
-- the chain at that link; verify_ledger_chain() finds it. Rewriting the whole
-- suffix consistently is only caught against an anchor published outside the
-- database (docs/ledger-hash-chain.md).
--
-- Drafts are not entries yet: their chain columns stay NULL (CHECK below) and
-- are assigned when they are posted. A posted or reversed transaction always
-- has them: the chain is assigned by a deferred constraint trigger, at COMMIT,
-- for every transaction that is posted without one — whatever path wrote it,
-- the API or direct SQL.
--
-- Why at COMMIT: the hash covers the postings, which are inserted after the
-- transaction row, and the per-ledger lock that makes the sequence gap-free
-- serialises the ledger's postings from the moment it is taken. Taken last,
-- after every row and balance lock of the posting, nothing waits on anything
-- while holding it, so it cannot deadlock; it is held only for the commit
-- itself. The lock is a transaction-level advisory lock keyed by the ledger,
-- so it does not interact with the row locks of the posting path at all.
-- ponytail: one writer at a time per ledger at commit; shard the ledger if a
-- single one ever needs more posting throughput than that.

ALTER TABLE transactions
    ADD COLUMN journal_number BIGINT,
    ADD COLUMN prev_hash      BYTEA,
    ADD COLUMN entry_hash     BYTEA,
    ADD CONSTRAINT transactions_chain_all_or_none CHECK (
        (journal_number IS NULL) = (prev_hash IS NULL)
        AND (journal_number IS NULL) = (entry_hash IS NULL)),
    ADD CONSTRAINT transactions_chain_shape CHECK (
        journal_number > 0 AND octet_length(prev_hash) = 32 AND octet_length(entry_hash) = 32),
    ADD CONSTRAINT transactions_chain_not_draft CHECK (status <> 'draft' OR journal_number IS NULL),
    ADD CONSTRAINT transactions_ledger_journal_key UNIQUE (ledger_id, journal_number);

COMMENT ON COLUMN transactions.journal_number IS 'Gap-free position of the entry in its ledger (1, 2, ...). NULL only while draft.';
COMMENT ON COLUMN transactions.prev_hash IS 'entry_hash of the previous entry of the ledger; 32 zero bytes for journal_number 1.';
COMMENT ON COLUMN transactions.entry_hash IS 'SHA-256 of entry_canonical(id, journal_number, prev_hash). Immutable once set.';

-- The canonical serialization the hash covers (format v1, documented in
-- docs/ledger-hash-chain.md). UTF-8 text, one "key=value" line per
-- field, every line ending in "\n":
--
--   ledgercore.entry.v1
--   id=<transaction uuid>
--   ledger=<ledger uuid>
--   journal_number=<decimal>
--   prev_hash=<64 lowercase hex>
--   effective_at=<UTC, YYYY-MM-DDTHH:MM:SS.ffffffZ>
--   reverses=<uuid of the reversed transaction, or empty>
--   reference=<hex of the UTF-8 bytes>
--   description=<hex of the UTF-8 bytes>
--   posting=<account uuid>|<asset>|<DEBIT or CREDIT>|<amount in minor units>   (one per posting)
--   meta=<hex of the key>|<hex of the value>                                   (one per metadata key)
--
-- posting= and meta= lines are each sorted in byte order. UUIDs are lowercase
-- with dashes. Free text is hex-encoded so no escaping rules are involved.
-- Mutable lifecycle fields (status, reversed_by_id) are deliberately not
-- covered: a posted entry is reversed by a new entry, which is chained itself.
-- +goose StatementBegin
CREATE FUNCTION entry_canonical(p_tx uuid, p_journal_number bigint, p_prev_hash bytea) RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    SELECT 'ledgercore.entry.v1' || E'\n'
        || 'id=' || t.id || E'\n'
        || 'ledger=' || t.ledger_id || E'\n'
        || 'journal_number=' || p_journal_number || E'\n'
        || 'prev_hash=' || encode(p_prev_hash, 'hex') || E'\n'
        || 'effective_at=' || to_char(t.effective_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') || E'\n'
        || 'reverses=' || COALESCE(t.reverses_id::text, '') || E'\n'
        || 'reference=' || encode(convert_to(t.reference, 'UTF8'), 'hex') || E'\n'
        || 'description=' || encode(convert_to(t.description, 'UTF8'), 'hex') || E'\n'
        || COALESCE((
            SELECT string_agg(l.line, '' ORDER BY l.line COLLATE "C")
            FROM (
                SELECT 'posting=' || p.account_id || '|' || p.asset || '|' || p.direction || '|' || p.amount || E'\n' AS line
                FROM postings p WHERE p.transaction_id = t.id
            ) l), '')
        || COALESCE((
            SELECT string_agg(l.line, '' ORDER BY l.line COLLATE "C")
            FROM (
                SELECT 'meta=' || encode(convert_to(m.key, 'UTF8'), 'hex') || '|'
                    || encode(convert_to(m.value, 'UTF8'), 'hex') || E'\n' AS line
                FROM jsonb_each_text(t.metadata) m
            ) l), '')
    FROM transactions t
    WHERE t.id = p_tx;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION entry_canonical(uuid, bigint, bytea) IS
    'Canonical serialization (v1) of a ledger entry at a chain position; entry_hash = sha256(convert_to(entry_canonical(...), ''UTF8'')).';

-- chain_transaction assigns the next link of the ledger to a posted
-- transaction that has none yet; anything else is a no-op. SECURITY INVOKER:
-- it runs under the caller's RLS (app.tenant_id), which is the ledger's tenant
-- on every posting path, so the head it reads is the ledger's real head.
-- +goose StatementBegin
CREATE FUNCTION chain_transaction(p_tx uuid) RETURNS void
LANGUAGE plpgsql VOLATILE SET search_path = ledger, pg_temp AS $$
DECLARE
    v_ledger uuid;
    v_status text;
    v_number bigint;
    v_prev   bytea;
BEGIN
    SELECT ledger_id, status, journal_number INTO v_ledger, v_status, v_number
    FROM transactions WHERE id = p_tx;
    IF v_status IS NULL OR v_status NOT IN ('posted', 'reversed') OR v_number IS NOT NULL THEN
        RETURN;
    END IF;

    -- Per-ledger lock, held until COMMIT. The head is read by a statement that
    -- starts after the lock is granted, so in READ COMMITTED it sees the entry
    -- the previous holder committed.
    PERFORM pg_advisory_xact_lock(hashtextextended('ledgercore.chain:' || v_ledger::text, 0));

    SELECT journal_number, entry_hash INTO v_number, v_prev
    FROM transactions
    WHERE ledger_id = v_ledger AND journal_number IS NOT NULL
    ORDER BY journal_number DESC
    LIMIT 1;
    v_number := COALESCE(v_number, 0) + 1;
    v_prev := COALESCE(v_prev, decode(repeat('00', 32), 'hex'));

    UPDATE transactions
    SET journal_number = v_number,
        prev_hash      = v_prev,
        entry_hash     = sha256(convert_to(entry_canonical(p_tx, v_number, v_prev), 'UTF8'))
    WHERE id = p_tx;
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION chain_transaction(uuid) IS
    'Assigns journal_number, prev_hash and entry_hash to a posted transaction without them, under a per-ledger advisory lock. No-op otherwise.';

-- +goose StatementBegin
CREATE FUNCTION transactions_chain_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    PERFORM ledger.chain_transaction(NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- The WHEN clause is evaluated when the row is written, so only a posted row
-- without a link queues the COMMIT-time work; the UPDATE chain_transaction
-- itself makes does not.
CREATE CONSTRAINT TRIGGER transactions_chain
    AFTER INSERT OR UPDATE ON transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (NEW.status IN ('posted', 'reversed') AND NEW.journal_number IS NULL)
    EXECUTE FUNCTION transactions_chain_guard();

-- The immutability guard learns the chain columns: they may be set exactly
-- once, from NULL, on a posted or reversed row whose other columns do not
-- change in the same statement (that is chain_transaction's UPDATE), and never
-- change afterwards. The rest of the body is 0005's, search_path from 0009.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION transactions_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        RETURN NEW;
    END IF;

    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ledger transactions are append-only (DELETE forbidden)';
    END IF;

    IF NEW.id              IS DISTINCT FROM OLD.id
       OR NEW.tenant_id       IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id       IS DISTINCT FROM OLD.ledger_id
       OR NEW.reference       IS DISTINCT FROM OLD.reference
       OR NEW.description     IS DISTINCT FROM OLD.description
       OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key
       OR NEW.effective_at    IS DISTINCT FROM OLD.effective_at
       OR NEW.reverses_id     IS DISTINCT FROM OLD.reverses_id
       OR NEW.metadata        IS DISTINCT FROM OLD.metadata
       OR NEW.created_at      IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'ledger transactions: only status, posted_at and reversed_by_id may change';
    END IF;

    IF NEW.journal_number IS DISTINCT FROM OLD.journal_number
       OR NEW.prev_hash   IS DISTINCT FROM OLD.prev_hash
       OR NEW.entry_hash  IS DISTINCT FROM OLD.entry_hash THEN
        IF OLD.journal_number IS NULL AND OLD.prev_hash IS NULL AND OLD.entry_hash IS NULL
           AND NEW.status IN ('posted', 'reversed')
           AND NEW.status         IS NOT DISTINCT FROM OLD.status
           AND NEW.posted_at      IS NOT DISTINCT FROM OLD.posted_at
           AND NEW.reversed_by_id IS NOT DISTINCT FROM OLD.reversed_by_id THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'ledger transactions: the journal chain is set once, when the entry is posted, and never changes';
    END IF;

    IF OLD.status = 'draft' AND NEW.status = 'posted'
       AND OLD.posted_at IS NULL AND NEW.posted_at IS NOT NULL
       AND NEW.reversed_by_id IS NOT DISTINCT FROM OLD.reversed_by_id THEN
        RETURN NEW;
    END IF;

    IF OLD.status = 'posted' AND NEW.status = 'reversed'
       AND OLD.reversed_by_id IS NULL AND NEW.reversed_by_id IS NOT NULL
       AND NEW.posted_at IS NOT DISTINCT FROM OLD.posted_at THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'invalid transaction transition % -> % (allowed: draft->posted, posted->reversed)',
        OLD.status, NEW.status;
END;
$$;
-- +goose StatementEnd

-- verify_ledger_chain recomputes the chain of a ledger and returns one row per
-- problem, in chain order; empty = intact. Problems:
--   journal_gap   journal_number is not the entry's position (1, 2, ...);
--   prev_hash     prev_hash is not the previous entry's entry_hash;
--   entry_hash    entry_hash does not match the entry's current contents;
--   unchained     a posted/reversed transaction without a link (journal_number NULL).
-- STABLE and lock-free: one statement, one snapshot. Runs under the caller's RLS.
-- +goose StatementBegin
CREATE FUNCTION verify_ledger_chain(p_ledger uuid)
RETURNS TABLE (
    journal_number bigint,
    transaction_id uuid,
    problem        text,
    stored         bytea,
    expected       bytea
)
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    WITH chain AS (
        SELECT t.id, t.journal_number, t.prev_hash, t.entry_hash,
               row_number() OVER w AS position,
               COALESCE(lag(t.entry_hash) OVER w, decode(repeat('00', 32), 'hex')) AS expected_prev
        FROM transactions t
        WHERE t.ledger_id = p_ledger AND t.journal_number IS NOT NULL
        WINDOW w AS (ORDER BY t.journal_number)
    ),
    problems AS (
        SELECT c.journal_number, c.id, 'journal_gap' AS problem, NULL::bytea AS stored, NULL::bytea AS expected, 1 AS rank
        FROM chain c WHERE c.journal_number <> c.position
        UNION ALL
        SELECT c.journal_number, c.id, 'prev_hash', c.prev_hash, c.expected_prev, 2
        FROM chain c WHERE c.prev_hash <> c.expected_prev
        UNION ALL
        SELECT c.journal_number, c.id, 'entry_hash', c.entry_hash, h.recomputed, 3
        FROM chain c
        CROSS JOIN LATERAL (
            SELECT sha256(convert_to(entry_canonical(c.id, c.journal_number, c.prev_hash), 'UTF8')) AS recomputed
        ) h
        WHERE c.entry_hash <> h.recomputed
        UNION ALL
        SELECT NULL, t.id, 'unchained', NULL, NULL, 4
        FROM transactions t
        WHERE t.ledger_id = p_ledger AND t.journal_number IS NULL AND t.status IN ('posted', 'reversed')
    )
    SELECT p.journal_number, p.id, p.problem, p.stored, p.expected
    FROM problems p
    ORDER BY p.journal_number NULLS LAST, p.rank, p.id;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION verify_ledger_chain(uuid) IS
    'Tamper-evidence verifier: recomputes the journal hash chain of a ledger and returns every broken link in chain order. Empty result = intact.';

-- Backfill: chain the existing posted entries of every ledger in posting order.
-- Same RLS window as 0011: the migration owner is subject to FORCE ROW LEVEL
-- SECURITY and, with no app.tenant_id set, would otherwise see zero rows. The
-- ALTER TABLE ACCESS EXCLUSIVE locks hold every other session off until COMMIT.
-- The backfill only sets the chain columns, so the deferred balance check would
-- re-validate unchanged postings, and its pending events would make the final
-- ALTER TABLE fail; it is disabled for the window, as in 0011.
ALTER TABLE transactions NO FORCE ROW LEVEL SECURITY;
ALTER TABLE postings     NO FORCE ROW LEVEL SECURITY;
ALTER TABLE transactions DISABLE TRIGGER transactions_balance_guard;

-- +goose StatementBegin
DO $$
DECLARE
    r record;
BEGIN
    FOR r IN
        SELECT id FROM transactions
        WHERE status IN ('posted', 'reversed')
        ORDER BY ledger_id, COALESCE(posted_at, created_at), created_at, id
    LOOP
        PERFORM chain_transaction(r.id);
    END LOOP;
END;
$$;
-- +goose StatementEnd

ALTER TABLE transactions ENABLE TRIGGER transactions_balance_guard;
ALTER TABLE transactions FORCE ROW LEVEL SECURITY;
ALTER TABLE postings     FORCE ROW LEVEL SECURITY;

-- +goose Down
DROP FUNCTION IF EXISTS verify_ledger_chain(uuid);
DROP TRIGGER IF EXISTS transactions_chain ON transactions;
DROP FUNCTION IF EXISTS transactions_chain_guard();
DROP FUNCTION IF EXISTS chain_transaction(uuid);
DROP FUNCTION IF EXISTS entry_canonical(uuid, bigint, bytea);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION transactions_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF current_user = 'ledgercore_maint'
       AND current_setting('ledger.allow_maintenance', true) = '1' THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        RETURN NEW;
    END IF;

    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ledger transactions are append-only (DELETE forbidden)';
    END IF;

    IF NEW.id              IS DISTINCT FROM OLD.id
       OR NEW.tenant_id       IS DISTINCT FROM OLD.tenant_id
       OR NEW.ledger_id       IS DISTINCT FROM OLD.ledger_id
       OR NEW.reference       IS DISTINCT FROM OLD.reference
       OR NEW.description     IS DISTINCT FROM OLD.description
       OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key
       OR NEW.effective_at    IS DISTINCT FROM OLD.effective_at
       OR NEW.reverses_id     IS DISTINCT FROM OLD.reverses_id
       OR NEW.metadata        IS DISTINCT FROM OLD.metadata
       OR NEW.created_at      IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'ledger transactions: only status, posted_at and reversed_by_id may change';
    END IF;

    IF OLD.status = 'draft' AND NEW.status = 'posted'
       AND OLD.posted_at IS NULL AND NEW.posted_at IS NOT NULL
       AND NEW.reversed_by_id IS NOT DISTINCT FROM OLD.reversed_by_id THEN
        RETURN NEW;
    END IF;

    IF OLD.status = 'posted' AND NEW.status = 'reversed'
       AND OLD.reversed_by_id IS NULL AND NEW.reversed_by_id IS NOT NULL
       AND NEW.posted_at IS NOT DISTINCT FROM OLD.posted_at THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'invalid transaction transition % -> % (allowed: draft->posted, posted->reversed)',
        OLD.status, NEW.status;
END;
$$;
-- +goose StatementEnd

ALTER TABLE transactions
    DROP CONSTRAINT IF EXISTS transactions_ledger_journal_key,
    DROP CONSTRAINT IF EXISTS transactions_chain_not_draft,
    DROP CONSTRAINT IF EXISTS transactions_chain_shape,
    DROP CONSTRAINT IF EXISTS transactions_chain_all_or_none,
    DROP COLUMN IF EXISTS entry_hash,
    DROP COLUMN IF EXISTS prev_hash,
    DROP COLUMN IF EXISTS journal_number;
