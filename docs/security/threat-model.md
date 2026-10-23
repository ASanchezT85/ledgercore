# Threat model (STRIDE, per service)

Roadmap 7.10. This is the written model the security programme is measured
against: what we protect, from whom, where the trust boundaries are, and for each
service what can go wrong in each STRIDE category, what stops it today and what
is still open. It is a living document: any change that adds a route, a
credential type, a queue or a third party updates the relevant table in the same
PR.

LedgerCore holds other people's balances. The worst outcomes, in order, are
(1) money or balances changed by someone who should not be able to, (2) one
tenant reading or touching another tenant's data, (3) history rewritten without
a trace, (4) the service unavailable when a customer needs to move money.

Status column: **in place** (shipped), **7.10-N** (step N of the security
programme, see [Programme status](#6-programme-status)), **open** (known gap).

## 1. Scope and assumptions

**Assets.** Ledger data (accounts, postings, holds, balances, the journal hash
chain); credentials (API secrets, console passwords, TOTP seeds, recovery codes,
webhook secrets, the master key, the JWT signing keys); tenant isolation; the
audit trail; availability.

**Actors.**

| Actor | Capability assumed |
|---|---|
| Anonymous internet client | Can reach the public gateway and the console, send arbitrary requests, replay captured ones. |
| Tenant integrator (valid credential) | Holds one tenant's API key + secret with some scopes; may be malicious or compromised. |
| Tenant console user | Holds a role (owner, admin, operator, viewer, auditor); may be phished or leave the company. |
| Tenant webhook receiver | Controls the URL we deliver to, and what DNS says about it. |
| Provider (payment/bank) | Posts signed callbacks to reconciliation; may be compromised or replayed. |
| Insider with host or database access | Can read process memory, the database and backups. Only partly in scope (see 3.7). |
| Other tenants | Share the same processes and database; must see nothing of each other. |

**Trust boundaries.**

```
internet ─┬─> [gateway: Traefik, TLS, per-IP rate limit] ─> identity / ledger-core / reconciliation / webhooks
          └─> [console: Next.js]  ─(server-side proxy)─────> identity
                                                              │
 services ──(X-Internal-Token)──> identity /internal verify   │   services ─> PostgreSQL (one schema and one
 webhooks ──────────────────────> customer URLs (outbound)    │   runtime role per service, RLS forced)
 services <──> NATS JetStream (outbox / consumers)            ┘
```

**Assumptions.** TLS terminates at the gateway and the services are not
reachable except through it and the internal network. Secrets arrive through the
environment, never from the repository (gitleaks gate). Postgres roles follow
[postgres-role-model.md](../postgres-role-model.md): the migrator owns the schema,
each service connects as its own `NOBYPASSRLS` role.

## 2. Cross-cutting controls

| Control | Where | Notes |
|---|---|---|
| Row-level security forced on every tenant table | all schemas | A query without tenant context sees nothing; tests run as the runtime role. |
| Append-only guards | ledger postings, `audit_log` | Triggers reject UPDATE/DELETE/TRUNCATE; the ledger ones have a maintenance bypass for `ledgercore_maint` only. |
| Journal hash chain + daily anchor | ledger-core, host | [ledger-hash-chain.md](../ledger-hash-chain.md). Detects rewriting; the anchor is kept outside the database. |
| Signed requests (HMAC, 300 s window, one-use nonce) | ident middleware → identity | [ADR-023](../adr/ADR-023-signed-requests-with-api-credentials.md). |
| Console sessions: Argon2id, mandatory TOTP, progressive lockout, CSRF | identity | [ADR-021](../adr/ADR-021-console-users-and-sessions.md), [ADR-022](../adr/ADR-022-mandatory-totp-second-factor.md). |
| Per-credential IP allow-list (observe, then enforce) | ident middleware → identity | Roadmap 7.7. |
| Strict request parsing | httpx | Unknown JSON fields and unknown query parameters are `400`; 1 MiB body cap. |
| Opaque 5xx | httpx, every service | `internal` errors never carry detail; a test drives every ledger-core read route over a store that fails with driver-looking errors (7.10-2). |
| Security headers + HSTS | every API and the console | 7.10-1. |
| Gateway rate limit per IP | Traefik | ~20 req/s per IP; 5/min signup. Inside the services, in the shared `ident` middleware (7.10-4): 50 req/s per client address, 100 req/s per credential or user, and an address with more than 10 refused authentications gets `429` before identity is asked anything. Per replica, in memory. |
| Audit of privileged actions, one row per change | every service | `libs/go/audit`, written in the same transaction as the change. Refused signed requests are audited too, and anomalies raise `security_alerts` rows (7.10-5). |
| Secrets in the repository | CI | gitleaks gate. |
| Dependency vulnerabilities | CI | `govulncheck` per module, Dependabot. |

## 3. Per service

### 3.1 Gateway (Traefik)

| | Threat | Mitigation | Status |
|---|---|---|---|
| S | Client spoofs `X-Forwarded-For` to dodge IP limits or the allow-list. | The services read the TCP peer and honour `X-Forwarded-For` only from `LEDGERCORE_TRUSTED_PROXIES`, read from the right. | in place (7.7) |
| T | Request altered in transit. | TLS at the gateway; HMAC over method, path, query and body hash. | in place |
| R | A caller denies a request. | Request id on every response and log line; every refused signed request and failed login is audited with its code. | in place (7.10-5) |
| I | Internal routes exposed (`/internal`, admin). | The verification route is not routed by the gateway; admin routes need `X-Admin-Token`, internal ones `X-Internal-Token`. | in place |
| D | Flood from one address. | Per-IP rate limit and a stricter bucket on signup. A volumetric distributed flood is a provider/CDN concern. | in place; volumetric DDoS open |
| E | CORS mirrors any origin. | `httpx.CORS` allows only `LEDGERCORE_CORS_ORIGINS` (the sandbox defaults it to its own domain) and never credentialed requests: the API takes bearer tokens and signatures, not cookies. Empty mirrors any origin, for local development. The console reaches identity's session routes through its own server. | in place (audit 2026-10-22) |
| S | Console server off-host (Vercel) reports a fake client address. | `X-Ledgercore-Client-Ip` is believed by identity and by the gateway only next to `X-Ledgercore-Console-Token` (`LEDGERCORE_CONSOLE_TOKEN`, constant-time compare); the gateway strips `X-Forwarded-For` from hosts it does not trust. The console-only identity routes are published only with that token. | in place (audit 2026-10-22) |

### 3.2 Console (Next.js)

| | Threat | Mitigation | Status |
|---|---|---|---|
| S | Stolen session cookie. | `HttpOnly; Secure; SameSite=Lax`, only the hash stored, 30-min idle and 12-h absolute lifetime. | in place |
| S | Phished password. | Mandatory TOTP; single-use recovery codes; progressive lockout; every failed login audited. No new-device alert for console users yet (the new-address alerts are for API credentials). | in place; new-device alert open |
| T | CSRF on state-changing calls. | `X-CSRF-Token` on every non-GET; identity refuses requests carrying `Origin`. | in place |
| T | XSS reads the session or acts as the user. | CSP (`script-src 'self'` plus the framework's inline bootstrap, `frame-ancestors 'none'`, `object-src 'none'`, `base-uri 'self'`), React escaping, no secret in `localStorage`. | in place (7.10-1); nonce-based CSP open |
| R | A user denies an action. | Every privileged action carries the actor and request id in `audit_log`. | in place |
| I | API secret shown again, cached or logged. | Shown once, `Cache-Control: no-store` on the response. | in place |
| I | Referrer or framing leaks. | `Referrer-Policy`, `X-Frame-Options` and `frame-ancestors`, `Permissions-Policy`. | in place (7.10-1) |
| D | Expensive pages hammered. | Static where possible; gateway limit. | in place |
| E | A viewer reaches an owner action. | Role → scope mapping is enforced by the services, not the UI. | in place |

### 3.3 identity (:8082)

The most sensitive service: it owns credentials, sessions and the signature check.

| | Threat | Mitigation | Status |
|---|---|---|---|
| S | Credential stuffing / password guessing. | Progressive lockout per account and per IP **before** the hash is checked; identical responses whether or not the account exists. | in place |
| S | Stolen API key id. | The id alone proves nothing: every request needs the HMAC with the secret, which never travels. | in place |
| S | Replay of a captured signed request. | 300 s window + atomic one-use nonce per credential. | in place |
| S | A caller other than our services reaches the verify route. | `X-Internal-Token`, constant-time compare, closed when unset. | in place |
| T | Credential secret altered or moved at rest. | AES-256-GCM with the credential id as additional data, so a ciphertext cannot be moved to another row. | in place |
| T | Audit rows edited. | Immutable trigger. A hash chain over `audit_log` is roadmap 6.35. | in place; chain open (6.35) |
| R | Login, 2FA, lockout, credential and rejection events not recorded. | Audited: login success and failure, logout, 2FA events, credential create/rotate/revoke, allow-list changes and rejections, and (7.10-5) every refused signed request (`signature.rejected`, with code and address; under the nil tenant and without the claimed key when the key id is unknown). Accepted requests are not one row each: only a credential's first use and its new addresses are. | in place (7.10-5) |
| I | Account enumeration. | Same body and same work for unknown email and wrong password; the invitation `409` is role-gated and accepted (ADR-021). | in place |
| I | Master key or JWT signing key leak. | Environment only, never logged; signing keys and secrets sealed with the master key. Per-envelope keys under a KMS are out of scope for now (see §5). | in place; KMS open |
| D | The verify call is a hop on every request. | 3 s client timeout, fail closed to `503`; per-address, per-failure-burst and per-principal limits in the ident middleware (7.10-4) keep a flood of bad signatures from reaching it. | in place (7.10-4) |
| E | Privilege escalation through roles. | The wildcard scope and `ledger:frozen_override` are never granted to a user; admins cannot manage owners; a tenant always keeps one owner; nobody resets their own 2FA. | in place |
| E | Admin bootstrap token abuse. | `X-Admin-Token` compared in constant time; closed when unset; the deployment refuses to start without a strong one. | in place |

### 3.4 ledger-core (:8081)

| | Threat | Mitigation | Status |
|---|---|---|---|
| S | Request as another tenant. | The tenant comes only from the verified claims; RLS on every table; never from the body. | in place |
| T | Unbalanced or altered postings. | Per-asset balance check in the domain **and** the database; postings immutable; reversals instead of edits (ADR-008). | in place |
| T | Replayed or conflicting write. | Idempotency keys with a request hash; `409 idempotency_conflict` on mismatch. | in place |
| T | History rewritten by someone with database access. | Journal hash chain and a daily anchor held outside the database. | in place |
| R | "I never made that adjustment." | Maker-checker on adjustments with `self_approval` refused; actor in the audit log. | in place |
| I | SQL, schema names or stack traces in an error. | Domain errors map to fixed codes, the rest is `500 internal`; `mapErr` no longer returns constraint names or driver text; a test drives every read route with a poisoned store. | in place (7.10-2) |
| I | PII in metadata. | Metadata is scalar-only, size-capped, PII-screened, optionally allow-listed per ledger. | in place |
| D | Hot-account contention, huge listings. | Per-account ordering, keyset pagination with a hard cap (200), 1 MiB bodies. | in place |
| E | A read-only credential posts money. | Scope check per route; `ledger:frozen_override` is its own scope. | in place |

### 3.5 reconciliation (:8083)

| | Threat | Mitigation | Status |
|---|---|---|---|
| S | Forged provider callback. | Public route outside the JWT, authenticated by the source's own signing secret (stored encrypted), tenant and source in the path; anything else under `/public/` falls back to normal auth ([ADR-017](../adr/ADR-017-public-signed-provider-callbacks.md)). | in place |
| T | Callback or statement replay or alteration. | Signed payload with timestamp; `event_id` dedup with payload comparison (`409` when the same id arrives with a different body). | in place |
| T | Malicious CSV import. | 10 MiB cap, strict parsing, inside a tenant transaction. | in place |
| R | Disputed match decision. | Match rules are versioned (ADR-010); callback-secret changes and purges are audited with their actor. | in place |
| I | Callback errors reveal what exists. | Opaque, uniform answers for unknown source and bad signature. | in place |
| D | Callback flood on an unauthenticated route. | Gateway per-IP limit; the signature is checked before any work; per-address limit inside the service (7.10-4). | in place (7.10-4) |
| E | A callback books to the wrong ledger. | The source is bound to a tenant and a ledger; a callback can only create statement rows for that source. | in place |

### 3.6 webhooks (:8084)

| | Threat | Mitigation | Status |
|---|---|---|---|
| S | Event forged towards a receiver. | `X-LedgerCore-Signature: t=…,v1=…` (HMAC-SHA256 over `t.body`); the receiver rejects stale `t`; during a rotation both secrets sign. | in place |
| T | Payload altered. | Same signature. | in place |
| T | A redirect replays the signed body to a third party. | At most 3 redirects, same host only, never https → http. | in place (7.10-3) |
| R | Delivery disputes. | Per-attempt status, attempts and last error stored; retries visible by API. | in place |
| I | **SSRF**: a tenant points the URL at internal services or cloud metadata. | URL checked at creation (no credentials, no `localhost` or internal names, no private/reserved literal IP) and the **resolved** IP checked at connect time on every hop, including IPv4-mapped, NAT64, 6to4 and Teredo forms; no proxy. The connect-time check is what defeats DNS rebinding. | in place (7.10-3) |
| I | Secret in a response. | The webhook secret is returned once, at creation or rotation. | in place |
| D | A slow or hostile receiver ties up workers. | 10 s timeout, bounded response read, backoff schedule, dead-lettering, lease on claims. | in place |
| E | Subscribing to another tenant's events. | Subscriptions and deliveries are RLS-scoped; events carry the tenant. | in place |

### 3.7 Data plane: PostgreSQL, NATS, host, backups

| | Threat | Mitigation | Status |
|---|---|---|---|
| S | A service connects as another's role. | One role and password per service; no cross-schema queries. | in place |
| T | Event tampered with or duplicated on the bus. | Transactional outbox (an event exists iff the change committed); consumers are idempotent. NATS authentication and TLS inside the private network are not enabled. | in place; NATS auth open |
| R | Operator changes data directly. | Append-only guards; operator subcommands run as the maintenance role and are audited with actor `operator`. | in place |
| I | Backup or database dump read. | Backups are piped through `age` before leaving the host (`ledgercore-backup`); secret columns are also encrypted at the application layer. | in place |
| I | Host compromise reads the master key. | The key lives in the container environment. Mitigation is host hardening ([host-hardening.md](../host-hardening.md)); an envelope/KMS design would shrink the blast radius (§5). | open |
| D | Disk full, host down. | Disk check with alert, restart policy, daily backup and a restore drill ([backups.md](../backups.md)). | in place |
| E | SSH or host takeover. | Keys only, fail2ban, firewall 22/80/443, automatic security updates. | in place |

## 4. Anomaly detection

Detection is part of the model, not an extra. Every refused authentication is
audited with its code. Three signals raise an alert row in the append-only
`security_alerts` table (and a `security alert` log line); owners and admins read
their tenant's with `GET /v1/security-alerts`, the operator reads the rest in the
table:

1. **New key** (`credential_first_use`, info): a credential's first accepted request.
2. **New IP** (`credential_new_ip`, warning): an accepted request from an address
   the credential never used (separate from the allow-list's observe mode, which
   counts addresses *outside* a configured list).
3. **Burst of rejections** (`rejection_burst`, high): 20 refusals from one address
   or against one credential inside a 5-minute window, raised once.

Limits: no external channel (email, Slack, PagerDuty arrive with 7.9); failed
console logins are audited and locked out but do not raise alerts; the counters
are per window, so a slow, distributed guess stays under the threshold (the
per-address failure limit and the lockout are the controls there). Status: done (7.10-5).

## 5. Out of scope here, on purpose

- **Envelope encryption of secrets under a KMS.** Secrets at rest (credential
  secrets, TOTP seeds, webhook and callback secrets, JWT signing keys) are sealed
  with AES-256-GCM under one master key from the environment, with the row id as
  additional data. Moving to a per-secret data key wrapped by a KMS (so the host
  never holds the key that unwraps everything, and rotation does not re-encrypt
  every row) waits for budget. The sealing code is already isolated in each
  service's `keycrypt` package, which is the seam to swap.
- **External penetration test or code review.** Not done; the repository's
  [SECURITY.md](../../SECURITY.md) says so. This model is the brief for it.
- **Hash-chained audit log.** `audit_log` is immutable at the database level but
  not chained, so a database superuser could still rewrite it undetected. That
  is roadmap 6.35, which goes together with 7.10.
- Legal and regulatory compliance (PCI, SOC 2, GDPR): the adopter's job.

## 6. Programme status

| Step | Item | Status |
|---|---|---|
| 7.10-1 | Security headers and HSTS on every API and the console | done |
| 7.10-2 | Sanitised errors, with a test over the 5xx paths | done |
| 7.10-3 | Webhook signing and SSRF guard | done |
| 7.10-4 | Rate limits per key and per IP in the shared middleware | done |
| 7.10-5 | Authentication audit and anomaly alerts | done |
| 7.10-6 | This document | done |

Review this model at every minor release and whenever a service gains a public
route, a credential type or an outbound call.
