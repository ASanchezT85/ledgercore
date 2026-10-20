# ADR-017 — Public provider callbacks signed with per-source secrets

**Status:** accepted · **Date:** 2026-10-19 · **Scope:** `services/reconciliation`

## Context
ADR-012 put the callback inbox behind the platform's JWT: a tenant's own
integration had to receive the provider's webhook, check it, and relay it. Most
providers can only POST to a URL with a shared secret; they cannot mint a
LedgerCore token. ADR-012 left "per-source signing secrets and a public
endpoint" as a separate change. This is that change.

## Decision
1. **One signing secret per source** (`recon.callback_secrets`, one row per
   source, RLS by `tenant_id` like every recon table). The secret is
   `lccb_` + base64url(32 random bytes). It is stored only as AES-256-GCM
   ciphertext (`enc:v1:` blob, a recon-local copy of webhooks' keycrypt) under
   `LEDGERCORE_MASTER_KEY`, with AAD `tenant_id:source_id` so a blob cannot be
   moved to another row. A CHECK refuses anything that is not an `enc:v1:`
   blob, so a plaintext secret never reaches the table. Without a master key
   the service cannot create secrets; in `sandbox-public` it refuses to start
   (same as webhooks, R-002). Unlike webhooks there is no plaintext dev
   fallback: there are no legacy rows to read.
2. **Management endpoint** `POST /v1/reconciliation/sources/{id}/callback-secret`
   (JWT, `reconciliation:write`). It returns the new secret once: `201` the
   first time, `200` on a rotation. A rotation keeps the old secret valid for
   24 h (`previous_expires_at`), like webhook secrets. The audit row
   (`callback_secret.create` / `callback_secret.rotate`) is written in the same
   transaction and never carries the secret.
3. **Public endpoint** `POST /v1/reconciliation/public/{tenant_id}/sources/{source_id}/callbacks`,
   outside the JWT middleware. The provider sends
   `LedgerCore-Timestamp: <unix seconds>` and
   `LedgerCore-Signature: v1=<hex HMAC-SHA256(secret, timestamp + "." + raw_body)>`;
   several comma-separated `v1=` values are accepted, so a sender can sign with
   both secrets during a rotation. The timestamp must be within 300 s of the
   server clock. The raw body is read with the same cap as every JSON body
   (`httpx.MaxBodyBytes`), the MAC is compared with `hmac.Equal` against the
   current and the unexpired previous secret, and only then is the body decoded
   and handed to the same `ReceiveCallback` as the authenticated route (dedup,
   `409` on payload mismatch, statement row).
4. **The URL names the tenant.** The secret lookup runs in a tenant
   transaction for the URL's `tenant_id` (`SET LOCAL app.tenant_id`), so RLS
   decides what is visible. There is no `SECURITY DEFINER` function: a URL
   that pairs tenant B with tenant A's source finds no secret.
5. **No oracle.** Every authentication failure — malformed ids, unknown tenant
   or source, no secret, missing or malformed headers, stale timestamp, wrong
   signature — answers the same `401 unauthorized` with the same message.
6. **Rate limiting** stays at the gateway: `/v1/reconciliation` is already
   routed to this service with the global per-IP limit. No new router.

## Consequences
- (+) A provider can deliver straight to LedgerCore; the tenant no longer
  needs a relay.
- (+) Both routes share the inbox, so dedup and the evidence trigger
  (ADR-012, I-11d) hold for public deliveries too.
- (−) The tenant id is in the URL. It is not a secret (the signature is the
  credential), but it is visible to whoever sees the URL.
- (−) Replays inside the 300 s window are absorbed by the inbox dedup, not
  refused by the signature check; that is enough because the event id makes
  the replay a counted duplicate.
- (−) One secret per source. A provider that needs several concurrent keys
  rotates instead.
