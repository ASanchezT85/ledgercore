-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Per-subscription delivery sequence: 1, 2, 3... assigned when the event is
-- fanned out (same transaction as the delivery insert, under a row lock on the
-- subscription), so it is gapless and follows commit order. A receiver orders
-- by it, spots a gap when N+1 arrives before N, and replays with
-- GET /v1/webhook-deliveries?subscription_id=...&after_sequence=<last seen>.
ALTER TABLE subscriptions ADD COLUMN last_sequence BIGINT NOT NULL DEFAULT 0;
ALTER TABLE deliveries ADD COLUMN sequence BIGINT NOT NULL DEFAULT 0;

-- Backfill the history in creation order.
UPDATE deliveries d
SET sequence = n.rn
FROM (SELECT id, row_number() OVER (PARTITION BY subscription_id ORDER BY created_at, id) AS rn
      FROM deliveries) n
WHERE d.id = n.id;
UPDATE subscriptions s
SET last_sequence = c.max_seq
FROM (SELECT subscription_id, max(sequence) AS max_seq FROM deliveries GROUP BY subscription_id) c
WHERE s.id = c.subscription_id;

CREATE UNIQUE INDEX deliveries_subscription_sequence_idx ON deliveries (subscription_id, sequence);

-- claim_due_deliveries now also returns the sequence so the dispatcher can send
-- it in X-LedgerCore-Sequence. The return type changes, so the function is
-- recreated (ownership/EXECUTE are re-applied by infra grants.sql, as in 0004).
DROP FUNCTION IF EXISTS claim_due_deliveries(int, double precision);
-- +goose StatementBegin
CREATE FUNCTION claim_due_deliveries(p_limit int, p_lease_seconds double precision)
RETURNS TABLE (
    id                         uuid,
    tenant_id                  uuid,
    subscription_id            uuid,
    event_id                   uuid,
    event_type                 text,
    payload                    jsonb,
    attempts                   int,
    url                        text,
    secret                     text,
    previous_secret            text,
    previous_secret_expires_at timestamptz,
    sequence                   bigint
)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = webhooks AS $$
#variable_conflict use_column
BEGIN
    RETURN QUERY
    WITH due AS (
        SELECT d.id AS d_id
        FROM deliveries d
        JOIN subscriptions s ON s.id = d.subscription_id
        WHERE d.status IN ('pending', 'failed')
          AND d.next_attempt_at <= now()
          AND s.active
        ORDER BY d.next_attempt_at
        LIMIT p_limit
        FOR UPDATE OF d SKIP LOCKED
    ),
    leased AS (
        UPDATE deliveries d
        SET next_attempt_at = now() + make_interval(secs => p_lease_seconds)
        FROM due
        WHERE d.id = due.d_id
        RETURNING d.id AS leased_id
    )
    SELECT d.id, d.tenant_id, d.subscription_id, d.event_id, d.event_type, d.payload, d.attempts,
           s.url, s.secret, s.previous_secret, s.previous_secret_expires_at, d.sequence
    FROM deliveries d
    JOIN subscriptions s ON s.id = d.subscription_id
    WHERE d.id IN (SELECT leased.leased_id FROM leased)
    ORDER BY d.sequence;
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION claim_due_deliveries(int, double precision) IS
    'R-004: sanctioned cross-tenant dispatcher claim. Owned by ledgercore_maint (SECURITY DEFINER); leases due deliveries and returns them with endpoint data and their sequence.';

-- +goose Down
DROP FUNCTION IF EXISTS claim_due_deliveries(int, double precision);
-- +goose StatementBegin
CREATE FUNCTION claim_due_deliveries(p_limit int, p_lease_seconds double precision)
RETURNS TABLE (
    id uuid, tenant_id uuid, subscription_id uuid, event_id uuid, event_type text,
    payload jsonb, attempts int, url text, secret text, previous_secret text,
    previous_secret_expires_at timestamptz
)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = webhooks AS $$
#variable_conflict use_column
BEGIN
    RETURN QUERY
    WITH due AS (
        SELECT d.id AS d_id
        FROM deliveries d
        JOIN subscriptions s ON s.id = d.subscription_id
        WHERE d.status IN ('pending', 'failed')
          AND d.next_attempt_at <= now()
          AND s.active
        ORDER BY d.next_attempt_at
        LIMIT p_limit
        FOR UPDATE OF d SKIP LOCKED
    ),
    leased AS (
        UPDATE deliveries d
        SET next_attempt_at = now() + make_interval(secs => p_lease_seconds)
        FROM due
        WHERE d.id = due.d_id
        RETURNING d.id AS leased_id
    )
    SELECT d.id, d.tenant_id, d.subscription_id, d.event_id, d.event_type, d.payload, d.attempts,
           s.url, s.secret, s.previous_secret, s.previous_secret_expires_at
    FROM deliveries d
    JOIN subscriptions s ON s.id = d.subscription_id
    WHERE d.id IN (SELECT leased.leased_id FROM leased)
    ORDER BY d.created_at;
END;
$$;
-- +goose StatementEnd
DROP INDEX IF EXISTS deliveries_subscription_sequence_idx;
ALTER TABLE deliveries DROP COLUMN sequence;
ALTER TABLE subscriptions DROP COLUMN last_sequence;
