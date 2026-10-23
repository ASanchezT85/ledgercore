// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
)

// Cardinality says how many statement rows and ledger entries one match may
// pair (ADR-010).
type Cardinality string

// Cardinalities.
const (
	OneToOne  Cardinality = "one_to_one"  // v1: one row, one entry
	OneToMany Cardinality = "one_to_many" // one row settles several entries (a batch)
	ManyToOne Cardinality = "many_to_one" // several rows pay one entry (a split)
)

// GroupBy names the mirror field a statement row's external_ref is compared
// with.
type GroupBy string

// Group keys.
const (
	GroupByReference GroupBy = "reference" // the transaction idempotency_key (v1)
	GroupByMetadata  GroupBy = "metadata"  // transaction metadata[MetadataKey]
)

// MatchRule is one immutable version of a source's matching logic. A source
// without rules runs DefaultRule. Changing a rule means creating version n+1;
// every run and every match records the version it used.
type MatchRule struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	SourceID    uuid.UUID
	Version     int // 0 = the built-in DefaultRule, never stored
	Cardinality Cardinality
	GroupBy     GroupBy
	MetadataKey string
	// AccountID limits candidates to postings on this ledger account. It is
	// required to aggregate: a sum over both legs of a transaction is
	// meaningless.
	AccountID       *uuid.UUID
	AmountTolerance int64 // allowed |Σ rows − Σ entries|, minor units
	CreatedAt       time.Time
}

// MatchRecord is a persisted match: the rows and entries it pairs and the
// rule version that paired them.
type MatchRecord struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	RunID       uuid.UUID
	RuleID      *uuid.UUID
	RuleVersion int
	Cardinality Cardinality
	ExternalIDs []uuid.UUID
	EntryIDs    []uuid.UUID
	CreatedAt   time.Time
}

// DefaultRule is the v1 behavior: 1:1 on the idempotency key, exact amount,
// any account.
func DefaultRule() MatchRule {
	return MatchRule{Cardinality: OneToOne, GroupBy: GroupByReference}
}

// Validate checks a rule before it is stored.
func (r MatchRule) Validate() error {
	switch r.Cardinality {
	case OneToOne, OneToMany, ManyToOne:
	default:
		return errors.New("cardinality must be one of one_to_one, one_to_many, many_to_one")
	}
	switch r.GroupBy {
	case GroupByReference:
		if r.MetadataKey != "" {
			return errors.New("metadata_key is only allowed with group_by=metadata")
		}
	case GroupByMetadata:
		if r.MetadataKey == "" || len(r.MetadataKey) > 64 {
			return errors.New("group_by=metadata needs a metadata_key of 1 to 64 characters")
		}
	default:
		return errors.New("group_by must be reference or metadata")
	}
	if r.Cardinality != OneToOne && (r.AccountID == nil || *r.AccountID == uuid.Nil) {
		return errors.New("one_to_many and many_to_one need account_id: a sum over both legs of a transaction is meaningless")
	}
	if r.AmountTolerance < 0 {
		return errors.New("amount_tolerance must be zero or positive")
	}
	return nil
}

// Match runs rule r over the unmatched statement rows of a source and the
// free (not yet matched) mirror entries of the tenant. Every input row ends
// up in exactly one of Matches or Findings.
func Match(r MatchRule, externals []ExternalTransaction, mirror []MirrorEntry) MatchResult {
	cands := make([]MirrorEntry, 0, len(mirror))
	for _, m := range mirror {
		if r.AccountID != nil && m.AccountID != *r.AccountID {
			continue
		}
		if r.GroupBy == GroupByMetadata {
			m.Reference = m.Metadata[r.MetadataKey]
			if m.Reference == "" {
				continue
			}
		}
		cands = append(cands, m)
	}
	if r.Cardinality == OneToOne {
		return matchOneToOne(externals, cands, r.AmountTolerance)
	}
	return matchGroups(r, externals, cands)
}

