-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Pair reversal and intercompany verification (ADR-015, roadmap 6.22).
--
-- 0022 judged a transfer only at the COMMIT of its two sides, so reversing one
-- side left the due accounts unbalanced for good. Now the family of a transfer
-- is its two sides plus every reversal of them (a reversal of a reversal
-- included), and the deferred check runs again whenever a reversal of a
-- family member is inserted:
--
--   * the due accounts must still eliminate per asset over the whole family
--     (a one-sided reversal, or a partial reversal that is not matched on the
--     other side, aborts at COMMIT);
--   * "something moved" and "exactly one posted member per ledger" are still
--     judged over the two sides alone.
--
-- transfer_elimination_nets() is shared by the check and by the periodic
-- sweeper, which reports transfers that do not eliminate (old one-sided
-- reversals, or anything written around the trigger).
--
-- intercompany_tenants() lists, across tenants, those that have transfers: the
-- sweeper's work list. Same model as provider_ledgers() (0032): a SECURITY
-- DEFINER function owned by ledgercore_maint that returns ids only.

-- +goose StatementBegin
CREATE FUNCTION transfer_elimination_nets(p_transfer uuid) RETURNS TABLE (asset text, net numeric)
LANGUAGE sql STABLE SET search_path = ledger, pg_temp AS $$
    WITH RECURSIVE family (id) AS (
        SELECT id FROM transactions WHERE transfer_id = p_transfer
        UNION
        SELECT t.id FROM transactions t JOIN family f ON t.reverses_id = f.id
        WHERE t.status IN ('posted', 'reversed')
    )
    SELECT p.asset::text,
           sum(CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END)::numeric
    FROM ledger_transfers lt
    JOIN family f ON true
    JOIN postings p ON p.transaction_id = f.id
                   AND p.account_id IN (lt.source_due_account_id, lt.target_due_account_id)
    WHERE lt.id = p_transfer
    GROUP BY p.asset
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION check_ledger_transfer(p_transfer uuid) RETURNS void
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
DECLARE
    v_t       ledger_transfers%ROWTYPE;
    v_members integer;
    v_source  integer;
    v_target  integer;
    v_moved   boolean;
BEGIN
    SELECT * INTO v_t FROM ledger_transfers WHERE id = p_transfer;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT count(*),
           count(*) FILTER (WHERE ledger_id = v_t.source_ledger_id),
           count(*) FILTER (WHERE ledger_id = v_t.target_ledger_id)
      INTO v_members, v_source, v_target
    FROM transactions
    WHERE transfer_id = p_transfer AND status IN ('posted', 'reversed');
    IF v_members <> 2 OR v_source <> 1 OR v_target <> 1
       OR EXISTS (SELECT 1 FROM transactions WHERE transfer_id = p_transfer AND status NOT IN ('posted', 'reversed')) THEN
        RAISE EXCEPTION 'transfer % must have exactly one posted transaction in each of its two ledgers', p_transfer
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transfer_pair';
    END IF;

    -- Something moved: the source due account's net over the two sides alone.
    SELECT bool_or(net <> 0) INTO v_moved FROM (
        SELECT p.asset, sum(CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END) AS net
        FROM postings p
        JOIN transactions t ON t.id = p.transaction_id
        WHERE t.transfer_id = p_transfer AND p.account_id = v_t.source_due_account_id
        GROUP BY p.asset
    ) moved;
    IF NOT COALESCE(v_moved, false) OR EXISTS (
        SELECT 1 FROM transfer_elimination_nets(p_transfer) WHERE net <> 0
    ) THEN
        RAISE EXCEPTION 'transfer % does not eliminate: its due accounts must move opposite, equal amounts per asset, reversals included', p_transfer
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transfer_eliminates';
    END IF;
END;
$$;
-- +goose StatementEnd

-- A reversal (of a side, or of a reversal) resolves its transfer by walking up
-- reverses_id; anything else is not a family member.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger_transfers_check_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
DECLARE
    v_transfer uuid;
