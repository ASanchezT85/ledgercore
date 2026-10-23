// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAccountTransitions(t *testing.T) {
	valid := [][2]AccountStatus{
		{AccountRegistered, AccountEmailVerified}, {AccountEmailVerified, AccountMFAEnrolled},
		{AccountMFAEnrolled, AccountSandbox}, {AccountSandbox, AccountUnderReview},
		{AccountUnderReview, AccountApproved}, {AccountUnderReview, AccountRejected},
		{AccountRejected, AccountUnderReview}, {AccountApproved, AccountSuspended}, {AccountSuspended, AccountApproved},
	}
	allowed := map[[2]AccountStatus]bool{}
	for _, v := range valid {
		allowed[v] = true
		if !CanTransition(v[0], v[1]) {
			t.Errorf("%s → %s should be allowed", v[0], v[1])
		}
	}
	// Every other pair, itself included, is refused: nothing skips a step, nobody
	// is approved without a review, and an unknown status goes nowhere.
	all := []AccountStatus{AccountRegistered, AccountEmailVerified, AccountMFAEnrolled, AccountSandbox,
		AccountUnderReview, AccountApproved, AccountRejected, AccountSuspended, "bogus", ""}
	for _, from := range all {
		for _, to := range all {
			if !allowed[[2]AccountStatus{from, to}] && CanTransition(from, to) {
				t.Errorf("%s → %s should be refused", from, to)
			}
		}
	}
}

func TestEnvironmentGate(t *testing.T) {
	for _, s := range []AccountStatus{AccountRegistered, AccountEmailVerified, AccountMFAEnrolled, AccountSuspended, "", "bogus"} {
		if s.AllowsSandbox() || s.AllowsLive() {
			t.Errorf("%q must allow neither environment", s)
		}
	}
	for _, s := range []AccountStatus{AccountSandbox, AccountUnderReview, AccountRejected} {
		if !s.AllowsSandbox() || s.AllowsLive() {
			t.Errorf("%q must allow sandbox only", s)
		}
	}
	if !AccountApproved.AllowsSandbox() || !AccountApproved.AllowsLive() {
		t.Error("approved must allow both")
	}
}

func TestDecisionTargets(t *testing.T) {
	for d, want := range map[string][2]AccountStatus{
		DecisionApprove: {AccountUnderReview, AccountApproved}, DecisionReject: {AccountUnderReview, AccountRejected},
		DecisionSuspend: {AccountApproved, AccountSuspended}, DecisionReinstate: {AccountSuspended, AccountApproved},
	} {
		from, to, ok := DecisionTarget(d)
		if !ok || from != want[0] || to != want[1] || !CanTransition(from, to) {
			t.Errorf("decision %s → %s→%s ok=%v", d, from, to, ok)
		}
	}
	if _, _, ok := DecisionTarget("delete"); ok {
		t.Error("unknown decision accepted")
	}
}

func goodProfile() AccountProfile {
	return AccountProfile{
		Kind: KindCompany, LegalName: "  Acme   Payments SpA ", RegistrationNumber: "76.123.456-7", TaxID: "76123456-7",
		Country: "cl", Region: "Región Metropolitana", City: "Santiago", AddressLine: "Av. Providencia 1234",
		PostalCode: "7500000", Website: "https://acme.example.com", Phone: "+56 (9) 1234-5678",
	}
}

func TestProfileNormalizes(t *testing.T) {
	p, err := goodProfile().Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if p.LegalName != "Acme Payments SpA" || p.Country != "CL" || p.Phone != "+56912345678" {
		t.Errorf("not normalized: %+v", p)
	}
}

func TestProfileRejects(t *testing.T) {
	cases := map[string]func(*AccountProfile){
		"kind":                func(p *AccountProfile) { p.Kind = "ngo" },
		"legal_name":          func(p *AccountProfile) { p.LegalName = " x " },
		"registration_number": func(p *AccountProfile) { p.Kind = KindPerson },
		"tax_id":              func(p *AccountProfile) { p.TaxID = "" },
		"country":             func(p *AccountProfile) { p.Country = "ZZ" },
		"region":              func(p *AccountProfile) { p.Region = "" },
		"city":                func(p *AccountProfile) { p.City = strings.Repeat("c", 101) },
		"address_line":        func(p *AccountProfile) { p.AddressLine = "a\x00b street" },
		"postal_code":         func(p *AccountProfile) { p.PostalCode = "75-00" },
		"website":             func(p *AccountProfile) { p.Website = "javascript:alert(1)" },
		"phone":               func(p *AccountProfile) { p.Phone = "912345678" },
	}
	for field, mutate := range cases {
		p := goodProfile()
		mutate(&p)
		_, err := p.Normalize()
		pe, ok := err.(ProfileError)
		if !ok || pe.Field != field {
			t.Errorf("%s: got %v", field, err)
		}
	}
}

func TestPostalCodesByCountry(t *testing.T) {
	for _, c := range []struct{ country, in, want string }{
		{"US", "94105-1234", "94105-1234"}, {"CA", "k1a0b1", "K1A 0B1"}, {"GB", "sw1a1aa", "SW1A 1AA"},
		{"BR", "01310100", "01310-100"}, {"AR", "c1425abc", "C1425ABC"}, {"NL", "1011 ab", "1011 AB"},
	} {
		got, ok := NormalizePostalCode(c.country, c.in)
		if !ok || got != c.want {
			t.Errorf("%s %q → %q ok=%v, want %q", c.country, c.in, got, ok, c.want)
		}
	}
	for _, c := range [][2]string{{"US", "9410"}, {"CL", "75000"}, {"MX", "ABCDE"}, {"NL", "!"}} {
		if _, ok := NormalizePostalCode(c[0], c[1]); ok {
			t.Errorf("%s %q accepted", c[0], c[1])
		}
	}
}

func TestVerificationCode(t *testing.T) {
	now := time.Now()
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		plain, vc, err := NewVerificationCode(uuid.New(), uuid.New(), ChannelEmail, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(plain) != 6 || strings.Trim(plain, "0123456789") != "" {
			t.Fatalf("code %q is not 6 digits", plain)
		}
		seen[plain] = true
		if !CodeMatches(vc.ID, plain, vc.SecretHash) || CodeMatches(vc.ID, "x"+plain, vc.SecretHash) || CodeMatches(uuid.New(), plain, vc.SecretHash) {
			t.Fatal("hash does not bind the code to its row")
		}
		if !vc.ExpiresAt.Equal(now.Add(CodeTTL)) {
			t.Error("wrong expiry")
		}
	}
	if len(seen) < 40 {
		t.Errorf("only %d distinct codes in 50 draws", len(seen))
	}
}
