# ADR-026 — Integration credentials live sealed in the database

**Status:** accepted · **Date:** 2026-10-22 · **Builds on:** [ADR-017](ADR-017-public-signed-provider-callbacks.md), [ADR-025](ADR-025-back-office-platform-operators.md)

## Context
LedgerCore's own integrations (SMTP, SMS, IPinfo) were going to be read from
`.env`: a change meant an edit on the host and a restart, with no trail of who
changed what. Reconciliation sources already keep their callback secret sealed in
the database (ADR-017); the platform should do the same from the first
integration, not retrofit it later.

## Decision
- **One table, `identity.integration_secrets`** (migration `0013`): `provider`,
  `environment` (`sandbox` | `live`), `name`, `secret_enc`, `created_at`,
  `rotated_at`, `rotated_by`. It belongs to the platform: RLS has only the
  `system_access` policy, so a connection carrying a tenant context sees nothing.
- **No new crypto.** The value is sealed with the existing identity `keycrypt`
  (AES-256-GCM under `LEDGERCORE_MASTER_KEY`, `enc:v1:` envelope), with the AAD
  `integration:<provider>:<environment>:<name>`, so a blob cannot be moved to
  another key. The CHECK `secret_enc LIKE 'enc:v1:%'` keeps a plaintext row out.
  Without a master key, writes answer `503` and reads fail closed.
- **Contract in code** (`domain.IntegrationContracts`): the keys each integration
  asks for and which are required. Only contract keys can be stored. `ready` is
  "every required key is configured". Adding a provider is one entry.
- **Resolver** (`IntegrationService.Resolve`): database first, then
  `LEDGERCORE_<PROVIDER>_<NAME>`. The fallback applies **only to the environment
  the process serves** (`LEDGERCORE_INTEGRATION_ENV`, `live` by default), so a
  sandbox lookup never silently takes a live credential. Results and misses are
  cached for 30 s; a set or delete invalidates the provider and environment at
  once. Another instance sees a change within the TTL (no cross-instance
  invalidation; a shared bus is not worth it for a handful of rarely rotated keys).
- **Console/API** (platform operators only, session + CSRF):
  `GET /v1/backoffice/integrations` (state, source, who and when),
  `PUT` and `DELETE …/{provider}/{environment}/{name}`. **No endpoint returns a
  value**; `Resolve` is a Go call for LedgerCore's own code.
- **Audit** through the hash chain (6.35): `integration_secret.set`, `.rotate`,
  `.delete` under the platform tenant, actor `user:<operator>`, never the value.

## Consequences
- Rotation needs no deploy or restart; there is a trail of who rotated what.
- Update: `app.SMTPMailer` now resolves `smtp` on every send. Originally:
  nothing consumed the resolver yet: the SMTP and SMS transports (the LogMailer
  and LogSMS stay) and the IPinfo reader will call it when they land.
- Reconciliation sources keep their per-source secret as is; folding them into
  this store is optional and not done here.
- Losing `LEDGERCORE_MASTER_KEY` loses every stored value (the fallback variables
  still work). The KMS envelope stays the open item of 7.10.
