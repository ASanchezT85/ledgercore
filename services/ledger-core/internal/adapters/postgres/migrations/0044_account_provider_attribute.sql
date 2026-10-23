-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Conventions as data (6.6). Which provider an account belongs to, and which
-- provider a holder's claim account is on, used to be read from the account's
-- name (a "provider" path segment, metadata.provider, a "provider_claim"
-- segment): a typo gave wrong numbers and no error, and a transit account had
-- to avoid the word. They are now stored attributes. Existing accounts get them
-- once, here, from the names (domain.ProviderOf and domain.ClaimProviderOf); from
-- now on only the column counts. New accounts take an explicit value from the
-- client; one that sends none gets the same inference at creation, except a
-- transit account, which never does.

ALTER TABLE accounts
    ADD COLUMN provider TEXT
        CONSTRAINT accounts_provider_check CHECK (provider IS NULL OR (provider <> '' AND provider = lower(btrim(provider)))),
    ADD COLUMN claim_provider TEXT
        CONSTRAINT accounts_claim_provider_check CHECK (claim_provider IS NULL OR (claim_provider <> '' AND claim_provider = lower(btrim(claim_provider)))),
    ADD CONSTRAINT accounts_claim_not_provider_check CHECK (provider IS NULL OR claim_provider IS NULL);

-- Same rule as domain.ProviderOf: metadata.provider wins, else the segment
-- after a "provider" segment (":" or "/" separators).
UPDATE accounts SET provider = lower(btrim(metadata->>'provider'))
WHERE btrim(coalesce(metadata->>'provider', '')) <> '';

UPDATE accounts SET provider = lower((regexp_match(path, '(?:^|[:/])provider[:/]([^:/]+)', 'i'))[1])
WHERE provider IS NULL AND path ~* '(^|[:/])provider[:/][^:/]';

UPDATE accounts SET claim_provider = lower((regexp_match(path, '(?:^|[:/])provider_claim[:/]([^:/]+)', 'i'))[1])
WHERE provider IS NULL AND path ~* '(^|[:/])provider_claim[:/][^:/]';

CREATE INDEX accounts_provider_idx ON accounts (ledger_id, provider) WHERE provider IS NOT NULL;

COMMENT ON COLUMN accounts.provider IS
    '6.6: the counterparty this account is with (custody, receivable, payable...). Lower-case, set at creation, never changed.';
COMMENT ON COLUMN accounts.claim_provider IS
    '6.6: the provider whose freeze this holder claim account (provider_claim) holds a portion of.';

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION provider_ledgers()
RETURNS TABLE (tenant_id uuid, ledger_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = ledger, pg_temp AS $$
    SELECT DISTINCT a.tenant_id, a.ledger_id
    FROM accounts a
    WHERE a.provider IS NOT NULL
    ORDER BY 1, 2
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION provider_ledgers()
RETURNS TABLE (tenant_id uuid, ledger_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = ledger, pg_temp AS $$
    SELECT DISTINCT a.tenant_id, a.ledger_id
    FROM accounts a
    WHERE btrim(coalesce(a.metadata->>'provider', '')) <> ''
       OR a.path ~* '(^|[:/])provider[:/][^:/]'
    ORDER BY 1, 2
$$;
-- +goose StatementEnd
DROP INDEX accounts_provider_idx;
ALTER TABLE accounts DROP COLUMN claim_provider, DROP COLUMN provider;
