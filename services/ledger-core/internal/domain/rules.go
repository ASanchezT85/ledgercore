// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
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
	// Each repeats the line once per item of the event's list of that name
	// (ADR-027); its role and amount resolve in the item first, then in the
	// event.
	Each string `json:"each,omitempty"`
	// Signed lets the amount be negative: a negative amount books the
	// opposite direction, on the negative account when one is set.
	Signed            bool       `json:"signed,omitempty"`
	NegativeAccountID *uuid.UUID `json:"negative_account_id,omitempty"`
	NegativeAccount   string     `json:"negative_account,omitempty"`
}

// RuleAmount is an amount a rule computes from others (ADR-027), in the order
// the rule declares them. Op is sum (of every operand), sub (the first minus
// the rest), mul (the one operand × Factor, rounded as Rounding says) or
// convert (the one operand, in the event quote's base asset, into its quote
// asset at the quote's rate, rounded; only in a rule with fx, ADR-028). An
// operand is an amount name; at event level it may also be "list.amount", the
// sum of that amount over the list's items. With Each set, the amount is
// computed once per item of that list.
type RuleAmount struct {
	Name     string   `json:"name"`
	Each     string   `json:"each,omitempty"`
	Op       string   `json:"op"`
	Of       []string `json:"of"`
	Factor   string   `json:"factor,omitempty"`
	Rounding string   `json:"rounding,omitempty"`
}

// Computed-amount operations.
const (
	OpSum = "sum"
	OpSub = "sub"
	OpMul = "mul"
	// OpConvert prices an amount with the event's FX quote (ADR-028).
	OpConvert = "convert"
)

// Rounding modes of a mul, applied to the magnitude: down is toward zero, up
// away from zero, half_up breaks ties away from zero, half_even to even.
const (
	RoundDown     = "down"
	RoundUp       = "up"
	RoundHalfUp   = "half_up"
	RoundHalfEven = "half_even"
)

// PostingRule is an immutable, versioned mapping from a canonical event type
// to the lines of one transaction.
type PostingRule struct {
	ID          uuid.UUID    `json:"id"`
	TenantID    uuid.UUID    `json:"tenant_id"`
	LedgerID    uuid.UUID    `json:"ledger_id"`
	EventType   string       `json:"event_type"`
	Version     int          `json:"version"`
	Description string       `json:"description,omitempty"`
	Computed    []RuleAmount `json:"computed,omitempty"`
	Lines       []RuleLine   `json:"lines"`
	// FX makes the rule book a posting group, one member per asset, that cites
	// the event's quote and this conversion account (ADR-028).
	FX        *RuleFX   `json:"fx,omitempty"`
	RuleHash  []byte    `json:"rule_hash"`
	CreatedAt time.Time `json:"created_at"`
}

// RuleFX is the conversion account of a converting rule: a fixed account of
// the ledger or a role the event fills.
type RuleFX struct {
	AccountID *uuid.UUID `json:"account_id,omitempty"`
	Account   string     `json:"account,omitempty"`
}

// EventParams are what a canonical event supplies to its rule.
type EventParams struct {
	Asset    string               `json:"asset,omitempty"`
	Amounts  map[string]int64     `json:"amounts"`
	Accounts map[string]uuid.UUID `json:"accounts"`
	// Lists feed the rule's repeated lines (ADR-027).
	Lists map[string][]EventItem `json:"lists,omitempty"`
	// FXQuoteID is the quote a converting rule's group cites (ADR-028).
	FXQuoteID *uuid.UUID `json:"fx_quote_id,omitempty"`
}

