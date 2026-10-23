-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Provider backing check (ADR-020 §2). A sweeper in ledger-core checks every
-- ledger that has accounts naming a provider and publishes
-- ledger.provider_backing.broken for each break; reconciliation opens the
-- exception. Accounts are tenant-scoped (FORCE RLS), so finding those ledgers
-- across tenants goes through provider_ledgers(), a SECURITY DEFINER function
-- owned by ledgercore_maint (infra/postgres/migrate/grants.sql), the model of
-- due_holds() (0023). It returns ids only; the check itself runs in the
-- ledger's tenant context like any other read.

-- Read-only, role-gated: true only inside provider_ledgers().
CREATE POLICY maintenance_read ON accounts FOR SELECT
    USING (current_user = 'ledgercore_maint');

-- +goose StatementBegin
CREATE FUNCTION provider_ledgers()
RETURNS TABLE (tenant_id uuid, ledger_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = ledger, pg_temp AS $$
    -- The same convention as domain.ProviderOf: metadata.provider, or a
    -- "provider" path segment followed by a name (":" or "/" separators).
    SELECT DISTINCT a.tenant_id, a.ledger_id
    FROM accounts a
    WHERE btrim(coalesce(a.metadata->>'provider', '')) <> ''
       OR a.path ~* '(^|[:/])provider[:/][^:/]'
    ORDER BY 1, 2
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION provider_ledgers() IS
    'ADR-020: sanctioned cross-tenant listing of ledgers with provider accounts, for the backing sweeper. Owned by ledgercore_maint (SECURITY DEFINER); returns ids only.';

-- +goose Down
DROP FUNCTION provider_ledgers();
DROP POLICY maintenance_read ON accounts;
