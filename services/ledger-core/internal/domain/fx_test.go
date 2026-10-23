// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

func TestParseRate(t *testing.T) {
	for _, ok := range []string{"1", "0.9213", "155.123456789012345678", "99999999999999999999"} {
		if _, err := ParseRate(ok); err != nil {
			t.Errorf("ParseRate(%q) = %v, want ok", ok, err)
		}
	}
	for _, bad := range []string{"", "0", "0.000", "-1", "1e3", "1.", ".5", "1,5", "0.1234567890123456789", "100000000000000000000"} {
		if _, err := ParseRate(bad); !errors.Is(err, ErrInvalidRate) {
			t.Errorf("ParseRate(%q) = %v, want ErrInvalidRate", bad, err)
		}
	}
}

func leg(account uuid.UUID, d Direction, asset string, units int64) Posting {
	return Posting{ID: uuid.New(), AccountID: account, Direction: d, Amount: money.Amount{Asset: asset, Units: units}}
}

// fxGroup is a customer selling base for quote through account fx:
// customer -base-> fx, fx -quote-> customer.
func fxGroup(fx uuid.UUID, base string, b int64, quote string, q int64) []Transaction {
	customer := uuid.New()
	return []Transaction{
		{Postings: []Posting{leg(customer, DirectionDebit, base, b), leg(fx, DirectionCredit, base, b)}},
		{Postings: []Posting{leg(fx, DirectionDebit, quote, q), leg(customer, DirectionCredit, quote, q)}},
	}
}

func TestCheckConversion(t *testing.T) {
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	fx := uuid.New()
	quote := func(base, q, rate string) FXQuote {
		return FXQuote{ID: uuid.New(), BaseAsset: base, QuoteAsset: q, Rate: rate,
			QuotedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute)}
	}
	cases := []struct {
		name    string
		q       FXQuote
		members []Transaction
		want    error
	}{
		// The fx account takes base in (credit) and pays quote out (debit)
		// from the customer's point of view; nets have opposite signs.
		{"exact", quote("USD", "EUR", "0.9213"), fxGroup(fx, "USD", 10000, "EUR", 9213), nil},
		{"rounded down", quote("USD", "EUR", "0.92135"), fxGroup(fx, "USD", 10000, "EUR", 9213), nil},
		{"rounded up", quote("USD", "EUR", "0.92135"), fxGroup(fx, "USD", 10000, "EUR", 9214), nil},
		{"one unit too far", quote("USD", "EUR", "0.92135"), fxGroup(fx, "USD", 10000, "EUR", 9215), ErrRateMismatch},
		{"reverse direction", quote("USD", "EUR", "0.9213"), fxGroup(fx, "EUR", 9213, "USD", 10000), nil},
		// JPY has exponent 0: 100.00 USD at 150.25 is 15025 JPY.
		{"exponent down", quote("USD", "JPY", "150.25"), fxGroup(fx, "USD", 10000, "JPY", 15025), nil},
		// BTC has exponent 8: 1000.00 USD at 0.0000155 is 0.0155 BTC = 1550000 sats.
		{"exponent up", quote("USD", "BTC", "0.0000155"), fxGroup(fx, "USD", 100000, "BTC", 1550000), nil},
		{"wrong quote asset", quote("USD", "GBP", "0.79"), fxGroup(fx, "USD", 10000, "EUR", 7900), ErrRateMismatch},
		{"account not converting", quote("USD", "EUR", "0.9213"), fxGroup(uuid.New(), "USD", 10000, "EUR", 9213), ErrRateMismatch},
		{"expired", FXQuote{BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213", ExpiresAt: now},
			fxGroup(fx, "USD", 10000, "EUR", 9213), ErrQuoteExpired},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckConversion(c.q, fx, c.members, now)
			if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("CheckConversion = %v, want %v", err, c.want)
			}
		})
	}

	// Both legs on the same side (fx takes USD and EUR in) is no conversion.
	customer := uuid.New()
	sameSide := []Transaction{
		{Postings: []Posting{leg(customer, DirectionCredit, "USD", 10000), leg(fx, DirectionDebit, "USD", 10000)}},
		{Postings: []Posting{leg(fx, DirectionDebit, "EUR", 9213), leg(customer, DirectionCredit, "EUR", 9213)}},
	}
	if err := CheckConversion(quote("USD", "EUR", "0.9213"), fx, sameSide, now); !errors.Is(err, ErrRateMismatch) {
		t.Fatalf("same-side legs = %v, want ErrRateMismatch", err)
	}
}

func TestValidateGroupMembers(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	usd := Transaction{Postings: []Posting{leg(a, DirectionDebit, "USD", 1), leg(b, DirectionCredit, "USD", 1)}}
	mixed := Transaction{Postings: []Posting{
		leg(a, DirectionDebit, "USD", 1), leg(b, DirectionCredit, "USD", 1),
		leg(a, DirectionDebit, "EUR", 1), leg(b, DirectionCredit, "EUR", 1),
	}}
	if err := ValidateGroupMembers([]Transaction{usd, usd}); err != nil {
		t.Fatalf("two single-asset members = %v", err)
	}
	if err := ValidateGroupMembers([]Transaction{usd}); !errors.Is(err, ErrInvalidGroup) {
		t.Fatalf("one member = %v, want ErrInvalidGroup", err)
	}
	if err := ValidateGroupMembers([]Transaction{usd, mixed}); !errors.Is(err, ErrMixedAssetEntry) {
		t.Fatalf("mixed member = %v, want ErrMixedAssetEntry", err)
	}
}

func TestFXQuoteValidate(t *testing.T) {
	now := time.Now()
	good := FXQuote{BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.92", Source: "ecb", QuotedAt: now, ExpiresAt: now.Add(time.Minute)}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid quote = %v", err)
	}
	for name, mutate := range map[string]func(*FXQuote){
		"same assets":    func(q *FXQuote) { q.QuoteAsset = "USD" },
		"bad asset":      func(q *FXQuote) { q.BaseAsset = "usd" },
		"no source":      func(q *FXQuote) { q.Source = "" },
		"expires first":  func(q *FXQuote) { q.ExpiresAt = q.QuotedAt },
		"zero rate":      func(q *FXQuote) { q.Rate = "0" },
		"float-ish rate": func(q *FXQuote) { q.Rate = "9.2e-1" },
	} {
		q := good
		mutate(&q)
		if err := q.Validate(); err == nil {
			t.Errorf("%s: Validate() = nil, want an error", name)
		}
	}
}
