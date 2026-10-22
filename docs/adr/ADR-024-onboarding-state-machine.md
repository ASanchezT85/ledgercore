# ADR-024 — Account onboarding: a verification state machine in front of every credential

**Status:** accepted · **Date:** 2026-10-21 · **Builds on:** [ADR-021](ADR-021-console-users-and-sessions.md), [ADR-022](ADR-022-mandatory-totp-second-factor.md), [ADR-023](ADR-023-signed-requests-with-api-credentials.md)

## Context
Until now a tenant came from the admin API (trusted, by hand) or from the public
sandbox signup (a throwaway trial). LedgerCore is going to be sold to several
businesses, each of which signs up by itself, so a tenant must prove who is
behind it before it can operate — and an account must pass a verification
process before it touches real money. The owner asked for the shape of Cashela's
onboarding **without KYC**: company or person data (country, state, city,
address, postal code), email verification, phone verification and 2FA; then a
review. Decision D1 (changeable): with email, phone and 2FA verified the account
gets **sandbox** credentials; **live** credentials exist only once the back
office approves it (roadmap 7.4, 7.5).

## Decision
- **One row per tenant, `tenant_accounts`, holds the status** and the signup data
  (kind company/person, legal name, registration number, tax id, country,
  region, city, address, normalized postal code, website, E.164 phone). The
  statuses and the only edges between them:

  ```
  registered → email_verified → mfa_enrolled → sandbox → under_review → approved
                                                           under_review → rejected → under_review
                                                           approved ⇄ suspended
  ```

  `domain.CanTransition` is the single place that knows the edges; the store
  moves with `UPDATE … WHERE status = <from>`, so a stale move is
  `ErrInvalidTransition` (`409`), never a skipped step.
- **The first four statuses follow facts, not an order.** An email code, a
  confirmed owner authenticator and a phone code can happen in any order — login
  forces the authenticator before any console action (ADR-022), so the phone step
  (which needs a session) naturally comes after it, while the email code is
  public. `AdvanceAccount` re-reads the facts under a row lock and walks the
  status as far as they allow, auditing each step. It runs after the email
  verification, after the phone verification and after an authenticator is
  confirmed.
- **Fail closed.** A tenant **without** a `tenant_accounts` row, or with an
  unknown status, is allowed nothing. The migration backfills what exists (no
  TTL → `approved`: created through the admin API; with a TTL → `sandbox`: the
  public sandbox), `CreateTenant` (admin API) inserts `approved` and the
  sandbox signup inserts `sandbox`; every other insert path gets no row.
- **Two gates, one rule (`requireAccountFor`).** Sandbox credentials need
  `AllowsSandbox` (`sandbox`, `under_review`, `approved`, `rejected`); live ones
  need `AllowsLive` (`approved` only). The rule is applied when an API credential
  or a legacy `lk_` key is **created**, when a credential is **rotated**, when a
  signed request is **verified** (so withdrawing approval stops live signatures
  at once, even with a valid unexpired credential) and when a legacy key is
  exchanged for a token. The console JWT is minted `sandbox` until the account is
  `approved`.
- **Suspension reuses the tenant status.** `approved → suspended` also sets
  `tenants.status = suspended`, which login, sessions, token exchange and
  signature verification already refuse; reinstating sets it back to `active`.
- **Codes for the email and phone steps** (`verification_codes`): 6 digits from
  `crypto/rand`, stored only as `SHA-256(row id ‖ ':' ‖ code)`, valid 10
  minutes, single use, dead after 5 wrong guesses (the counter commits even
  though the answer is "no"), and a newer code revokes the older. Asking for
  another is limited per channel to one per 60 s and 5 per hour, serialised by a
  lock on the account row. The public routes answer identically for an unknown
  address, a wrong code and an expired one, and resending always answers `202`.
- **Transports behind interfaces, no providers.** `Mailer` (already there, 7.9
  brings SMTP) and a new `SMSSender` whose only implementation, `LogSMS`, writes
  the text to the service log like `LogMailer` does for email. No real provider
  is integrated.
- **Server-side validation** of the form (`domain.AccountProfile.Normalize`):
  ISO 3166-1 country, trimmed bounded text without control characters, postal
  code checked per country for twelve of them and by a generic rule elsewhere,
  E.164 phone, `http(s)` website. There is **no** country → state → city cascade:
  that needs a geographic dataset we do not ship; region and city are bounded
  free text the back office reads.
- **Opt-in.** The signup endpoint is unauthenticated and creates tenants, so it
  is on only with `LEDGERCORE_ONBOARDING=true` (on in the dev compose stack, off
  elsewhere), like the sandbox signup.
- **Audit** (`audit_log`, no email, phone, code or password):
  `account.register`, `verification.code_sent`, `verification.verified`,
  `verification.exhausted`, `account.status_changed` (before/after status, and
  the reason when there is one — the one human-written field).

## Consequences
- (+) Nothing live exists for an account nobody approved, however the tenant was
  created; the gate is in the services that issue and verify credentials, not in
  the UI.
- (+) The state machine is one table and one function; the audit trail of every
  transition answers "who approved this, when, why".
- (−) Until 7.9 and an SMS provider exist the codes are only in the service log,
  so a public deployment cannot let strangers finish onboarding unless the
  operator relays them. That is why the signup is opt-in.
- (−) The signup is unauthenticated, so abuse control is the gateway's rate
  limit; a `registered` account that never verifies keeps its email claimed
  (`409` on a second signup). Letting a second signup replace it would let an
  attacker set the password of a victim's half-finished account, so we did not.
  A sweeper for stale `registered` accounts is future work.
- (−) A rejected account keeps sandbox access; suspending removes it with the
  tenant status.
- (−) No maker-checker on the back office's decision yet: one operator decides,
  and the audit log says who (7.5).
