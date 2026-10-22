# ADR-023 — API credentials (key + secret) and a signature on every request

**Status:** accepted · **Date:** 2026-10-21 · **Amends:** [ADR-006](ADR-006-auth-by-token-exchange.md)

## Context
ADR-006 made one string, `lk_<env>_…`, both the identifier and the proof: whoever
reads it once (a log line, a screenshot, a shell history) can mint tokens until
somebody notices. The JWT it buys is a bearer token, so a copy of it is good for
15 minutes and nothing ties it to the request that carries it. LedgerCore moves
other people's money; "a single value obtains a token" and "the token is enough"
are not acceptable (roadmap 7.6).

The fix is the model the payment APIs use: a **public key id plus a secret that
never travels**, and an **HMAC over each request** (method, target, body, time,
a one-use nonce). A tampered or replayed request fails even over a hostile
network or through a logging proxy.

The hard part is not the format, it is *where the HMAC is verified*. Verifying
needs the secret in the clear, and today only `identity` knows credentials: the
three other services validate a JWT against a public JWKS and never see a secret.

## Options for where the signature is verified
- **(a) Every service asks identity for the secret** and caches it briefly.
  Fast, but the plaintext secret now lives in the memory of four processes,
  revocation is only as fresh as the cache, and the nonce store has to be shared
  anyway (a replay can land on another service or replica).
- **(b) A shared middleware sends the request's *signature material* (never the
  body, never the secret) to an internal endpoint of identity**, which looks the
  credential up in the database, verifies the HMAC, consumes the nonce and
  answers with the tenant, environment and scopes. One extra hop per request.
- **(c) Verify only at token exchange**, and issue a JWT tied to the key. This is
  the cheapest, but the signature then protects one call per 15 minutes and
  none of the money-moving ones. It does not satisfy "a signature on every
  request" and is rejected on its own.

## Decision
**Option (b).** It is the only one where the secret exists in plaintext in exactly
one process, revocation and expiry are read from the database on every request,
and the replay guard is a single atomic `INSERT` that every service and replica
shares.

- **Credential.** `api_key` is a public id `ak_<env>_<20 base62>`; `api_secret`
  is `as_<env>_<48 base62>` (≈286 bits), shown **once** in the response of the
  creation call. The secret is stored **encrypted** with the master key
  (`LEDGERCORE_MASTER_KEY`, AES-256-GCM through `keycrypt`, additional data = the
  credential id), not hashed, because the server must recompute the HMAC. A
  credential belongs to a tenant and one environment (`sandbox` | `live`), has a
  closed scope list (**required** at creation, no default; never the wildcard), an `expires_at` (default 180 days, at most 365) and `revoked_at`.
  `allowed_cidrs` + `ip_mode` are the per-credential IP allow-list (roadmap 7.7, below).
- **Rotation with overlap.** `POST /v1/api-credentials/{id}/rotate` mints a new
  credential with the same name, environment and scopes and shortens the old
  one's `expires_at` to `now + overlap` (default 24 h, at most 7 days). Both work
  during the overlap, so clients deploy the new pair without downtime; revoking
  the old one early is always possible.
- **Request signature.** Headers `X-Api-Key`, `X-Timestamp` (unix seconds),
  `X-Nonce` (16–64 of `[A-Za-z0-9_-]`) and `X-Signature` =
  `hex(HMAC-SHA256(secret, canonical))` with

  ```
  canonical = "LC1-HMAC-SHA256" \n METHOD \n host \n path \n query \n api_key
              \n timestamp \n nonce \n idempotency_key \n hex(sha256(body))
  ```

  `host` is the lower-cased `Host` the client connected to, `path` is re-encoded
  segment by segment (so `%2F` never collapses into `/`), `query` is the decoded
  pairs sorted by key then value and re-encoded with RFC 3986 (**the query is
  signed**, which the Cashela partners API does not do) and `idempotency_key` is
  the `Idempotency-Key` header or empty. The test vectors in
  `contracts/test-vectors/request-signatures.json` are normative: Go, the
  TypeScript SDK and the PHP SDK all pass the same file.
- **Checks, in this order**, all in identity: the four headers parse; the key id
  exists and its environment matches the one the *calling service* declares
  (`LEDGERCORE_API_ENVIRONMENT`) — a sandbox key never enters production, and the
  environment is also inside the key id and the signed host; the HMAC matches
  (constant time; an unknown key id still pays for an HMAC so timing does not
  reveal it); only then the state is read, so only a holder of the secret learns
  `credential_revoked` / `credential_expired`; the timestamp is within ±300 s;
  the nonce is unused — `(credential_id, nonce)` is a primary key and the nonce
  is kept 600 s (twice the window), so a replay is `nonce_reused` even through a
  different service. The nonce is consumed *after* the HMAC passes, so an
  unauthenticated caller cannot burn nonces.
