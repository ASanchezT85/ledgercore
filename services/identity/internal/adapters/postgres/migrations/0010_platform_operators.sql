-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Back office of LedgerCore (roadmap 7.5): the people who review and decide
-- accounts are platform operators, users of a special tenant that exists only to
-- hold them. They sign in like everyone (email, password, mandatory TOTP) with
-- the role 'platform_operator'.
--
-- The platform tenant has a fixed id (domain.PlatformTenantID). The CHECK below
-- is the database's own guard in both directions: the role exists only inside
-- that tenant and that tenant holds nothing else, so no tenant admin can ever
-- be turned into staff by a bug in the application.
ALTER TABLE identity.users DROP CONSTRAINT users_role_check;
ALTER TABLE identity.users ADD CONSTRAINT users_role_check CHECK (
    role IN ('owner', 'admin', 'operator', 'viewer', 'auditor', 'platform_operator'));
ALTER TABLE identity.users ADD CONSTRAINT users_platform_operator_only_in_platform_tenant CHECK (
    (role = 'platform_operator') = (tenant_id = '00000000-0000-7000-8000-000000000001'));

INSERT INTO identity.tenants (id, name, slug, status)
VALUES ('00000000-0000-7000-8000-000000000001', 'LedgerCore Platform', 'ledgercore-platform', 'active');
INSERT INTO identity.tenant_accounts (tenant_id, status)
VALUES ('00000000-0000-7000-8000-000000000001', 'approved');

-- +goose Down
DELETE FROM identity.sessions WHERE tenant_id = '00000000-0000-7000-8000-000000000001';
DELETE FROM identity.user_tokens WHERE tenant_id = '00000000-0000-7000-8000-000000000001';
DELETE FROM identity.users WHERE tenant_id = '00000000-0000-7000-8000-000000000001';
DELETE FROM identity.tenant_accounts WHERE tenant_id = '00000000-0000-7000-8000-000000000001';
DELETE FROM identity.tenants WHERE id = '00000000-0000-7000-8000-000000000001';
ALTER TABLE identity.users DROP CONSTRAINT users_platform_operator_only_in_platform_tenant;
ALTER TABLE identity.users DROP CONSTRAINT users_role_check;
ALTER TABLE identity.users ADD CONSTRAINT users_role_check CHECK (
    role IN ('owner', 'admin', 'operator', 'viewer', 'auditor'));
