-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Balance projections: verify (now including held) and rebuild.
--
-- account_balances is derived: posted/pending debits & credits come from the
-- postings, held from the active holds. verify_account_balances (0006) checked
-- only the first four, so a drifted held — which feeds the available balance
-- and therefore the overdraft check — went unnoticed. It is recreated here with
-- held and an optional account filter (the return type changes, so DROP first).
--
-- rebuild_account_balances fixes the drift the verifier reports. It is
-- SECURITY INVOKER: it writes account_balances, which the runtime role already
-- writes on every posting, so it needs no privilege the service lacks — making
-- it DEFINER under ledgercore_maint would mean granting maint INSERT/UPDATE,
-- which today only reads and deletes. Like the verifier it runs under the
-- caller's RLS: app.tenant_id must be set.
--
-- Concurrency: with p_apply it takes the posting path's locks, in its order —
-- ledger FOR KEY SHARE, then accounts by id, then balance rows by
-- (account_id, asset) — but FOR UPDATE on the accounts, which waits out every
-- in-flight movement on them (those hold the accounts FOR SHARE) and holds off
-- new ones until COMMIT. Capture/release of a hold lock only the hold and then
-- the balance row, so the balance-row lock covers them. Once the locks are held
-- nothing that feeds the projection can change, and the drift is recomputed and
-- written in the same transaction: a reader sees the old rows or the rebuilt
-- ones, never a mix. Rows already consistent are not touched (no version bump),
-- so a second run is a no-op.
--
-- Returns the drift found before the fix, in the verifier's shape; with
-- p_apply = false (dry run) it only reports, without taking locks — a single
-- statement already reads one consistent snapshot.

DROP FUNCTION IF EXISTS verify_account_balances(uuid);

-- +goose StatementBegin
CREATE FUNCTION verify_account_balances(p_ledger uuid, p_account uuid DEFAULT NULL)
RETURNS TABLE (
    account_id       uuid,
    asset            varchar(12),
    computed_posted_debits   bigint,
    stored_posted_debits     bigint,
    computed_posted_credits  bigint,
    stored_posted_credits    bigint,
    computed_pending_debits  bigint,
    stored_pending_debits    bigint,
    computed_pending_credits bigint,
    stored_pending_credits   bigint,
    computed_held            bigint,
    stored_held              bigint
)
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    WITH scope AS (
        SELECT a.id FROM accounts a
        WHERE a.ledger_id = p_ledger AND (p_account IS NULL OR a.id = p_account)
    ),
    source AS (
        SELECT p.account_id, p.asset,
            CASE WHEN p.direction = 'DEBIT'  AND t.status IN ('posted', 'reversed') THEN p.amount ELSE 0 END AS posted_debits,
            CASE WHEN p.direction = 'CREDIT' AND t.status IN ('posted', 'reversed') THEN p.amount ELSE 0 END AS posted_credits,
            CASE WHEN p.direction = 'DEBIT'  AND t.status = 'draft' THEN p.amount ELSE 0 END AS pending_debits,
            CASE WHEN p.direction = 'CREDIT' AND t.status = 'draft' THEN p.amount ELSE 0 END AS pending_credits,
            0::bigint AS held
        FROM postings p
        JOIN transactions t ON t.id = p.transaction_id
        WHERE p.account_id IN (SELECT id FROM scope)
        UNION ALL
        SELECT h.account_id, h.asset, 0, 0, 0, 0, h.amount
        FROM holds h
        WHERE h.status = 'active' AND h.account_id IN (SELECT id FROM scope)
    ),
    recomputed AS (
        SELECT s.account_id, s.asset,
            SUM(s.posted_debits)::bigint   AS posted_debits,
            SUM(s.posted_credits)::bigint  AS posted_credits,
            SUM(s.pending_debits)::bigint  AS pending_debits,
            SUM(s.pending_credits)::bigint AS pending_credits,
            SUM(s.held)::bigint            AS held
        FROM source s
        GROUP BY s.account_id, s.asset
    ),
    stored AS (
        SELECT b.account_id, b.asset,
               b.posted_debits, b.posted_credits, b.pending_debits, b.pending_credits, b.held
        FROM account_balances b
        WHERE b.account_id IN (SELECT id FROM scope)
    )
    SELECT
        COALESCE(r.account_id, s.account_id) AS account_id,
        COALESCE(r.asset, s.asset)           AS asset,
        COALESCE(r.posted_debits, 0),   COALESCE(s.posted_debits, 0),
        COALESCE(r.posted_credits, 0),  COALESCE(s.posted_credits, 0),
        COALESCE(r.pending_debits, 0),  COALESCE(s.pending_debits, 0),
        COALESCE(r.pending_credits, 0), COALESCE(s.pending_credits, 0),
        COALESCE(r.held, 0),            COALESCE(s.held, 0)
    FROM recomputed r
    FULL OUTER JOIN stored s ON s.account_id = r.account_id AND s.asset = r.asset
    WHERE COALESCE(r.posted_debits, 0)   IS DISTINCT FROM COALESCE(s.posted_debits, 0)
       OR COALESCE(r.posted_credits, 0)  IS DISTINCT FROM COALESCE(s.posted_credits, 0)
       OR COALESCE(r.pending_debits, 0)  IS DISTINCT FROM COALESCE(s.pending_debits, 0)
       OR COALESCE(r.pending_credits, 0) IS DISTINCT FROM COALESCE(s.pending_credits, 0)
       OR COALESCE(r.held, 0)            IS DISTINCT FROM COALESCE(s.held, 0)
    ORDER BY 1, 2;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION verify_account_balances(uuid, uuid) IS
    'Integrity verifier: recomputes balances (postings and active holds) and returns rows where account_balances (derived) drifts from the source. Optional account filter. Empty result = consistent.';