BEGIN
    IF TG_TABLE_NAME = 'ledger_transfers' THEN
        v_transfer := NEW.id;
    ELSIF NEW.transfer_id IS NOT NULL THEN
        v_transfer := NEW.transfer_id;
    ELSE
        WITH RECURSIVE up (id, reverses_id, transfer_id) AS (
            SELECT id, reverses_id, transfer_id FROM transactions WHERE id = NEW.reverses_id
            UNION ALL
            SELECT t.id, t.reverses_id, t.transfer_id FROM transactions t JOIN up ON t.id = up.reverses_id
        )
        SELECT transfer_id INTO v_transfer FROM up WHERE transfer_id IS NOT NULL LIMIT 1;
    END IF;
    IF v_transfer IS NOT NULL THEN
        PERFORM ledger.check_ledger_transfer(v_transfer);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER transactions_transfer_reversal_check
    AFTER INSERT ON transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (NEW.reverses_id IS NOT NULL)
    EXECUTE FUNCTION ledger_transfers_check_guard();

-- Read-only, role-gated: true only inside intercompany_tenants().
CREATE POLICY maintenance_read ON ledger_transfers FOR SELECT
    USING (current_user = 'ledgercore_maint');

-- +goose StatementBegin
CREATE FUNCTION intercompany_tenants()
RETURNS TABLE (tenant_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = ledger, pg_temp AS $$
    SELECT DISTINCT tenant_id FROM ledger_transfers ORDER BY 1
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION intercompany_tenants() IS
    '6.22: sanctioned cross-tenant listing of tenants that have ledger transfers, for the intercompany sweeper. Owned by ledgercore_maint (SECURITY DEFINER); returns ids only.';

-- +goose Down
DROP FUNCTION intercompany_tenants();
DROP POLICY maintenance_read ON ledger_transfers;
DROP TRIGGER transactions_transfer_reversal_check ON transactions;

-- 0022's guard and check.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger_transfers_check_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
BEGIN
    IF TG_TABLE_NAME = 'ledger_transfers' THEN
        PERFORM ledger.check_ledger_transfer(NEW.id);
    ELSE
        PERFORM ledger.check_ledger_transfer(NEW.transfer_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION check_ledger_transfer(p_transfer uuid) RETURNS void
LANGUAGE plpgsql SET search_path = ledger, pg_temp AS $$
DECLARE
    v_t       ledger_transfers%ROWTYPE;
    v_members integer;
    v_source  integer;
    v_target  integer;
    v_moved   boolean;
BEGIN
    SELECT * INTO v_t FROM ledger_transfers WHERE id = p_transfer;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT count(*),
           count(*) FILTER (WHERE ledger_id = v_t.source_ledger_id),
           count(*) FILTER (WHERE ledger_id = v_t.target_ledger_id)
      INTO v_members, v_source, v_target
    FROM transactions
    WHERE transfer_id = p_transfer AND status IN ('posted', 'reversed');
    IF v_members <> 2 OR v_source <> 1 OR v_target <> 1
       OR EXISTS (SELECT 1 FROM transactions WHERE transfer_id = p_transfer AND status NOT IN ('posted', 'reversed')) THEN
        RAISE EXCEPTION 'transfer % must have exactly one posted transaction in each of its two ledgers', p_transfer
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transfer_pair';
    END IF;

    WITH nets AS (
        SELECT p.account_id, p.asset,
               sum(CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END) AS net
        FROM postings p
        JOIN transactions t ON t.id = p.transaction_id
        WHERE t.transfer_id = p_transfer
          AND p.account_id IN (v_t.source_due_account_id, v_t.target_due_account_id)
        GROUP BY p.account_id, p.asset
    )
    SELECT bool_or(net <> 0) INTO v_moved FROM nets WHERE account_id = v_t.source_due_account_id;
    IF NOT COALESCE(v_moved, false) OR EXISTS (
        SELECT 1 FROM (
            SELECT p.asset, sum(CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END) AS net
            FROM postings p
            JOIN transactions t ON t.id = p.transaction_id
            WHERE t.transfer_id = p_transfer
              AND p.account_id IN (v_t.source_due_account_id, v_t.target_due_account_id)
            GROUP BY p.asset
        ) per_asset WHERE net <> 0
    ) THEN
        RAISE EXCEPTION 'transfer % does not eliminate: its due accounts must move opposite, equal amounts per asset', p_transfer
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transfer_eliminates';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP FUNCTION transfer_elimination_nets(uuid);