- **Wire.** `libs/go/ident` (the module every service already imports for auth)
  gets the signed path inside `RequireAuthConfig`: the middleware buffers the
  body (bounded; 1 MiB, 10 MiB on the reconciliation import), hashes it, puts it
  back, and calls `POST {identity}/internal/v1/signatures/verify` with a shared
  `X-Internal-Token`. The route is not published by the gateway. The answer
  carries `tenant_id`, `environment`, `scopes`, `credential_id`; the middleware
  builds the same `ident.Claims` the JWT path builds, so `RequireScope` and every
  handler are unchanged. Console users keep their 15-minute JWT (a browser cannot
  hold a signing secret); the signature is for integrations.
- **Fail closed.** If identity cannot be reached, answers 5xx, or the internal
  token is not configured, a signed request gets `503 service_unavailable`;
  nothing falls back to "accept because we could not check".
- **Latency and cache.** One loopback/VPC hop plus two indexed queries (credential
  by key id, nonce insert): budgeted at under 5 ms p99 in the same host or VPC.
  There is deliberately **no verification cache**: revocation, expiry and the
  nonce must be read on every request. If identity becomes the bottleneck, scale
  it horizontally (it is stateless over Postgres) before caching anything.
  Availability of the money services now includes identity's; it was already a
  dependency for token exchange and the JWKS.
- **Transition for the old keys.** `lk_` keys and their JWTs keep working until
  **2027-02-01**. Until then every old-key token issuance and every request
  carrying such a token answers with `Deprecation: true`, `Sunset: Mon, 01 Feb
  2027 00:00:00 GMT` and a `Link` to the migration note, and writes a
  `deprecated api key used` warning to the log with the key id. From the sunset
  date they answer `401 legacy_credential_retired`; an operator can cut over
  earlier with `LEDGERCORE_LEGACY_API_KEYS=deny`. Console-user JWTs are not
  affected.

## Consequences
- (+) A leaked request, log or token is useless for another request; a leaked
  key id alone is useless. Tampering with the method, path, query, body,
  idempotency key or target host breaks the signature; replays hit the nonce.
- (+) The plaintext secret is in memory only in identity, only during a verify,
  and never reaches the other services, the logs or the audit trail.
- (+) Revocation and expiry are immediate.
- (−) One more network hop and two queries on every integration request, and
  identity is on the critical path of all four services. Mitigated by keeping
  identity small and stateless and by the fail-closed rule being loud (503).
- (−) The master key now also protects every API secret: losing it means
  re-issuing all credentials, and it must be backed up like the signing keys
  (see `docs/backups.md`).
- (−) Clients must keep their clock within ±300 s and send the exact bytes they
  hashed; proxies that rewrite the `Host` header break the signature (the
  gateway keeps it).
- (−) Rate limiting of failed signatures is not part of this decision (the gateway).

## Amendment — IP allow-list per credential (roadmap 7.7)
- **Policy.** `allowed_cidrs` (IPv4 and IPv6, canonical CIDR text, at most 50, `/0`
  refused) and `ip_mode` live on the credential. An empty list means "any
  address". `observe` lets a request from outside the list through and records
  it; `enforce` answers `403 ip_not_allowed`. A new `live` credential that comes
  with a list is born in `enforce`, every other one in `observe`; enforcing an
  empty list is refused (it would read as a protection and do nothing).
- **Where.** The check is in identity's `Verify`, right after the tenant check and
  before the nonce is consumed, so it keeps the rule above: only a holder of the
  secret learns anything about the list, and an unauthenticated caller writes no
  rows. The shared middleware sends `client_ip`; an empty or unparseable one
  never matches a non-empty list.
- **Real client address.** The middleware takes the TCP peer. Only if the peer is
  in `LEDGERCORE_TRUSTED_PROXIES` does it read `X-Forwarded-For`, walking it from
  the right until the first address that is not a trusted proxy; everything the
  client wrote to the left of that is ignored. With the variable unset the header
  is never believed. (The console login lockout keeps its own
  `LEDGERCORE_TRUST_FORWARDED_FOR` switch from 7.2.)
- **Evidence.** Each distinct address outside the list is one counted row in
  `api_credential_ip_events` (`observed` | `rejected`, RLS like the credentials),
  so a noisy client costs one row; each rejection also writes an
  `api_credential.ip_rejected` audit row with the code, and each list change an
  `api_credential.ip_allowlist.update` row with before and after.
- **Not decided here.** Production credentials without a list are still accepted
  (the list is opt-in per credential); making a list mandatory for `live` is a
  one-line policy change in `CredentialService.Create` if the owner wants it.
