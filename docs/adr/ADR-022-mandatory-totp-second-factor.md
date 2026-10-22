# ADR-022 — Mandatory TOTP second factor for console users

**Status:** accepted · **Date:** 2026-10-21 · **Builds on:** [ADR-021](ADR-021-console-users-and-sessions.md)

## Context
ADR-021 left a hook for roadmap 7.3: a session is `password_verified` until a
second factor is proven, and only `active` sessions authorize anything. Console
users hold other people's money, so a stolen or phished password must not be
enough. The owner decided: TOTP (Google Authenticator and compatible apps) with
recovery codes, **mandatory** for everyone. Passkeys come later.

## Decision
- **Mandatory, no opt-out.** `SecondFactor.Required` is always true
  (`app.AlwaysSecondFactor`, installed by `AuthService.WithTwoFactor`). A user
  without an authenticator can do exactly one thing after the password: enrol.
  The migration deletes every existing session, so nobody keeps an old session
  that never proved a factor.
- **TOTP per RFC 6238**: HMAC-SHA1, 6 digits, 30-second steps, 160-bit secret —
  the profile every authenticator app supports. A code is accepted for the
  current step and one step either side. **A step is never accepted twice**: the
  highest accepted step is stored per user and advanced by a conditional
  `UPDATE ... WHERE last_counter < $step`, so even two simultaneous requests with
  the same code cannot both win.
- **Enrolment is idempotent.** The first request creates a pending secret; every
  later request while it is pending returns the same secret and QR (in Cashela a
  fresh secret per call broke the QR the user had already scanned). Nothing is
  enabled until a valid code confirms it; confirming also opens the session and
  returns the recovery codes.
- **The secret is encrypted at rest** with the stable `LEDGERCORE_MASTER_KEY`
  (`keycrypt`, AES-256-GCM, the user id bound as AAD so a blob cannot be moved to
  another user). Without a master key (dev only; `sandbox-public` already refuses
  to start without one) the secret is stored with a `plain:v1:` prefix, exactly
  like the signing keys, and the startup warning says so. The key must never be
  one that rotates on deploy: rotating it would lock out every user.
- **Ten recovery codes** (`XXXXX-XXXXX`, ~49 bits each, an alphabet without
  look-alike characters), shown once at enrolment, stored only as SHA-256, each
  usable once. A user regenerates them from an active session by giving a fresh
  TOTP code.
- **Wrong codes use the existing progressive lockout** (same account and IP
  counters, `2fa.failed` audit rows). Two details matter: the lock is checked
  before the code is, and a correct *password* no longer clears the account
  counter — it is cleared when the second factor succeeds. Otherwise anyone who
  knows the password could log in again after every five wrong codes and never
  reach a lockout.
- **Reset by a person, with an audit trail.** `DELETE /v1/users/{id}/2fa` by an
  owner (anyone) or admin (operators, viewers, auditors); never oneself, so a
  stolen session cannot strip the factor. It deletes the authenticator, the
  recovery codes and the user's sessions; the user enrols again at the next login.
- **Audit** (`audit_log`, never a secret or a code): `2fa.enrollment_started`,
  `2fa.enrolled`, `2fa.verified`, `2fa.failed` (reason `bad_totp` /
  `bad_recovery_code`), `2fa.recovery_used` (remaining count),
  `2fa.recovery_regenerated`, `2fa.reset` (actor = who reset).

## Consequences
- (+) A leaked password alone opens nothing; replaying an observed code fails.
- (−) **A tenant whose only owner loses the phone and the recovery codes cannot
  reset themselves** (nobody resets oneself). Recovery is an operator action in
  the database (delete the user's `user_totp` row), recorded outside the audit
  log. Invite a second owner to avoid it.
- (−) The first person to log in with a new account's password enrols the
  authenticator. The password comes from a one-time invitation sent to the user,
  so that is the user — the same trust the invitation already carries.
- (−) Until SMTP (7.9) nothing notifies the user of a reset or of a recovery
  code being used; the audit log is the only record.
