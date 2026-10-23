-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- Privileges of the read-only role ledgercore_reader (run by the `migrate`
-- one-shot as the migrator, after grants.sql). Idempotent: every run resets the
-- role to exactly what is below, so tables and columns added by later
-- migrations are picked up.
--
--   * USAGE on the four service schemas.
--   * Column-level SELECT on every column of every table EXCEPT secrets: a
--     column whose name contains "secret", "private_key" or "password"
--     (identity.api_keys.secret_hash, identity.signing_keys.private_key_pem,
--     webhooks.subscriptions.secret / previous_secret, ...). Matching by name is
--     fail-closed for a future secret column that follows the convention.
--     A SELECT * on such a table fails; list the columns instead.
--   * Nothing else: no INSERT/UPDATE/DELETE, no sequences.
--
-- Granting the reader USAGE on a schema would also let it EXECUTE the schema's
-- SECURITY DEFINER maintenance functions, which PostgreSQL grants to PUBLIC by
-- default (e.g. webhooks.claim_due_deliveries returns endpoint secrets). Those
-- are revoked from PUBLIC first; grants.sql already granted EXECUTE on each to
-- its own runtime role, which is the only intended caller.

DO $$
DECLARE
    schemas text[] := ARRAY['ledger', 'identity', 'recon', 'webhooks'];
    r record;
BEGIN
    FOR r IN
        SELECT p.oid::regprocedure::text AS fn
        FROM pg_proc p
        JOIN pg_namespace n ON n.oid = p.pronamespace
        WHERE n.nspname = ANY (schemas) AND p.prosecdef
    LOOP
        EXECUTE format('REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC', r.fn);
    END LOOP;

    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'ledgercore_reader') THEN
        RAISE NOTICE 'ledgercore_reader does not exist; skipped (docs/postgres-reader-role.md)';
        RETURN;
    END IF;

    FOR r IN SELECT nspname FROM pg_namespace WHERE nspname = ANY (schemas) LOOP
        EXECUTE format('GRANT USAGE ON SCHEMA %I TO ledgercore_reader', r.nspname);
        -- Also drops every column-level grant, so a renamed or newly secret
        -- column cannot keep an old grant.
        EXECUTE format('REVOKE ALL ON ALL TABLES IN SCHEMA %I FROM ledgercore_reader', r.nspname);
    END LOOP;

    FOR r IN
        SELECT n.nspname, c.relname,
               string_agg(quote_ident(a.attname), ', ' ORDER BY a.attnum) AS cols
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
        WHERE n.nspname = ANY (schemas)
          AND c.relkind IN ('r', 'p')
          AND a.attname !~ '(secret|private_key|password)'
        GROUP BY n.nspname, c.relname
    LOOP
        EXECUTE format('GRANT SELECT (%s) ON %I.%I TO ledgercore_reader', r.cols, r.nspname, r.relname);
    END LOOP;
END $$;
