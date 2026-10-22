# ADR-030 — Step-up by amount, enforced by the server

**Status:** accepted · **Date:** 2026-10-22 · **Builds on:** [ADR-022](ADR-022-mandatory-totp-second-factor.md), [ADR-023](ADR-023-signed-requests-with-api-credentials.md)

## Context
ADR-022 asks for TOTP once, at login. After that the console holds a
15-minute JWT and anyone who has it — a stolen laptop with an open session, an
XSS, a copied token — can move any amount. Roadmap 7.14 asks for a second,
fresh factor before large money writes. A prompt in the console alone is not a
control: `POST /v1/auth/2fa/verify` answers 409 once the session is active, and
whoever calls the API with the JWT never sees the prompt. The server has to be
the one that refuses.

Owner decisions that frame this: TOTP is the only factor; passkeys come later;
no SMS.

## Decision

### Which writes ask for it
**Every write that posts a transaction**, measured on what it posts, when the
gross amount in some asset reaches the ledger's threshold for that asset. The
gross amount of an asset is the sum of its debits (equal to the sum of its
credits). In practice that is:

- `POST /v1/transactions` with status `posted` (a draft moves nothing yet);
- `POST /v1/transactions/{id}/post` (the draft becomes real here);
- `POST /v1/transactions/{id}/reverse` (measured on the reversal it writes);
- `POST /v1/posting-events` and `POST /v1/posting-groups` (measured on the
  transactions the rules produce, after evaluation);
- `POST /v1/ledger-transfers` (each side against its own ledger's threshold);
- `POST /v1/adjustment-requests/{id}/execute` (maker-checker decides *who*
  may execute; step-up proves the person at the keyboard is that person);
- `PUT /v1/ledgers/{id}/step-up-policy` while a policy is on: changing or
  removing it needs an elevation, otherwise a stolen session would switch the
  gate off and then move the money. Turning it on does not.

The roadmap names "money out of holder accounts". The ledger has no holder
object (ADR-020): an account is only a path and a type, so the server cannot
tell a holder's account from an operating one. Gating every posted
transaction over the threshold is a strict superset, it is what the server can
actually decide, and the threshold is what keeps day-to-day work free of
prompts.

Not gated: holds (they reserve, the capture is a posted transaction that is
gated), movements, periods, accounts and the other policies, and the claim
reclass of a **provider freeze** — a protective action that must work at
once in an emergency and moves no value out of a holder's position.

The check runs **inside the write transaction**, in the store, at the one
place every posted transaction goes through (`createTransactionTx`, plus the
draft promotion and the reversal). New money-moving endpoints inherit it
without anyone remembering to add it. An idempotent replay returns the stored
result and is not asked again.

### The threshold
`ledgers.step_up_thresholds`, a JSON object of asset → minor units
(`{"USD": 1000000}` = 10 000.00 USD). An asset that is not listed never asks;
`{}` (the default for every ledger, new and old) is off. Set with
`PUT /v1/ledgers/{id}/step-up-policy {"thresholds": {...}}`, at most 100
assets, each value > 0, audited as `ledger.step_up_policy.update` with before
and after in ledger-core's audit hash chain. Per asset, because ledgers hold
several assets and there is no rate to convert them at write time.

### How the elevation travels
`POST /v1/auth/2fa/step-up {"code"}` on identity, from an **active** console
session (cookie + CSRF), checks a fresh TOTP code with exactly the login
factor's rules: the progressive lockout per account and per IP is checked
first, a wrong code counts against both and is audited `2fa.failed`
(`bad_totp`), a code's time step is never accepted twice, and a correct code
clears the account counter. Recovery codes are **not** accepted: they exist to
get back into an account, not to move money. Success is audited `2fa.step_up`
in identity's audit hash chain.

The answer is a new access token, same shape as `POST /v1/auth/session/token`,
with one more claim, `step_up_at` (unix seconds), and a lifetime of
**5 minutes** (`ident.StepUpTTL`). It is signed with identity's EdDSA key and
verified by the same `libs/go/ident` middleware every service already runs
against the JWKS. The console uses it for the write that was refused and
drops it; nothing else changes for the other calls.

Why a claim in the JWT rather than an extra call to identity per write, the
way ADR-023 verifies signatures: the elevation has no state to look up (no
nonce, no revocation list — it is short enough not to need one), so the
signature over the claim *is* the proof, and the check stays local and free.
It keeps ADR-023's rule that matters, **fail closed**:

- no `step_up_at`, a malformed one, one in the future (beyond the 60 s clock
  skew) or one older than 5 minutes is "not elevated" — each service checks
  the age itself against `StepUpTTL`, so even a token minted with a longer
  `exp` by mistake does not stay elevated;
- a subject the middleware does not recognise as a machine is treated as a
  person and must be elevated;
- a token whose signature cannot be checked (JWKS down, unknown key) is
  already a 401 before any of this runs.

A refused write answers **`403 step_up_required`**, with nothing written.

### TTL
**5 minutes.** Long enough to step up and retry one operation (or a short
batch) without a second prompt; short enough that a copied elevated token is
nearly worthless. It is not tied to one operation or amount: binding it would
need server state per request, and the window is already the bound.

### Credentials with no human behind them
Options:
- **(a) Excluded.** Signed requests (`api_credential:…`, ADR-023) and the old
  `api_key:…` tokens are never asked; their control is the HMAC over every
  request with a secret that never travels, the closed scope list, the expiry,
  and the per-credential IP allow-list (7.7).
- **(b) A separate approval** (a person approves the machine's write above the
  threshold, maker-checker style).

**Recommended and decided: (a).** A machine cannot type a TOTP code, so (b)
turns every large integration write into an asynchronous human queue — a
different product (that is what adjustment requests already are, for the
cases that want it). Step-up defends against a *stolen human session*; a
signed request cannot be replayed or tampered with, and its secret is never
in a browser. If a tenant wants human approval for large integration writes,
they route them through adjustment requests. The dev identity (`dev`, auth
disabled) is excluded too.

## Consequences
- (+) The rule lives on the server: calling the API with a console JWT does
  not skip it, and every future endpoint that posts inherits it.
- (+) Off by default: nothing changes for existing ledgers or integrations.
- (+) No extra network hop; the gate reads one column, and only for a person
  who has not stepped up.
- (−) A copied elevated token is good for up to 5 minutes, for any amount; a
  logout does not revoke it (the same is true of the normal 15-minute token).
- (−) A reversal is measured on what it posts, so reversing a large
  transaction asks for step-up even when the original was posted by a machine.
- (−) The threshold is per asset, with no conversion: a tenant with many
  assets lists each one it cares about.