-- +goose StatementBegin
CREATE FUNCTION rebuild_account_balances(p_ledger uuid, p_account uuid DEFAULT NULL, p_apply boolean DEFAULT false)
RETURNS TABLE (
    account_id       uuid,
    asset            varchar(12),
    computed_posted_debits   bigint,
    stored_posted_debits     bigint,
    computed_posted_credits  bigint,
    stored_posted_credits    bigint,
    computed_pending_debits  bigint,
    stored_pending_debits    bigint,
    computed_pending_credits bigint,
    stored_pending_credits   bigint,
    computed_held            bigint,
    stored_held              bigint
)
LANGUAGE plpgsql VOLATILE SET search_path = ledger, pg_temp AS $$
#variable_conflict use_column
BEGIN
    IF NOT p_apply THEN
        RETURN QUERY SELECT * FROM verify_account_balances(p_ledger, p_account);
        RETURN;
    END IF;

    PERFORM 1 FROM ledgers WHERE id = p_ledger FOR KEY SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'rebuild_account_balances: ledger % not found', p_ledger USING ERRCODE = 'no_data_found';
    END IF;
    PERFORM 1 FROM accounts
    WHERE ledger_id = p_ledger AND (p_account IS NULL OR id = p_account)
    ORDER BY id FOR UPDATE;
    PERFORM 1 FROM account_balances b
    WHERE b.account_id IN (SELECT a.id FROM accounts a WHERE a.ledger_id = p_ledger AND (p_account IS NULL OR a.id = p_account))
    ORDER BY b.account_id, b.asset FOR UPDATE;

    -- RETURN QUERY appends and continues: report the drift, then fix it. Both
    -- statements read the same rows, frozen by the locks above.
    RETURN QUERY SELECT * FROM verify_account_balances(p_ledger, p_account);

    INSERT INTO account_balances AS b (account_id, tenant_id, asset,
        posted_debits, posted_credits, pending_debits, pending_credits, held, version)
    SELECT d.account_id, a.tenant_id, d.asset,
        d.computed_posted_debits, d.computed_posted_credits,
        d.computed_pending_debits, d.computed_pending_credits, d.computed_held, 1
    FROM verify_account_balances(p_ledger, p_account) d
    JOIN accounts a ON a.id = d.account_id
    ORDER BY d.account_id, d.asset
    ON CONFLICT (account_id, asset) DO UPDATE SET
        posted_debits   = EXCLUDED.posted_debits,
        posted_credits  = EXCLUDED.posted_credits,
        pending_debits  = EXCLUDED.pending_debits,
        pending_credits = EXCLUDED.pending_credits,
        held            = EXCLUDED.held,
        version         = b.version + 1,
        updated_at      = now();
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION rebuild_account_balances(uuid, uuid, boolean) IS
    'Rebuilds account_balances from postings and active holds for a ledger (or one account). p_apply=false is a dry run. Takes the posting locks in order; idempotent. Returns the drift found.';

