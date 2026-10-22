# ADR-021 — Console users, server-side sessions and progressive lockout

**Status:** accepted · **Date:** 2026-10-21 · **Amends:** [ADR-006](ADR-006-auth-by-token-exchange.md)

## Context
ADR-006 made the API key the only credential: the console asked for it, traded
it for a 15-minute JWT and kept it in `sessionStorage` (or `localStorage`, "remember
this device"). That is the right credential for an integration and the wrong one
for a person: a key never expires on its own, belongs to nobody, cannot be told
from a colleague's, and was sitting in the browser. LedgerCore holds other
people's money, so access control is P0 (roadmap 7.2, with 2FA in 7.3 on top).

## Decision
- **Users belong to a tenant** (`identity.users`): email unique across the
  platform, Argon2id password hash (19 MiB, t=2, p=1, 16-byte salt, the OWASP
  minimum; the hash carries its parameters so they can be raised later), status
  `invited` / `active` / `disabled`.
- **Five roles** that map to the scopes the services already enforce, so no
  other service changes: `owner` and `admin` (read+write on everything),
  `operator` (read+write ledger and reconciliation, read webhooks), `viewer`
  (read ledger and reconciliation), `auditor` (read on all three). The
  wildcard and `ledger:frozen_override` are never granted to a user. An owner
  manages everyone; an admin manages operators, viewers and auditors; a tenant
  always keeps one active owner.
- **Invitations and resets are one-time tokens**: 256 random bits, only the
  SHA-256 stored, consumed by one atomic `UPDATE` (invitation 7 days, reset 1
  hour). The email goes through a `Mailer` interface; the only implementation
  until the SMTP transport (7.9) writes to the service log.
- **Password policy**: 12–128 characters, not on a common-passwords list, not
  one repeated character, not the email.
- **Login opens a server-side session**: random token in an `HttpOnly; Secure;
  SameSite=Lax` cookie (only its hash stored), CSRF token required in
  `X-CSRF-Token` on every non-GET request, 30-minute idle timeout that slides
  and a 12-hour absolute lifetime. The session **mints the same JWT** (`sub`
  `user:<id>`, scopes from the role, 15 minutes) that the services already
  validate against the JWKS: ADR-006's validation path is untouched.
- **Progressive lockout runs before the password is checked.** Counters per
  account and per IP, both keyed by a hash (an unknown email gets a counter too,
  so responses are identical whether or not the account exists). The first 5
  failures per account (20 per IP) are free; each next one doubles the wait
  from 30 s to a 15-minute cap, and during a wait not even the correct password
  gets in. Failed logins take the same hashing work whatever the reason.
- **Hook for 2FA (7.3):** a session has a `state`. Login creates it as
  `password_verified` when a `SecondFactor` policy says the user needs one and
  as `active` otherwise (today: always); only `active` sessions authorize
  anything. 7.3 supplies the policy and calls `CompleteSecondFactor`.
  Done: [ADR-022](ADR-022-mandatory-totp-second-factor.md) (mandatory TOTP).
- **Session endpoints are not browser-facing.** The console's Next server
  proxies them under its own origin (so the cookie lives there) and identity
  refuses any request that carries an `Origin` header. That closes the door the
  dev CORS middleware (mirrors any origin, with credentials) would otherwise
  leave open.
- **API keys stay for integrations.** `POST /v1/auth/token` is unchanged; the
  console no longer stores a key to sign in. The demo mode keeps working (no
  session, mock data).

## Consequences
- (+) A leaked laptop or a departed colleague is a disabled user, not a rotated
  key shared by the whole team; every authentication event is in the audit log
  (no secrets, no emails).
- (+) The other three services need no change.
- (−) Until 7.9 there is no SMTP: invitation and reset links are written to the
  log of identity, so a public sandbox's owner cannot receive them unless the
  operator relays the link.
- (−) The IP lockout assumes a trustworthy client IP; behind the gateway and the
  console that means `LEDGERCORE_TRUST_FORWARDED_FOR=true`, otherwise every
  console login shares one address.
- (−) Inviting an email that already belongs to another tenant answers `409`,
  which tells a tenant admin that the address exists somewhere. Accepted: it is
  an authenticated, role-gated action, and the sandbox signup already did this.
