-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Hold expiry (ADR-016). A sweeper in ledger-core moves every active hold
-- past expires_at to expired, one hold per tenant transaction: the same row
-- lock, balance update, outbox event and audit row as a release. Holds are
-- tenant-scoped (FORCE RLS), so finding the due ones across tenants goes
-- through due_holds(), a SECURITY DEFINER function owned by ledgercore_maint
-- (infra/postgres/migrate/grants.sql). It returns only (tenant_id, id); the
-- expiry itself runs in the hold's tenant context like any other write.

-- Partial index: the sweep reads only active holds, oldest expiry first.
CREATE INDEX holds_active_expiry_idx ON holds (expires_at) WHERE status = 'active';

-- Read-only, role-gated: true only inside due_holds() (it runs as
-- ledgercore_maint, which no runtime role can become). Same model as
-- webhooks 0004 maintenance_access, but SELECT only.
CREATE POLICY maintenance_read ON holds FOR SELECT
    USING (current_user = 'ledgercore_maint');

-- +goose StatementBegin
CREATE FUNCTION due_holds(p_now timestamptz, p_limit int)
RETURNS TABLE (tenant_id uuid, id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = ledger, pg_temp AS $$
    SELECT h.tenant_id, h.id
    FROM holds h
    WHERE h.status = 'active' AND h.expires_at <= p_now
    ORDER BY h.expires_at, h.id
    LIMIT p_limit
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION due_holds(timestamptz, int) IS
    'ADR-016: sanctioned cross-tenant listing of active holds past expires_at, for the hold sweeper. Owned by ledgercore_maint (SECURITY DEFINER); returns ids only.';
COMMENT ON TABLE holds IS 'Two-phase authorizations reserving funds until captured, released or expired (ADR-016).';

-- +goose Down
COMMENT ON TABLE holds IS 'Two-phase authorizations reserving funds until captured or released.';
DROP FUNCTION due_holds(timestamptz, int);
DROP POLICY maintenance_read ON holds;
DROP INDEX holds_active_expiry_idx;