-- +goose Down
DROP FUNCTION IF EXISTS rebuild_account_balances(uuid, uuid, boolean);
DROP FUNCTION IF EXISTS verify_account_balances(uuid, uuid);

-- +goose StatementBegin
CREATE FUNCTION verify_account_balances(p_ledger uuid)
RETURNS TABLE (
    account_id       uuid,
    asset            varchar(12),
    computed_posted_debits   bigint,
    stored_posted_debits     bigint,
    computed_posted_credits  bigint,
    stored_posted_credits    bigint,
    computed_pending_debits  bigint,
    stored_pending_debits    bigint,
    computed_pending_credits bigint,
    stored_pending_credits   bigint
)
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    WITH recomputed AS (
        SELECT p.account_id, p.asset,
            COALESCE(SUM(p.amount) FILTER (WHERE p.direction = 'DEBIT'  AND t.status IN ('posted', 'reversed')), 0) AS posted_debits,
            COALESCE(SUM(p.amount) FILTER (WHERE p.direction = 'CREDIT' AND t.status IN ('posted', 'reversed')), 0) AS posted_credits,
            COALESCE(SUM(p.amount) FILTER (WHERE p.direction = 'DEBIT'  AND t.status = 'draft'), 0) AS pending_debits,
            COALESCE(SUM(p.amount) FILTER (WHERE p.direction = 'CREDIT' AND t.status = 'draft'), 0) AS pending_credits
        FROM postings p
        JOIN transactions t ON t.id = p.transaction_id
        JOIN accounts a ON a.id = p.account_id
        WHERE a.ledger_id = p_ledger
        GROUP BY p.account_id, p.asset
    ),
    stored AS (
        SELECT b.account_id, b.asset,
               b.posted_debits, b.posted_credits, b.pending_debits, b.pending_credits
        FROM account_balances b
        JOIN accounts a ON a.id = b.account_id
        WHERE a.ledger_id = p_ledger
    )
    SELECT
        COALESCE(r.account_id, s.account_id) AS account_id,
        COALESCE(r.asset, s.asset)           AS asset,
        COALESCE(r.posted_debits, 0),   COALESCE(s.posted_debits, 0),
        COALESCE(r.posted_credits, 0),  COALESCE(s.posted_credits, 0),
        COALESCE(r.pending_debits, 0),  COALESCE(s.pending_debits, 0),
        COALESCE(r.pending_credits, 0), COALESCE(s.pending_credits, 0)
    FROM recomputed r
    FULL OUTER JOIN stored s ON s.account_id = r.account_id AND s.asset = r.asset
    WHERE COALESCE(r.posted_debits, 0)   IS DISTINCT FROM COALESCE(s.posted_debits, 0)
       OR COALESCE(r.posted_credits, 0)  IS DISTINCT FROM COALESCE(s.posted_credits, 0)
       OR COALESCE(r.pending_debits, 0)  IS DISTINCT FROM COALESCE(s.pending_debits, 0)
       OR COALESCE(r.pending_credits, 0) IS DISTINCT FROM COALESCE(s.pending_credits, 0)
    ORDER BY account_id, asset;
$$;
-- +goose StatementEnd
