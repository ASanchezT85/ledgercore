// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

// FXQuote is an immutable rate between two assets (ADR-013): 1 unit of
// BaseAsset is Rate units of QuoteAsset, both in major units. Rate is kept as
// the decimal string the client sent; it is never a float.
type FXQuote struct {
	ID         uuid.UUID `json:"id"`
	TenantID   uuid.UUID `json:"tenant_id"`
	BaseAsset  string    `json:"base_asset"`
	QuoteAsset string    `json:"quote_asset"`
	Rate       string    `json:"rate"`
	Source     string    `json:"source"`
	QuotedAt   time.Time `json:"quoted_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	CreatedAt  time.Time `json:"created_at"`
}

// GroupFX names the quote that prices a posting group and the conversion
// account whose legs it judges.
type GroupFX struct {
	QuoteID   uuid.UUID `json:"quote_id"`
	AccountID uuid.UUID `json:"account_id"`
}

// PostingGroup is a set of single-asset posted transactions written in one
// database transaction (ADR-013).
type PostingGroup struct {
	ID             uuid.UUID `json:"id"`
	TenantID       uuid.UUID `json:"tenant_id"`
	LedgerID       uuid.UUID `json:"ledger_id"`
	IdempotencyKey string    `json:"idempotency_key"`
	Reference      string    `json:"reference,omitempty"`
	Description    string    `json:"description,omitempty"`
	FX             *GroupFX  `json:"fx,omitempty"`
	// Movement is the staged movement every member is written under, with the
	// stage (ADR-019).
	Movement *MovementRef `json:"movement,omitempty"`
	// EffectiveAtProvided is part of the idempotency fingerprint, as on a
	// transaction; members share the group's effective_at.
	EffectiveAtProvided bool          `json:"-"`
	Transactions        []Transaction `json:"transactions"`
	CreatedAt           time.Time     `json:"created_at"`
}

// MaxGroupMembers bounds the size of a posting group: payroll-size batches
// (6.32). The group stays one database transaction, so the limit is what that
// transaction takes in well under the request timeout; see docs/batches.md for
// the measurement.
const MaxGroupMembers = 5000

// FX and group rule violations.
var (
	ErrInvalidRate     = errors.New("domain: rate must be a positive decimal with at most 18 fractional digits")
	ErrInvalidQuote    = errors.New("domain: invalid fx quote")
	ErrQuoteExpired    = errors.New("domain: fx quote has expired")
	ErrRateMismatch    = errors.New("domain: conversion legs do not match the fx quote")
	ErrFXQuoteRequired = errors.New("domain: the ledger requires an fx quote for a movement in more than one asset")
	ErrInvalidGroup    = errors.New("domain: invalid posting group")
	ErrMixedAssetEntry = errors.New("domain: a posting group member holds one asset only")
)

var rateRe = regexp.MustCompile(`^[0-9]{1,20}(\.[0-9]{1,18})?$`)

// ParseRate parses a decimal rate exactly. It accepts what the fx_quotes
// column accepts: positive, below 1e20, at most 18 fractional digits.
func ParseRate(s string) (*big.Rat, error) {
	if !rateRe.MatchString(s) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRate, s)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRate, s)
	}
	return r, nil
}

// Validate checks a quote before it is stored.
func (q FXQuote) Validate() error {
	if err := money.ValidateAssetCode(q.BaseAsset); err != nil {
		return fmt.Errorf("%w: base_asset: %v", ErrInvalidQuote, err)
	}
	if err := money.ValidateAssetCode(q.QuoteAsset); err != nil {
		return fmt.Errorf("%w: quote_asset: %v", ErrInvalidQuote, err)
	}
	if q.BaseAsset == q.QuoteAsset {
		return fmt.Errorf("%w: base_asset and quote_asset must differ", ErrInvalidQuote)
	}
	if _, err := ParseRate(q.Rate); err != nil {
		return err
	}
	if q.Source == "" || len(q.Source) > 64 {
		return fmt.Errorf("%w: source must be 1-64 characters", ErrInvalidQuote)
	}
	if !q.ExpiresAt.After(q.QuotedAt) {
		return fmt.Errorf("%w: expires_at must be after quoted_at", ErrInvalidQuote)
	}
	return nil
}

// ValidateGroupMembers enforces the shape of a group: 2..MaxGroupMembers
// members, each balanced (checked when built) and in one asset.
func ValidateGroupMembers(members []Transaction) error {
	if len(members) < 2 || len(members) > MaxGroupMembers {
		return fmt.Errorf("%w: a group has 2 to %d transactions, got %d", ErrInvalidGroup, MaxGroupMembers, len(members))
	}
	for i, t := range members {
		for _, p := range t.Postings[1:] {
			if p.Amount.Asset != t.Postings[0].Amount.Asset {
				return fmt.Errorf("%w: transactions[%d] mixes %s and %s", ErrMixedAssetEntry, i,
					t.Postings[0].Amount.Asset, p.Amount.Asset)
			}
		}
	}
	return nil
}

// UnitFactor is the rate in minor units: one minor unit of the base asset is
// worth rate × 10^(exp(quote) − exp(base)) minor units of the quote asset.
func (q *FXQuote) UnitFactor() (*big.Rat, error) {
	if q == nil {
		return nil, fmt.Errorf("%w: convert needs the event's fx quote", ErrInvalidEvent)
	}
	rate, err := ParseRate(q.Rate)
	if err != nil {
		return nil, err
	}
	d := int64(AssetExponent(q.QuoteAsset) - AssetExponent(q.BaseAsset))
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(abs(d)), nil))
	if d >= 0 {
		return rate.Mul(rate, scale), nil
	}
	return rate.Quo(rate, scale), nil
}

// CheckConversion judges a group's conversion against its quote at now: the
// conversion account's net movement in the base asset (b) and in the quote
// asset (q) must be non-zero and of opposite sign, and |q| must be
// |b| × rate × 10^(exp(quote) − exp(base)) rounded down or up to a whole
// minor unit. Members are already balanced, so nets cannot overflow.
func CheckConversion(q FXQuote, account uuid.UUID, members []Transaction, now time.Time) error {
	if !now.Before(q.ExpiresAt) {
		return fmt.Errorf("%w: quote %s expired at %s", ErrQuoteExpired, q.ID, q.ExpiresAt.UTC().Format(time.RFC3339))
	}
	rate, err := ParseRate(q.Rate)
	if err != nil {
		return err
	}
	var base, quote int64
	for _, t := range members {
		for _, p := range t.Postings {
			if p.AccountID != account {
				continue
			}
			signed := p.Amount.Units
			if p.Direction == DirectionCredit {
				signed = -signed
			}
			switch p.Amount.Asset {
			case q.BaseAsset:
				base += signed
			case q.QuoteAsset:
				quote += signed
			}
		}
	}
	if base == 0 || quote == 0 || (base > 0) == (quote > 0) {
		return fmt.Errorf("%w: account %s must take one of %s/%s in and pay the other out (net %d %s, %d %s)",
			ErrRateMismatch, account, q.BaseAsset, q.QuoteAsset, base, q.BaseAsset, quote, q.QuoteAsset)
	}
	b, got := abs(base), abs(quote)
	want := new(big.Rat).Mul(new(big.Rat).SetInt64(b), rate)
	d := int64(AssetExponent(q.QuoteAsset) - AssetExponent(q.BaseAsset))
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(abs(d)), nil))
	if d >= 0 {
		want.Mul(want, scale)
	} else {
		want.Quo(want, scale)
	}
	floor := new(big.Int).Quo(want.Num(), want.Denom()) // both positive: truncation is floor
	ceil := new(big.Int).Set(floor)
	if !want.IsInt() {
		ceil.Add(ceil, big.NewInt(1))
	}
	g := big.NewInt(got)
	if g.Cmp(floor) != 0 && g.Cmp(ceil) != 0 {
		return fmt.Errorf("%w: %d %s at %s gives %s to %s %s, got %d", ErrRateMismatch,
			b, q.BaseAsset, q.Rate, floor, ceil, q.QuoteAsset, got)
	}
	return nil
}

// MovesSeveralAssets reports whether the postings of all the transactions
// hold more than one asset: the movements ledgers with require_fx_quote
// (ADR-018) refuse unless a quote prices them.
func MovesSeveralAssets(txs ...Transaction) bool {
	first := ""
	for _, t := range txs {
		for _, p := range t.Postings {
			if first == "" {
				first = p.Amount.Asset
			} else if p.Amount.Asset != first {
				return true
			}
		}
	}
	return false
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