// EventItem is one item of an event's list: its own amounts and roles.
type EventItem struct {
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
	// PostingGroupID is set when a converting rule booked a group (ADR-028);
	// TransactionID is then its first member.
	PostingGroupID *uuid.UUID `json:"posting_group_id,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// Bounds of a rule and of what it produces.
const (
	MaxRuleLines   = 100
	MaxRuleAmounts = 100
	// MaxListItems bounds the items of all of an event's lists together.
	MaxListItems = 1000
	// MaxEventPostings is the posting limit of a raw transaction.
	MaxEventPostings = 1000
)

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
	computed, err := r.validateComputed()
	if err != nil {
		return err
	}
	if r.FX != nil {
		if (r.FX.AccountID == nil) == (r.FX.Account == "") {
			return fmt.Errorf("%w: fx needs exactly one of account_id or account", ErrInvalidRule)
		}
		if r.FX.Account != "" && !paramNameRe.MatchString(r.FX.Account) {
			return fmt.Errorf("%w: fx.account must match %s", ErrInvalidRule, paramNameRe)
		}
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
		if c, ok := computed[l.Amount]; ok && c.Each != "" && c.Each != l.Each {
			return fmt.Errorf("%w: lines[%d] uses %q, computed per item of %q", ErrInvalidRule, i, l.Amount, c.Each)
		}
		if l.Asset != "" {
			if err := money.ValidateAssetCode(l.Asset); err != nil {
				return fmt.Errorf("%w: lines[%d].asset: %v", ErrInvalidRule, i, err)
			}
		}
		if l.Each != "" && !paramNameRe.MatchString(l.Each) {
			return fmt.Errorf("%w: lines[%d].each must match %s", ErrInvalidRule, i, paramNameRe)
		}
		if l.NegativeAccountID != nil && l.NegativeAccount != "" {
			return fmt.Errorf("%w: lines[%d] takes at most one of negative_account_id or negative_account", ErrInvalidRule, i)
		}
		if !l.Signed && (l.NegativeAccountID != nil || l.NegativeAccount != "") {
			return fmt.Errorf("%w: lines[%d] has a negative account and is not signed", ErrInvalidRule, i)
		}
		if l.NegativeAccount != "" && !paramNameRe.MatchString(l.NegativeAccount) {
			return fmt.Errorf("%w: lines[%d].negative_account must match %s", ErrInvalidRule, i, paramNameRe)
		}
		sides[l.Direction] = true
	}
	if !sides[DirectionDebit] || !sides[DirectionCredit] {
		return fmt.Errorf("%w: a rule needs at least one DEBIT and one CREDIT line", ErrInvalidRule)
	}
	return nil
}

// validateComputed checks the computed amounts and returns them by name. An
// operand that names a computed amount must name an earlier one, of the same
// scope (event level, or the same list); "list.amount" sums an item amount
// into an event-level one.
func (r PostingRule) validateComputed() (map[string]RuleAmount, error) {
	if len(r.Computed) > MaxRuleAmounts {
		return nil, fmt.Errorf("%w: a rule computes at most %d amounts", ErrInvalidRule, MaxRuleAmounts)
	}
	all := map[string]bool{}
	for _, c := range r.Computed {
		all[c.Name] = true
	}
	done := map[string]RuleAmount{}
	for i, c := range r.Computed {
		at := fmt.Sprintf("computed[%d]", i)
		if !paramNameRe.MatchString(c.Name) {
			return nil, fmt.Errorf("%w: %s.name must match %s", ErrInvalidRule, at, paramNameRe)
		}
		if _, dup := done[c.Name]; dup {
			return nil, fmt.Errorf("%w: %s.name %q is computed twice", ErrInvalidRule, at, c.Name)
		}
		if c.Each != "" && !paramNameRe.MatchString(c.Each) {
			return nil, fmt.Errorf("%w: %s.each must match %s", ErrInvalidRule, at, paramNameRe)
		}
		minOf, maxOf := 1, MaxRuleLines
		switch c.Op {
		case OpSum:
		case OpSub:
			minOf = 2
		case OpMul:
			maxOf = 1
		case OpConvert:
			maxOf = 1
			if r.FX == nil {
				return nil, fmt.Errorf("%w: %s: convert needs a rule with fx", ErrInvalidRule, at)
			}
		default:
			return nil, fmt.Errorf("%w: %s.op must be sum, sub, mul or convert", ErrInvalidRule, at)
		}
		if len(c.Of) < minOf || len(c.Of) > maxOf {
			return nil, fmt.Errorf("%w: %s.of takes %d to %d operands for %s, got %d", ErrInvalidRule, at, minOf, maxOf, c.Op, len(c.Of))
		}
		if c.Op == OpMul {
			if _, err := ParseRate(c.Factor); err != nil {
				return nil, fmt.Errorf("%w: %s.factor: %v", ErrInvalidRule, at, err)
			}
		} else if c.Factor != "" {
			return nil, fmt.Errorf("%w: %s: factor belongs to mul", ErrInvalidRule, at)
		}
		if c.Op == OpMul || c.Op == OpConvert {
			switch c.Rounding {
			case RoundDown, RoundUp, RoundHalfUp, RoundHalfEven:
			default:
				return nil, fmt.Errorf("%w: %s.rounding must be down, up, half_up or half_even", ErrInvalidRule, at)
			}
		} else if c.Rounding != "" {
			return nil, fmt.Errorf("%w: %s: rounding belongs to mul and convert", ErrInvalidRule, at)
		}
		for _, o := range c.Of {
			scope, name := "", o
			if list, item, ok := strings.Cut(o, "."); ok {
				if c.Each != "" {
					return nil, fmt.Errorf("%w: %s: %q sums a list, only an event-level amount can", ErrInvalidRule, at, o)
				}
				if !paramNameRe.MatchString(list) {
					return nil, fmt.Errorf("%w: %s: operand %q has a malformed list name", ErrInvalidRule, at, o)
				}
				scope, name = list, item
			}
			if !paramNameRe.MatchString(name) {
				return nil, fmt.Errorf("%w: %s: operand %q must match %s", ErrInvalidRule, at, o, paramNameRe)
			}
			if !all[name] {
				continue
			}
			prev, ok := done[name]
			if !ok {
				return nil, fmt.Errorf("%w: %s uses %q before it is computed", ErrInvalidRule, at, name)
			}
			if scope == "" {
				scope = c.Each
			}
			if prev.Each != "" && prev.Each != scope {
				return nil, fmt.Errorf("%w: %s uses %q, computed per item of %q", ErrInvalidRule, at, name, prev.Each)
			}
			if prev.Each == "" && scope != c.Each {
				return nil, fmt.Errorf("%w: %s: %q is an event-level amount, not an item amount", ErrInvalidRule, at, name)
			}
		}
		done[c.Name] = c
	}
	return done, nil
}

// RuleHash is the SHA-256 of a rule's canonical JSON: its event type, its
// computed amounts, its lines in order and its fx (computed and fx omitted
// when unset, so the hash of a rule without them is the ADR-014 one). Struct
// fields marshal in declaration order and new fields are omitted when unset,
// so the bytes are deterministic and stable.
func RuleHash(r PostingRule) []byte {
	body, _ := json.Marshal(struct {
		EventType string       `json:"event_type"`
		Computed  []RuleAmount `json:"computed,omitempty"`
		Lines     []RuleLine   `json:"lines"`
		FX        *RuleFX      `json:"fx,omitempty"`
	}{r.EventType, r.Computed, r.Lines, r.FX})
	sum := sha256.Sum256(body)
	return sum[:]
}

// scope resolves names while a rule is applied: an item's first, then the
// event's. It records what was used, so leftovers can be refused.
type scope struct {
	where    string // "" for the event, "lists.<name>[<i>]: " for an item
	amounts  map[string]int64
	accounts map[string]uuid.UUID
	computed map[string]int64
	usedA    map[string]bool
	usedR    map[string]bool
	parent   *scope
}

func newScope(where string, amounts map[string]int64, accounts map[string]uuid.UUID, parent *scope) *scope {
	return &scope{where: where, amounts: amounts, accounts: accounts, computed: map[string]int64{},
		usedA: map[string]bool{}, usedR: map[string]bool{}, parent: parent}
}

func (s *scope) amount(name string) (int64, bool) {
	for c := s; c != nil; c = c.parent {
		if v, ok := c.computed[name]; ok {
			return v, true
		}
		if v, ok := c.amounts[name]; ok {
			c.usedA[name] = true
			return v, true
		}
	}
	return 0, false
}

func (s *scope) account(role string) (uuid.UUID, bool) {
	for c := s; c != nil; c = c.parent {
		if id, ok := c.accounts[role]; ok {
			c.usedR[role] = true
			return id, true
		}
	}
	return uuid.Nil, false
}

// Apply turns an event into postings (without ids). Every amount, role and
// list the rule names must be supplied, and nothing else; an amount of 0
// skips its line. Balancing is the caller's (ValidateBalanced), as for raw
// postings. A rule with fx needs ApplyQuote.
func (r PostingRule) Apply(p EventParams) ([]Posting, error) { return r.ApplyQuote(p, nil) }

// ApplyQuote is Apply with the FX quote the event cites (nil when none). A
// rule with fx needs the event's fx_quote_id and q, its quote, and requires
// its conversion role; a rule without fx refuses an fx_quote_id.
func (r PostingRule) ApplyQuote(p EventParams, q *FXQuote) ([]Posting, error) {
	ev := newScope("", p.Amounts, p.Accounts, nil)
	items, err := r.listScopes(p, ev)
	if err != nil {
		return nil, err
	}
	if r.FX == nil && p.FXQuoteID != nil {
		return nil, fmt.Errorf("%w: rule %s v%d does not convert: fx_quote_id is not expected", ErrInvalidEvent, r.EventType, r.Version)
	}
	if r.FX != nil {
		if p.FXQuoteID == nil {
			return nil, fmt.Errorf("%w: rule %s v%d converts: fx_quote_id is required", ErrInvalidEvent, r.EventType, r.Version)
		}
		if q == nil || q.ID != *p.FXQuoteID {
			return nil, fmt.Errorf("%w: quote %s was not supplied to the rule", ErrInvalidEvent, *p.FXQuoteID)
		}
		if r.FX.Account != "" {
			if _, ok := ev.account(r.FX.Account); !ok {
				return nil, fmt.Errorf("%w: account role %q is missing", ErrInvalidEvent, r.FX.Account)
			}
		}
	}
	for _, c := range r.Computed {
		if c.Each == "" {
			if ev.computed[c.Name], err = c.eval(ev, items, q); err != nil {
				return nil, err
			}
			continue
		}
		for _, it := range items[c.Each] {
			if it.computed[c.Name], err = c.eval(it, nil, q); err != nil {
				return nil, err
			}
		}
	}
	var out []Posting
	for i, l := range r.Lines {
		scopes := []*scope{ev}
		if l.Each != "" {
			scopes = items[l.Each]
		}
		for _, s := range scopes {
			ps, err := l.post(i, s, p.Asset)
			if err != nil {
				return nil, err
			}
			out = append(out, ps...)
		}
	}
	if len(out) > MaxEventPostings {
		return nil, fmt.Errorf("%w: the event produces %d postings, at most %d", ErrInvalidEvent, len(out), MaxEventPostings)
	}
	for _, s := range append([]*scope{ev}, flatten(items)...) {
		if extra := unused(s.amounts, s.usedA); extra != "" {
			return nil, fmt.Errorf("%w: %srule %s v%d has no amount %q", ErrInvalidEvent, s.where, r.EventType, r.Version, extra)
		}
		if extra := unused(s.accounts, s.usedR); extra != "" {
			return nil, fmt.Errorf("%w: %srule %s v%d has no account role %q", ErrInvalidEvent, s.where, r.EventType, r.Version, extra)
		}
	}
	return out, nil
}

// listScopes checks the event's lists against the rule (each list it names is
// present, no other) and opens a scope per item. An item may not repeat a name
// of the event or of a computed amount: a name means one thing.
func (r PostingRule) listScopes(p EventParams, ev *scope) (map[string][]*scope, error) {
	named, computed := map[string]bool{}, map[string]bool{}
	for _, l := range r.Lines {
		if l.Each != "" {
			named[l.Each] = true
		}
	}
	for _, c := range r.Computed {
		computed[c.Name] = true
		if c.Each != "" {
			named[c.Each] = true
		}
		for _, o := range c.Of {
			if list, _, ok := strings.Cut(o, "."); ok {
				named[list] = true
			}
		}
	}
	for _, name := range sortedKeys(p.Amounts) {
		if computed[name] {
			return nil, fmt.Errorf("%w: amount %q is computed by rule %s v%d", ErrInvalidEvent, name, r.EventType, r.Version)
		}
	}
	if extra := unused(p.Lists, named); extra != "" {
		return nil, fmt.Errorf("%w: rule %s v%d has no list %q", ErrInvalidEvent, r.EventType, r.Version, extra)
	}
	total := 0
	out := map[string][]*scope{}
	for _, list := range sortedKeys(named) {
		raw, ok := p.Lists[list]
		if !ok {
			return nil, fmt.Errorf("%w: list %q is missing", ErrInvalidEvent, list)
		}
		if total += len(raw); total > MaxListItems {
			return nil, fmt.Errorf("%w: an event has at most %d list items", ErrInvalidEvent, MaxListItems)
		}
		for i, it := range raw {
			s := newScope(fmt.Sprintf("lists.%s[%d]: ", list, i), it.Amounts, it.Accounts, ev)
			for _, name := range sortedKeys(it.Amounts) {
				if _, clash := p.Amounts[name]; clash || computed[name] {
					return nil, fmt.Errorf("%w: %samount %q is also an event or computed amount", ErrInvalidEvent, s.where, name)
				}
			}
			for _, role := range sortedKeys(it.Accounts) {
				if _, clash := p.Accounts[role]; clash {
					return nil, fmt.Errorf("%w: %saccount role %q is also an event role", ErrInvalidEvent, s.where, role)
				}
			}
			out[list] = append(out[list], s)
		}
	}
	return out, nil
}

// eval computes c in scope s; items are the event's list scopes, for
// "list.amount" operands.
func (c RuleAmount) eval(s *scope, items map[string][]*scope, q *FXQuote) (int64, error) {
	vals := make([]int64, len(c.Of))
	for i, o := range c.Of {
		if list, name, ok := strings.Cut(o, "."); ok {
			for _, it := range items[list] {
				v, ok := it.amount(name)
				if !ok {
					return 0, fmt.Errorf("%w: %samount %q is missing", ErrInvalidEvent, it.where, name)
				}
				if vals[i], ok = addInt64(vals[i], v); !ok {
					return 0, fmt.Errorf("%w: computed amount %q overflows", ErrInvalidEvent, c.Name)
				}
			}
			continue
		}
		v, ok := s.amount(o)
		if !ok {
			return 0, fmt.Errorf("%w: %samount %q is missing", ErrInvalidEvent, s.where, o)
		}
		vals[i] = v
	}
	out, ok := vals[0], true
	switch c.Op {
	case OpSum:
		for _, v := range vals[1:] {
			if out, ok = addInt64(out, v); !ok {
				break
			}
		}
	case OpSub:
		for _, v := range vals[1:] {
			if ok = v != math.MinInt64; ok {
				out, ok = addInt64(out, -v)
			}
			if !ok {
				break
			}
		}
	case OpMul:
		factor, err := ParseRate(c.Factor)
		if err != nil {
			return 0, err
		}
		out, ok = MulRound(out, factor, c.Rounding)
	case OpConvert:
		factor, err := q.UnitFactor()
		if err != nil {
			return 0, err
		}
		out, ok = MulRound(out, factor, c.Rounding)
	}
	if !ok {
		return 0, fmt.Errorf("%w: %scomputed amount %q overflows", ErrInvalidEvent, s.where, c.Name)
	}
	return out, nil
}

// ConversionAccount is the conversion account of a rule with fx for event p.
func (r PostingRule) ConversionAccount(p EventParams) (uuid.UUID, error) {
	if r.FX.AccountID != nil {
		return *r.FX.AccountID, nil
	}
	id, ok := p.Accounts[r.FX.Account]
	if !ok {
		return uuid.Nil, fmt.Errorf("%w: account role %q is missing", ErrInvalidEvent, r.FX.Account)
	}
	return id, nil
}

// SplitByAsset splits balanced postings into one list per asset, in the order
// each asset first appears: the members of a converting rule's group.
func SplitByAsset(ps []Posting) [][]Posting {
	var out [][]Posting
	at := map[string]int{}
	for _, p := range ps {
		i, ok := at[p.Amount.Asset]
		if !ok {
			i = len(out)
			at[p.Amount.Asset] = i
			out = append(out, nil)
		}
		out[i] = append(out[i], p)
	}
	return out
}

// MulRound returns v × f rounded to a whole unit by mode (see RoundDown), and
// false when the result does not fit an int64.
func MulRound(v int64, f *big.Rat, mode string) (int64, bool) {
	n := new(big.Int).Mul(big.NewInt(v), f.Num())
	d := f.Denom()
	q, rem := new(big.Int).QuoRem(n, d, new(big.Int)) // truncates toward zero
	if rem.Sign() != 0 {
		away := mode == RoundUp
		if mode == RoundHalfUp || mode == RoundHalfEven {
			twice := new(big.Int).Lsh(new(big.Int).Abs(rem), 1)
			cmp := twice.Cmp(d)
			away = cmp > 0 || cmp == 0 && (mode == RoundHalfUp || q.Bit(0) == 1)
		}
		if away {
			q.Add(q, big.NewInt(int64(n.Sign())))
		}
	}
	return q.Int64(), q.IsInt64()
}

// post builds line i's posting in scope s (none when its amount is 0).
func (l RuleLine) post(i int, s *scope, eventAsset string) ([]Posting, error) {
	units, ok := s.amount(l.Amount)
	if !ok {
		return nil, fmt.Errorf("%w: %samount %q is missing", ErrInvalidEvent, s.where, l.Amount)
	}
	if units < 0 && !l.Signed {
		return nil, fmt.Errorf("%w: %samount %q is negative", ErrInvalidEvent, s.where, l.Amount)
	}
	resolve := func(fixed *uuid.UUID, role string) (*uuid.UUID, error) {
		if role == "" {
			return fixed, nil
		}
		id, ok := s.account(role)
		if !ok {
			return nil, fmt.Errorf("%w: %saccount role %q is missing", ErrInvalidEvent, s.where, role)
		}
		return &id, nil
	}
	account, err := resolve(l.AccountID, l.Account)
	if err != nil {
		return nil, err
	}
	direction := l.Direction
	if l.Signed {
		negative, err := resolve(l.NegativeAccountID, l.NegativeAccount)
		if err != nil {
			return nil, err
		}
		if units < 0 {
			if units == math.MinInt64 {
				return nil, fmt.Errorf("%w: %samount %q is out of range", ErrInvalidEvent, s.where, l.Amount)
			}
			units, direction = -units, direction.Opposite()
			if negative != nil {
				account = negative
			}
		}
	}
	asset := l.Asset
	if asset == "" {
		asset = eventAsset
	}
	if asset == "" {
		return nil, fmt.Errorf("%w: lines[%d] takes the event's asset and the event has none", ErrInvalidEvent, i)
	}
	if units == 0 {
		return nil, nil
	}
	return []Posting{{AccountID: *account, Direction: direction, Amount: money.Amount{Asset: asset, Units: units}}}, nil
}

func addInt64(a, b int64) (int64, bool) {
	c := a + b
	return c, (c > a) == (b > 0)
}

func flatten(m map[string][]*scope) []*scope {
	var out []*scope
	for _, k := range sortedKeys(m) {
		out = append(out, m[k]...)
	}
	return out
}

// unused returns the first (sorted) key of m that used does not hold.
func unused[V any](m map[string]V, used map[string]bool) string {
	for _, k := range sortedKeys(m) {
		if !used[k] {
			return k
		}
	}
	return ""
}
