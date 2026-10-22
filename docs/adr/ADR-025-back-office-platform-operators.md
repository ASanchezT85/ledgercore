# ADR-025 — Back office: platform operators decide on accounts

**Status:** accepted · **Date:** 2026-10-21 · **Builds on:** [ADR-021](ADR-021-console-users-and-sessions.md), [ADR-022](ADR-022-mandatory-totp-second-factor.md), [ADR-024](ADR-024-onboarding-state-machine.md)

## Context
ADR-024 puts every account behind a review: sandbox credentials after the
verifications, live credentials only when the back office approves. Someone at
LedgerCore has to be that back office. Until now identity had only the admin API
(one shared token): no person, no second factor, no per-person audit trail. An
approval that lets an account move other people's money must be attributable to
a human who authenticated strongly.

## Decision
- **Operators are console users of a special tenant.** The platform tenant has a
  fixed id (`domain.PlatformTenantID`, created by migration `0009`) and holds only
  users with the new role `platform_operator`. They sign in with email and
  password and the mandatory TOTP like everyone, so lockout, sessions, CSRF and
  the `Origin` rule are not re-implemented. The role carries **no scope** on any
  service: an operator's token can read no tenant's ledger.
- **The database enforces the separation in both directions**: a CHECK on
  `users` says `role = 'platform_operator'` **iff** `tenant_id` is the platform
  tenant. No bug in the application can make a tenant admin staff, or put a
  customer inside the platform tenant. `Role.CanAssign` never grants it either,
  and a tenant role gets `403` on every back-office route; the check is in the
  service (`requireOperator`: the role **and** the platform tenant), not only in
  the route.
- **Operators are created with the admin token**: `POST /v1/platform/operators`
  sends the usual one-time invitation (password, then authenticator at the first
  login). There is no self-service path to staff.
- **The desk**: `GET /v1/backoffice/accounts?status=` (default `under_review`,
  oldest submission first, `all` for everything, never the platform tenant),
  `GET /v1/backoffice/accounts/{id}` (the signup data, the owner's email and the
  audited history) and `POST …/{id}/decision` with `approve | reject | suspend |
  reinstate`. **A reason is required for every decision** (≤ 1000 characters).
  Each decision starts from one status (`approve`/`reject` ← `under_review`,
  `suspend` ← `approved`, `reinstate` ← `suspended`) through the same
  `UPDATE … WHERE status = <from>` as every transition, so two operators deciding
  at once cannot both win (`409`).
- **Audit**: the decision is `account.status_changed` with the operator
  (`user:<id>`) as actor and the reason in `after`; the operator's read of the
  queue is a plain read. The decision also fills `decided_at/by/reason` on the
  account, and the owner sees the reason after a rejection.
- **Console**: `/backoffice` (queue with status filters, account detail, decision
  form) for operators; the console sends an operator there after login instead of
  to a ledger they do not have. Every screen has a way home and to sign out.

## Consequences
- (+) Every approval is attributable to a person who passed a second factor, and
  the rule "no live credentials before an approval" now has an owner.
- (+) No new credential system: staff reuse sessions, lockout and 2FA, and revoke
  like any user (disable the user).
- (−) **No maker-checker yet** (roadmap 7.5 asks for it): one operator decides
  alone. The audit log says who, and the state machine stops double decisions, but
  a second-person approval for `approve` is future work and would add a "proposed"
  step between `under_review` and `approved`.
- (−) Operators see signup data (name, tax id, address, phone, owner email) of
  every account by design; there is no per-operator scoping or read audit.
- (−) Losing an operator's authenticator and recovery codes is recovered by
  another operator or the admin token deleting their `user_totp` row, as in ADR-022.
