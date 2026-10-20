// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"testing"
	"time"
)

func TestDiscrepancyExceptionClock(t *testing.T) {
	created := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	d := Discrepancy{CreatedAt: created, Status: DiscrepancyOpen}
	d.SetSeverity(DefaultSeverity(KindAmountMismatch))
	if d.Severity != SeverityHigh || !d.DueAt.Equal(created.Add(24*time.Hour)) {
		t.Fatalf("amount_mismatch: severity %s due %s, want high due +24h", d.Severity, d.DueAt)
	}
	if DefaultSeverity(KindMissingInternal) != SeverityMedium {
		t.Error("missing_internal must default to medium")
	}

	now := created.Add(10 * time.Hour)
	if d.Age(now) != 10*time.Hour || d.SLABreached(now) {
		t.Fatalf("open at +10h: age %s breached %v, want 10h and not breached", d.Age(now), d.SLABreached(now))
	}
	// Raising the severity moves the deadline from creation, not from now.
	d.SetSeverity(SeverityCritical)
	if !d.SLABreached(now) {
		t.Fatal("critical (4h) at +10h must be breached")
	}

	// Resolving stops the clock; re-resolving keeps the first stamp.
	d.SetStatus(DiscrepancyResolved, created.Add(2*time.Hour))
	d.SetStatus(DiscrepancyResolved, created.Add(9*time.Hour))
	later := created.Add(100 * time.Hour)
	if d.Age(later) != 2*time.Hour || d.SLABreached(later) {
		t.Fatalf("resolved at +2h: age %s breached %v, want 2h and within SLA", d.Age(later), d.SLABreached(later))
	}
	// Reopening clears resolved_at and the clock runs again.
	d.SetStatus(DiscrepancyInvestigating, later)
	if d.ResolvedAt != nil || d.Age(later) != 100*time.Hour {
		t.Fatalf("reopened: resolved_at %v age %s", d.ResolvedAt, d.Age(later))
	}
}

func TestValidOwner(t *testing.T) {
	for _, ok := range []string{"ops-team", "api_key:0192", "user.42"} {
		if !ValidOwner(ok) {
			t.Errorf("ValidOwner(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "jane@bank.com", "Jane Doe", string(make([]byte, 129))} {
		if ValidOwner(bad) {
			t.Errorf("ValidOwner(%q) = true", bad)
		}
	}
}

func TestEvaluateBatch(t *testing.T) {
	b := SettlementBatch{BatchRef: "B-1", Asset: "USD", Gross: 3500, Fees: 100}
	payout := ExternalTransaction{ExternalRef: "B-1", Asset: "USD", Amount: 3400}
	cases := []struct {
		name     string
		captured int64
		payouts  []ExternalTransaction
		want     BatchStatus
	}{
		{"no payout yet stays open", 0, nil, BatchOpen},
		{"payout = net and captures = gross", 3500, []ExternalTransaction{payout}, BatchSettled},
		{"payout is gross, fees not deducted", 3500, []ExternalTransaction{{Asset: "USD", Amount: 3500}}, BatchMismatched},
		{"captures short of gross", 3000, []ExternalTransaction{payout}, BatchMismatched},
		{"payout in another asset", 3500, []ExternalTransaction{{Asset: "EUR", Amount: 3400}}, BatchMismatched},
		{"payout reported twice", 3500, []ExternalTransaction{payout, payout}, BatchMismatched},
	}
	for _, c := range cases {
		got, p, why := EvaluateBatch(b, c.captured, c.payouts)
		if got != c.want {
			t.Errorf("%s: status %s (%s), want %s", c.name, got, why, c.want)
		}
		if (got == BatchMismatched) != (why != "") || (len(c.payouts) > 0) != (p != nil) {
			t.Errorf("%s: why %q payout %v", c.name, why, p)
		}
	}
	if (SettlementBatch{BatchRef: "x", AccountID: [16]byte{1}, MetadataKey: "k", Asset: "USD", Gross: 1, Fees: 2}).Validate() == nil {
		t.Error("fees above gross must be rejected")
	}
}
