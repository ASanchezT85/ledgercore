// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestDetectPII(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ana.perez@example.com", PIIEmail},
		{"contact: Ana <ana+billing@mail.example.co>", PIIEmail},
		{"4111 1111 1111 1111", PIICard},
		{"4111-1111-1111-1111", PIICard},
		{"ref4111111111111111", PIICard},
		{"378282246310005", PIICard}, // Amex, 15 digits
		{"+1 (555) 123-4567", PIIPhone},
		{"+34 600 000 000", PIIPhone},
		{"+18095551234", PIIPhone},
		{"DE89 3704 0044 0532 0130 00", PIIIBAN},
		{"iban gb82west12345698765432 please", PIIIBAN},
		{"NL91ABNA0417164300", PIIIBAN},

		{"ord_123", ""},
		{"2026-10-19T12:00:00Z", ""},
		{"0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", ""},
		// Ids that used to read as card numbers (6.37): their dash-joined
		// digit runs pass Luhn, like the production order ids that hit it.
		{"c38f5a29-ef47-4898-8818-8331faf51811", ""},
		{"641a686b-8aaa-41d5-8027-17149490d68b", ""},
		{"3630957f-5563-4050-9504-5b1e7813ed5e", ""},
		{"C38F5A29-EF47-4898-8818-8331FAF51811", ""},
		{"order c38f5a29-ef47-4898-8818-8331faf51811 card 4111 1111 1111 1111", PIICard},
		{"4111111111111112", ""},        // fails Luhn
		{"1729350000000", ""},           // epoch milliseconds: leading 1
		{"41111111111111111111111", ""}, // 23 digits: no card is that long
		{"+12", ""},                     // too few digits for a phone
		{"10.50", ""},                   // a normalized JSON number
		{"DE89370400440532013001", ""},  // fails mod 97
		{"user at example dot com", ""},
	}
	for _, c := range cases {
		if got := DetectPII(c.in); got != c.want {
			t.Errorf("DetectPII(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestValidateMetadataRejectsPIIWithoutEchoingIt(t *testing.T) {
	for _, v := range []string{
		"ana.perez@example.com", "4111 1111 1111 1111", "+1 (555) 123-4567", "DE89 3704 0044 0532 0130 00",
	} {
		err := ValidateMetadata(map[string]string{"note": v})
		if !errors.Is(err, ErrMetadataPII) {
			t.Fatalf("value %q: err = %v, want ErrMetadataPII", v, err)
		}
		if strings.Contains(err.Error(), v) || !strings.Contains(err.Error(), `"note"`) {
			t.Errorf("error %q must name the key and never the value", err)
		}
	}
	// PII in the key itself: the key is not named either.
	key := "ana.perez@example.com"
	err := ValidateMetadata(map[string]string{key: "x"})
	if !errors.Is(err, ErrMetadataPII) || strings.Contains(err.Error(), key) {
		t.Errorf("PII key: err = %v, want ErrMetadataPII without the key", err)
	}
}

func TestValidateMetadataLimits(t *testing.T) {
	if err := ValidateMetadata(nil); err != nil {
		t.Fatalf("nil metadata: %v", err)
	}
	if err := ValidateMetadata(map[string]string{"order": "ord_1", "channel": "web"}); err != nil {
		t.Fatalf("clean metadata: %v", err)
	}
	many := make(map[string]string, MaxMetadataKeys+1)
	for i := 0; i <= MaxMetadataKeys; i++ {
		many[strings.Repeat("k", i+1)] = "v"
	}
	big := strings.Repeat("x", MaxMetadataValueLen+1)
	for name, m := range map[string]map[string]string{
		"too many keys":  many,
		"empty key":      {"": "v"},
		"key too long":   {strings.Repeat("k", MaxMetadataKeyLen+1): "v"},
		"value too long": {"note": big},
	} {
		err := ValidateMetadata(m)
		if !errors.Is(err, ErrMetadataTooLarge) {
			t.Errorf("%s: err = %v, want ErrMetadataTooLarge", name, err)
		}
		if err != nil && strings.Contains(err.Error(), big) {
			t.Errorf("%s: error echoes the value", name)
		}
	}
}

func TestCheckAllowedKeys(t *testing.T) {
	md := map[string]string{"order": "ord_1", "channel": "web"}
	if err := CheckAllowedKeys(md, nil); err != nil {
		t.Fatalf("no allowlist: %v", err)
	}
	if err := CheckAllowedKeys(md, []string{"channel", "order"}); err != nil {
		t.Fatalf("allowed keys: %v", err)
	}
	err := CheckAllowedKeys(md, []string{"order"})
	if !errors.Is(err, ErrMetadataKeyNotAllowed) || !strings.Contains(err.Error(), `"channel"`) || strings.Contains(err.Error(), "web") {
		t.Fatalf("err = %v, want ErrMetadataKeyNotAllowed naming the key and not the value", err)
	}
	if err := CheckAllowedKeys(md, []string{}); !errors.Is(err, ErrMetadataKeyNotAllowed) {
		t.Fatalf("empty allowlist: err = %v, want ErrMetadataKeyNotAllowed", err)
	}
	if err := CheckAllowedKeys(nil, []string{}); err != nil {
		t.Fatalf("no metadata under an empty allowlist: %v", err)
	}
}

func TestMetadataPolicyNormalize(t *testing.T) {
	p, err := MetadataPolicy{TransactionKeys: []string{"order", "channel", "order"}, AccountKeys: []string{}}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	want := MetadataPolicy{TransactionKeys: []string{"channel", "order"}, AccountKeys: []string{}}
	if !p.Equal(want) {
		t.Fatalf("normalized = %+v, want %+v", p, want)
	}
	if p.Equal(MetadataPolicy{TransactionKeys: []string{"channel", "order"}}) {
		t.Fatal("an empty allowlist must differ from none")
	}
	if _, err := (MetadataPolicy{AccountKeys: []string{""}}).Normalize(); !errors.Is(err, ErrMetadataTooLarge) {
		t.Fatalf("empty key: err = %v", err)
	}
	if _, err := (MetadataPolicy{AccountKeys: []string{"a@b.co"}}).Normalize(); !errors.Is(err, ErrMetadataPII) {
		t.Fatalf("PII key: err = %v", err)
	}
}

func TestCoverageRow(t *testing.T) {
	cases := []struct {
		row       CoverageRow
		covered   bool
		shortfall int64
	}{
		{CoverageRow{Asset: "USD", Assets: 10_000, Liabilities: 9_700}, true, 0},
		{CoverageRow{Asset: "USD", Assets: 9_700, Liabilities: 9_700}, true, 0},
		{CoverageRow{Asset: "USD", Assets: 5_000, Liabilities: 9_700}, false, 4_700},
		{CoverageRow{Asset: "USD", Assets: -100, Liabilities: 0}, false, 100},
	}
	for _, c := range cases {
		if c.row.Covered() != c.covered || c.row.Shortfall() != c.shortfall {
			t.Errorf("%+v: covered=%v shortfall=%d, want %v %d", c.row, c.row.Covered(), c.row.Shortfall(), c.covered, c.shortfall)
		}
	}
}

func TestDefaultFundClass(t *testing.T) {
	for typ, want := range map[AccountType]FundClass{
		AccountLiability: FundCustomer, AccountAsset: FundOwn, AccountEquity: FundOwn,
		AccountRevenue: FundOwn, AccountExpense: FundOwn,
	} {
		if got := DefaultFundClass(typ); got != want {
			t.Errorf("DefaultFundClass(%s) = %s, want %s", typ, got, want)
		}
	}
}