// matchGroups pairs, per key, the statement rows with the candidate entries
// when their sums agree within the tolerance (ADR-010 §3).
func matchGroups(r MatchRule, externals []ExternalTransaction, cands []MirrorEntry) MatchResult {
	var keys []string
	rows := map[string][]ExternalTransaction{}
	for _, x := range externals {
		if _, ok := rows[x.ExternalRef]; !ok {
			keys = append(keys, x.ExternalRef)
		}
		rows[x.ExternalRef] = append(rows[x.ExternalRef], x)
	}
	entries := map[string][]MirrorEntry{}
	for _, m := range cands {
		entries[m.Reference] = append(entries[m.Reference], m)
	}

	var res MatchResult
	for _, k := range keys {
		xs := rows[k]
		if r.Cardinality == OneToMany && len(xs) > 1 {
			for _, d := range xs[1:] {
				res.Findings = append(res.Findings, duplicateFinding(d))
			}
			xs = xs[:1]
		}
		ms := entries[k]
		if len(ms) == 0 {
			for _, x := range xs {
				res.Findings = append(res.Findings, missingFinding(x))
			}
			continue
		}
		if why := groupMismatch(r, xs, ms); why != "" {
			first := ms[0]
			res.Findings = append(res.Findings, Finding{
				Kind: KindAmountMismatch, External: xs[0], Others: xs[1:], Entry: &first,
				Detail: fmt.Sprintf("group %q (%d statement rows, %d ledger entries): %s", k, len(xs), len(ms), why),
			})
			continue
		}
		g := MatchGroup{}
		for _, x := range xs {
			g.ExternalIDs = append(g.ExternalIDs, x.ID)
		}
		for _, m := range ms {
			g.EntryIDs = append(g.EntryIDs, m.ID)
		}
		res.Matches = append(res.Matches, g)
	}
	return res
}

// groupMismatch returns why a group does not match, or "".
func groupMismatch(r MatchRule, xs []ExternalTransaction, ms []MirrorEntry) string {
	if r.Cardinality == ManyToOne && len(ms) > 1 {
		return fmt.Sprintf("many_to_one expects one ledger entry, found %d", len(ms))
	}
	asset := xs[0].Asset
	var sumX, sumM int64
	ok := true
	for _, x := range xs {
		if x.Asset != asset {
			return fmt.Sprintf("statement rows mix assets %s and %s", asset, x.Asset)
		}
		for _, m := range ms {
			if !directionMatches(x.Direction, m.Direction) {
				return fmt.Sprintf("statement row is %s but a ledger entry is %s", x.Direction, m.Direction)
			}
		}
		sumX, ok = addChecked(sumX, x.Amount, ok)
	}
	for _, m := range ms {
		if m.Asset != asset {
			return fmt.Sprintf("statement is in %s but a ledger entry is in %s", asset, m.Asset)
		}
		sumM, ok = addChecked(sumM, m.Amount, ok)
	}
	if !ok {
		return "sum overflows int64"
	}
	if !within(sumX, sumM, r.AmountTolerance) {
		return fmt.Sprintf("statement sums %d %s but ledger entries sum %d %s (tolerance %d)", sumX, asset, sumM, asset, r.AmountTolerance)
	}
	return ""
}

func addChecked(a, b int64, ok bool) (int64, bool) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, false
	}
	return a + b, ok
}

// within reports |a − b| ≤ tol without overflowing.
func within(a, b, tol int64) bool {
	d := a - b
	if (a^b) < 0 && (a^d) < 0 { // a − b overflowed
		return false
	}
	if d < 0 {
		d = -d
	}
	return d >= 0 && d <= tol
}

func duplicateFinding(x ExternalTransaction) Finding {
	return Finding{
		Kind: KindDuplicate, External: x,
		Detail: fmt.Sprintf(
			"external_ref %q appears more than once in this statement (%d %s); duplicate rows are not matched automatically",
			x.ExternalRef, x.Amount, x.Asset,
		),
	}
}

func missingFinding(x ExternalTransaction) Finding {
	return Finding{
		Kind: KindMissingInternal, External: x,
		Detail: fmt.Sprintf("external %q (%d %s) has no matching ledger entry", x.ExternalRef, x.Amount, x.Asset),
	}
}
