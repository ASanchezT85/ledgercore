# ADR-010 — Versioned match rules and 1:N / N:1 matching

**Status:** accepted · **Date:** 2026-10-19 · **Scope:** `services/reconciliation`

## Context

The v1 matcher pairs one statement row with one mirrored posting when
`external_ref` equals the transaction's `idempotency_key` and amount, asset
and (when declared) direction agree. Real statements break that shape:

- **1:N** — one bank credit settles a batch of ledger transactions (a PSP
  payout of many card captures).
- **N:1** — one ledger payout is paid by the bank in several lines
  (split wires, installments).

Two more gaps sit under these:

1. The mirror holds every leg of every transaction. Without knowing which
   account the source moves money on, a sum over a group adds both sides.
2. Nothing marks a mirror entry as used across runs. Two runs could pair two
   statement rows with the same posting.

And when the matching logic changes, past results must stay explainable:
which logic paired these rows?

## Decision

1. **A rule is a versioned, immutable row per source** (`recon.match_rules`,
   `UNIQUE (source_id, version)`, a trigger refuses `UPDATE`). Changing the
   rule means creating version n+1. Every run records the rule id and
   version it used; a source without rules runs the built-in v1 behavior
   (`rule_version = 0`, `rule_id = null`).
2. **A rule has four knobs**, nothing else:
   - `cardinality`: `one_to_one` (v1), `one_to_many`, `many_to_one`;
   - `group_by`: `reference` (the idempotency key, v1) or `metadata`
     with `metadata_key` (the mirror now stores transaction metadata, so a
     batch can share e.g. `settlement_id`);
   - `account_id`: only postings on this ledger account are candidates.
     Required for `one_to_many` and `many_to_one`, because a sum over both
     legs of a transaction is meaningless;
   - `amount_tolerance`: allowed absolute difference in minor units
     (default 0).
3. **Aggregation compares sums inside a group.** Statement rows and free
   mirror entries are grouped by the key. The group matches when the asset
   is the same, every declared direction agrees with every entry, the
   cardinality holds (`one_to_many`: one statement row, extra rows are
   `duplicate`; `many_to_one`: one entry) and `|Σ rows − Σ entries| ≤
   tolerance`. Otherwise one discrepancy names the whole group.
4. **A match is a row** (`recon.matches`: run, rule version, cardinality)
   that statement rows and mirror entries point to (`match_id`). A mirror
   entry with a `match_id` is no longer a candidate, which closes the
   cross-run double match. Legacy 1:1 pairs are backfilled as matches with
   no run.

## Consequences

- (+) Results are reproducible: a match names the rule version that made it.
- (+) The cross-run double match is closed for every cardinality.
- (−) Metadata grouping only sees postings mirrored after this change;
  older mirror rows have empty metadata.
- (−) Aggregation runs over all unmatched rows of the source at run time.
  A partial N:1 (some installments not imported yet) becomes an
  `amount_mismatch`; run after the full statement is in.
- Not done: date windows, fuzzy references, many-to-many. Add them as new
  knobs (and a new rule version) when a source needs them.
