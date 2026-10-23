# ADR-027 — Computed amounts, repeated lines and signed lines in posting rules

**Status:** accepted · **Date:** 2026-10-22 · **Scope:** `services/ledger-core`

## Context

A posting rule ([ADR-014](ADR-014-versioned-posting-rules.md)) is a fixed list
of lines, and the event supplies every amount. Three shapes did not fit, so
they went out as raw transactions with no rule version behind them:

- **N recipients.** An order with two sellers needs one credit per seller; a
  rule has a fixed number of lines.
- **Percentages.** A 12 % commission was computed by the client; ADR-014 left
  arithmetic out on purpose.
- **Gain or loss.** A remittance with a negative FX spread was refused
  (`amount "fx" is negative`), and the client had to add an `fx_loss` line by
  hand (roadmap 6.38).

## Decision

1. **Computed amounts.** A rule may declare `computed`: a list of
   `{name, op, of, factor, rounding, each}`, evaluated in order before the
   lines. Three operations, no expression language:
   - `sum`: adds its operands;
   - `sub`: the first operand minus the rest;
   - `mul`: its one operand × `factor` (a positive decimal, like an FX rate),
     rounded to a whole minor unit by the **declared** `rounding`: `down`
     (toward zero), `up` (away from zero), `half_up` (ties away from zero) or
     `half_even`. There is no default: the rule says how it rounds.

   Arithmetic is exact (`math/big`) and a result outside int64 refuses the
   event. An operand names an event amount, an item amount or an *earlier*
   computed amount of the same scope; the rule is refused at publication
   otherwise, so evaluation never depends on order beyond what is declared.
   The event may not supply a computed name.
2. **Repeated lines.** A line with `each: "<list>"` is emitted once per item of
   the event's `lists.<list>`, in the list's order. An item is
   `{amounts, accounts}`; the line's role and amount resolve in the item
   first, then in the event. A computed amount with `each` is computed per
   item. At event level, the operand `list.amount` sums an item amount over
   the list, so the order's gross can be the sum of its sellers.
3. **Signed lines (6.38).** A line with `signed: true` accepts a negative
   amount and books its absolute value on the opposite side, on
   `negative_account_id` / `negative_account` when set, else on the same
   account. One component can be a gain or a loss; an unsigned line still
   refuses a negative amount as before.
4. **Strict as before.** Every list the rule names must be present (empty is
   allowed), and no other; each item must hold exactly the amounts and roles
   the rule uses in it; an item may not reuse a name of the event or of a
   computed amount. At most 1000 items in all and 1000 postings per event, the
   limit of a raw transaction.
5. **Nothing old moves.** New fields are omitted from the canonical JSON when
   unset, so:
   - `rule_hash` of a rule without them is byte-for-byte the ADR-014 hash
     (`computed` joins the hashed body only when non-empty);
   - the event fingerprint (R-008) of an event without `lists` is unchanged,
     so retries of earlier events still replay;
   - an existing rule version evaluates exactly as before, with the same
     errors.

   Migration `0038` adds `posting_rules.computed` (`[]` for every stored
   rule). Re-applying the stored rule to the stored event still reproduces the
   stored postings (I-1c), and I-1 still judges the result: computed amounts
   that do not balance are `unbalanced_transaction`.

## Options considered

| | (a) Expression language | (b) Three operations + lists + sign | (c) Keep raw transactions |
|---|---|---|---|
| Percent fees, N recipients, gain/loss under a rule version | Yes | Yes | No |
| Read by an auditor | Needs the language's semantics | A list of named steps | — |
| Rounding | Implicit in the evaluator | Declared per step | Client's |
| Surface | Parser, evaluator, errors | Three ops, one rounding function | None |

(b) covers the roadmap's cases with a surface small enough to read in the rule
itself. Division is `mul` by a decimal factor; anything beyond that stays
computed by the client and supplied as an amount.

## Consequences

- (+) An order with N sellers and a percentage commission is one event under
  one rule version, and the rule says how it rounds.
- (+) A gain-or-loss component no longer needs a second line or a rejected
  event.
- (+) Rules and events written before this ADR hash, fingerprint and evaluate
  as before.
- (−) Rounding residue is the rule's to place: per-item `mul` rounds each item,
  and a rule that needs the total to match a separately rounded figure must
  compute it (e.g. `sub` of the sum) rather than expect the ledger to spread a
  remainder.
- (−) A large list multiplies postings; the 1000-posting cap is the same as for
  raw transactions, and bigger batches are 6.32's.

## Rounding recipes (percentage fees, prorating, splitting)

Pinned by `rules_rounding_test.go`; no engine change was needed. Every recipe
keeps the entry balanced to the cent and says where the odd cent goes.

- **Percentage fee (e.g. 2.9 %).** `fee = mul(gross, rounding)`, then
  `net = sub(gross, fee)`. The rounding mode picks the fee; the net takes
  whatever is left, so `fee + net = gross` for every gross.
- **One fee prorated across providers.** Compute `fee` per item (`each`). Each
  item is rounded on its own, so the fee income is the sum of the rounded item
  fees and may differ from the rounded fee of the total (3 × 0.50 at 2.9 %:
  3 × 0.01 = 0.03, against 0.04 on 1.50). That is the rule: round per item.
- **One payment split across providers.** The shares are supplied with the
  event. Add `rounding = sub(total, providers.share)` and a `signed` line to a
  declared account: a cent short is credited there, an overshoot debited, and
  with no such line a split that does not add up is refused as unbalanced. The
  ledger never invents a distribution; a rule that needs the total to match a
  separately rounded figure declares where the difference lands.
