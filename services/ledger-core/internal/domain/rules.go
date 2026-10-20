// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

// RuleLine is one line template of a posting rule (ADR-014): an account
// (fixed AccountID, or a role the event fills), a direction, the name of one
// of the event's amounts and an optional asset (default: the event's).
type RuleLine struct {
	AccountID *uuid.UUID `json:"account_id,omitempty"`
	Account   string     `json:"account,omitempty"`
	Direction Direction  `json:"direction"`
	Amount    string     `json:"amount"`
	Asset     string     `json:"asset,omitempty"`
}

// PostingRule is an immutable, versioned mapping from a canonical event type
// to the lines of one transaction.
type PostingRule struct {
	ID          uuid.UUID  `json:"id"`
	TenantID    uuid.UUID  `json:"tenant_id"`
	LedgerID    uuid.UUID  `json:"ledger_id"`
	EventType   string     `json:"event_type"`
	Version     int        `json:"version"`
	Description string     `json:"description,omitempty"`
	Lines       []RuleLine `json:"lines"`
	RuleHash    []byte     `json:"rule_hash"`
	CreatedAt   time.Time  `json:"created_at"`
}

// EventParams are what a canonical event supplies to its rule.
type EventParams struct {
	Asset    string               `json:"asset,omitempty"`
	Amounts  map[string]int64     `json:"amounts"`
	Accounts map[string]uuid.UUID `json:"accounts"`
}

// PostingEvent is a canonical event booked through a rule.
type PostingEvent struct {
	ID             uuid.UUID   `json:"id"`
	TenantID       uuid.UUID   `json:"tenant_id"`
	LedgerID       uuid.UUID   `json:"ledger_id"`
	EventType      string      `json:"event_type"`
	IdempotencyKey string      `json:"idempotency_key"`
	RuleID         uuid.UUID   `json:"rule_id"`
	RuleVersion    int         `json:"rule_version"`
	Params         EventParams `json:"params"`
	TransactionID  uuid.UUID   `json:"transaction_id"`
	CreatedAt      time.Time   `json:"created_at"`
}

// MaxRuleLines bounds a rule.
const MaxRuleLines = 100

// Rule and event violations.
var (
	ErrInvalidRule  = errors.New("domain: invalid posting rule")
	ErrInvalidEvent = errors.New("domain: event does not fit its posting rule")
)

var (
	eventTypeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	paramNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// ValidEventType reports whether s is a well-formed event type.
func ValidEventType(s string) bool { return eventTypeRe.MatchString(s) }

// Validate checks a rule before it is published.
func (r PostingRule) Validate() error {
	if !ValidEventType(r.EventType) {
		return fmt.Errorf("%w: event_type must match %s", ErrInvalidRule, eventTypeRe)
	}
	if len(r.Lines) < 2 || len(r.Lines) > MaxRuleLines {
		return fmt.Errorf("%w: a rule has 2 to %d lines, got %d", ErrInvalidRule, MaxRuleLines, len(r.Lines))
	}
	sides := map[Direction]bool{}
	for i, l := range r.Lines {
		if (l.AccountID == nil) == (l.Account == "") {
			return fmt.Errorf("%w: lines[%d] needs exactly one of account_id or account", ErrInvalidRule, i)
		}
		if l.Account != "" && !paramNameRe.MatchString(l.Account) {
			return fmt.Errorf("%w: lines[%d].account must match %s", ErrInvalidRule, i, paramNameRe)
		}
		if !l.Direction.Valid() {
			return fmt.Errorf("%w: lines[%d].direction must be DEBIT or CREDIT", ErrInvalidRule, i)
		}
		if !paramNameRe.MatchString(l.Amount) {
			return fmt.Errorf("%w: lines[%d].amount must match %s", ErrInvalidRule, i, paramNameRe)
		}
		if l.Asset != "" {
			if err := money.ValidateAssetCode(l.Asset); err != nil {
				return fmt.Errorf("%w: lines[%d].asset: %v", ErrInvalidRule, i, err)
			}
		}
		sides[l.Direction] = true
	}
	if !sides[DirectionDebit] || !sides[DirectionCredit] {
		return fmt.Errorf("%w: a rule needs at least one DEBIT and one CREDIT line", ErrInvalidRule)
	}
	return nil
}

// RuleHash is the SHA-256 of a rule's canonical JSON: its event type and its
// lines in order (struct fields marshal in declaration order, so the bytes are
// deterministic).
func RuleHash(eventType string, lines []RuleLine) []byte {
	body, _ := json.Marshal(struct {
		EventType string     `json:"event_type"`
		Lines     []RuleLine `json:"lines"`
	}{eventType, lines})
	sum := sha256.Sum256(body)
	return sum[:]
}

// Apply turns an event into postings (without ids). Every amount and role the
// rule names must be supplied, and nothing else; an amount of 0 skips its
// lines. Balancing is the caller's (ValidateBalanced), as for raw postings.
func (r PostingRule) Apply(p EventParams) ([]Posting, error) {
	usedAmounts, usedRoles := map[string]bool{}, map[string]bool{}
	var out []Posting
	for i, l := range r.Lines {
		units, ok := p.Amounts[l.Amount]
		if !ok {
			return nil, fmt.Errorf("%w: amount %q is missing", ErrInvalidEvent, l.Amount)
		}
		usedAmounts[l.Amount] = true
		if units < 0 {
			return nil, fmt.Errorf("%w: amount %q is negative", ErrInvalidEvent, l.Amount)
		}
		account := l.AccountID
		if l.Account != "" {
			id, ok := p.Accounts[l.Account]
			if !ok {
				return nil, fmt.Errorf("%w: account role %q is missing", ErrInvalidEvent, l.Account)
			}
			usedRoles[l.Account] = true
			account = &id
		}
		asset := l.Asset
		if asset == "" {
			asset = p.Asset
		}
		if asset == "" {
			return nil, fmt.Errorf("%w: lines[%d] takes the event's asset and the event has none", ErrInvalidEvent, i)
		}
		if units == 0 {
			continue
		}
		out = append(out, Posting{AccountID: *account, Direction: l.Direction, Amount: money.Amount{Asset: asset, Units: units}})
	}
	if extra := unused(p.Amounts, usedAmounts); extra != "" {
		return nil, fmt.Errorf("%w: rule %s v%d has no amount %q", ErrInvalidEvent, r.EventType, r.Version, extra)
	}
	if extra := unused(p.Accounts, usedRoles); extra != "" {
		return nil, fmt.Errorf("%w: rule %s v%d has no account role %q", ErrInvalidEvent, r.EventType, r.Version, extra)
	}
	return out, nil
}

// unused returns the first (sorted) key of m that used does not hold.
func unused[V any](m map[string]V, used map[string]bool) string {
	var keys []string
	for k := range m {
		if !used[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}
