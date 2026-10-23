-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- Read-only role for reports, BI and support (docs/postgres-reader-role.md).
--
-- Runs as the superuser: on the first initialization of the data volume (after
-- 01-init.sql, from /docker-entrypoint-initdb.d) and, on a database that
-- already exists, by hand from the runbook. Idempotent either way.
--
-- The role is created NOLOGIN: it has no password, so nobody can connect as it
-- until an operator gives it one (ALTER ROLE ... LOGIN PASSWORD, see the
-- runbook). Its privileges come from infra/postgres/migrate/reader-grants.sql,
-- which the `migrate` one-shot applies after every migration run, so tables
-- added later are covered without touching this file.
--
-- NOBYPASSRLS like every role here: per-tenant RLS still applies, so a session
-- reads a tenant's rows after SELECT set_config('app.tenant_id', '<uuid>', false).
-- default_transaction_read_only is a second guard on top of the grants (which
-- are SELECT only); it is a default, not a privilege boundary.
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'ledgercore_reader') THEN
        CREATE ROLE ledgercore_reader NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
    END IF;
END $$;

ALTER ROLE ledgercore_reader SET default_transaction_read_only = on;
