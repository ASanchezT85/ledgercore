-- Copyright 2025-2026 Alexander J. Sánchez T.
-- SPDX-License-Identifier: LicenseRef-Proprietary

-- +goose Up
-- Hash chain over audit_log (roadmap 6.35), one chain per tenant, same idea as
-- the journal chain (ledger-core 0014): chain_seq is a gap-free position,
-- prev_hash the previous entry_hash (32 zero bytes at the start) and entry_hash
-- the SHA-256 of the canonical form below. A deleted, edited or reordered row
-- breaks the chain even for someone who can switch the append-only trigger off;
-- anchoring the head outside the database (`audit-heads`) catches the rewrite
-- of a whole suffix. Format and runbook: docs/audit-log.md.
--
-- The link is assigned by a BEFORE INSERT trigger under a per-tenant advisory
-- lock held to COMMIT, so concurrent audited actions of one tenant serialize
-- (audit rows are written last in the action's transaction, so the wait is
-- short). Existing rows are chained here, in (occurred_at, id) order.
ALTER TABLE audit_log
    ADD COLUMN chain_seq  BIGINT,
    ADD COLUMN prev_hash  BYTEA,
    ADD COLUMN entry_hash BYTEA;

-- audit_entry_canonical is version 1 of the canonical text of a row: one line
-- per field, every line ending in a newline; free text and JSON are hex of
-- their UTF-8 bytes (JSON as PostgreSQL's jsonb text), NULL is an empty value.
-- +goose StatementBegin
CREATE FUNCTION audit_entry_canonical(r audit_log, p_seq bigint, p_prev bytea) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path = webhooks, pg_temp AS $$
    SELECT 'ledgercore.audit.v1' || E'\n'
        || 'tenant=' || r.tenant_id::text || E'\n'
        || 'chain_seq=' || p_seq::text || E'\n'
        || 'prev_hash=' || encode(p_prev, 'hex') || E'\n'
        || 'id=' || r.id::text || E'\n'
        || 'occurred_at=' || to_char(r.occurred_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') || E'\n'
        || 'actor=' || encode(convert_to(r.actor, 'UTF8'), 'hex') || E'\n'
        || 'action=' || encode(convert_to(r.action, 'UTF8'), 'hex') || E'\n'
        || 'resource_type=' || encode(convert_to(r.resource_type, 'UTF8'), 'hex') || E'\n'
        || 'resource_id=' || encode(convert_to(r.resource_id, 'UTF8'), 'hex') || E'\n'
        || 'before=' || coalesce(encode(convert_to(r.before::text, 'UTF8'), 'hex'), '') || E'\n'
        || 'after=' || coalesce(encode(convert_to(r.after::text, 'UTF8'), 'hex'), '') || E'\n'
        || 'request_id=' || coalesce(encode(convert_to(r.request_id, 'UTF8'), 'hex'), '') || E'\n'
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION audit_log_chain() RETURNS trigger
LANGUAGE plpgsql SET search_path = webhooks, pg_temp AS $$
DECLARE
    v_seq  bigint;
    v_prev bytea;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('ledgercore.audit_chain:webhooks:' || NEW.tenant_id::text, 0));
    SELECT a.chain_seq, a.entry_hash INTO v_seq, v_prev
    FROM audit_log a WHERE a.tenant_id = NEW.tenant_id ORDER BY a.chain_seq DESC LIMIT 1;
    NEW.chain_seq  := coalesce(v_seq, 0) + 1;
    NEW.prev_hash  := coalesce(v_prev, decode(repeat('00', 32), 'hex'));
    NEW.entry_hash := sha256(convert_to(audit_entry_canonical(NEW, NEW.chain_seq, NEW.prev_hash), 'UTF8'));
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- Chain the rows that exist. The append-only trigger and FORCE RLS are lifted
-- for this migration only (the owner runs it), as 0014 does for its backfill.
ALTER TABLE audit_log NO FORCE ROW LEVEL SECURITY;
ALTER TABLE audit_log DISABLE TRIGGER audit_log_no_update_delete;
-- +goose StatementBegin
DO $$
DECLARE
    r      audit_log;
    v_t    uuid;
    v_seq  bigint := 0;
    v_prev bytea  := decode(repeat('00', 32), 'hex');
    v_hash bytea;
BEGIN
    FOR r IN SELECT * FROM audit_log ORDER BY tenant_id, occurred_at, id LOOP
        IF v_t IS DISTINCT FROM r.tenant_id THEN
            v_t := r.tenant_id; v_seq := 0; v_prev := decode(repeat('00', 32), 'hex');
        END IF;
        v_seq := v_seq + 1;
        v_hash := sha256(convert_to(audit_entry_canonical(r, v_seq, v_prev), 'UTF8'));
        UPDATE audit_log SET chain_seq = v_seq, prev_hash = v_prev, entry_hash = v_hash WHERE id = r.id;
        v_prev := v_hash;
    END LOOP;
END;
$$;
-- +goose StatementEnd
ALTER TABLE audit_log ENABLE TRIGGER audit_log_no_update_delete;
ALTER TABLE audit_log FORCE ROW LEVEL SECURITY;

ALTER TABLE audit_log
    ALTER COLUMN chain_seq  SET NOT NULL,
    ALTER COLUMN prev_hash  SET NOT NULL,
    ALTER COLUMN entry_hash SET NOT NULL,
    ADD CONSTRAINT audit_log_chain_seq_key UNIQUE (tenant_id, chain_seq);

CREATE TRIGGER audit_log_chain
    BEFORE INSERT ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_chain();

-- verify_audit_chain recomputes a tenant's chain and returns one row per
-- problem, in chain order: seq_gap (chain_seq is not the row's position: a row
-- is missing or numbers were rewritten), prev_hash (does not link to the row
-- before) and entry_hash (the contents no longer hash to the stored value).
-- Read-only; SECURITY INVOKER, so it sees what the caller's tenant context
-- allows.
-- +goose StatementBegin
CREATE FUNCTION verify_audit_chain(p_tenant uuid)
RETURNS TABLE (chain_seq bigint, problem text, stored bytea, expected bytea)
LANGUAGE sql STABLE SET search_path = webhooks, pg_temp AS $$
    WITH c AS (
        SELECT a AS r, a.chain_seq AS seq, a.prev_hash AS prev, a.entry_hash AS hash,
               row_number() OVER (ORDER BY a.chain_seq) AS pos,
               coalesce(lag(a.entry_hash) OVER (ORDER BY a.chain_seq), decode(repeat('00', 32), 'hex')) AS want_prev,
               sha256(convert_to(audit_entry_canonical(a, a.chain_seq, a.prev_hash), 'UTF8')) AS want_hash
        FROM audit_log a WHERE a.tenant_id = p_tenant
    ), p AS (
        SELECT c.seq, 1 AS ord, 'seq_gap' AS problem, convert_to(c.seq::text, 'UTF8') AS stored, convert_to(c.pos::text, 'UTF8') AS expected
        FROM c WHERE c.seq <> c.pos
        UNION ALL
        SELECT c.seq, 2, 'prev_hash', c.prev, c.want_prev FROM c WHERE c.prev <> c.want_prev
        UNION ALL
        SELECT c.seq, 3, 'entry_hash', c.hash, c.want_hash FROM c WHERE c.hash <> c.want_hash
    )
    SELECT p.seq, p.problem, p.stored, p.expected FROM p ORDER BY p.seq, p.ord
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION IF EXISTS verify_audit_chain(uuid);
DROP TRIGGER IF EXISTS audit_log_chain ON audit_log;
DROP FUNCTION IF EXISTS audit_log_chain();
DROP FUNCTION IF EXISTS audit_entry_canonical(audit_log, bigint, bytea);
ALTER TABLE audit_log DROP COLUMN entry_hash, DROP COLUMN prev_hash, DROP COLUMN chain_seq;
