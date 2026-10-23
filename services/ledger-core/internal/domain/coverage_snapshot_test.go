// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCoverageSnapshotCanonicalReportIsStable(t *testing.T) {
	ledger := uuid.MustParse("3542b9a6-1111-4222-8333-444455556666")
	asOf := time.Date(2026, 9, 30, 23, 59, 59, 0, time.FixedZone("UTC-4", -4*3600)) // 2026-10-01T03:59:59Z
	rows := []CoverageRow{
		{Asset: "USD", Assets: 5000, Liabilities: 9700, Receivables: 500, NegativeAccounts: 1},
		{Asset: "EUR", Assets: 50},
	}

	a := NewCoverageSnapshot(uuid.New(), uuid.New(), ledger, asOf, rows, "api_key:x", time.Now())
	// v2 (6.27) adds customer_claims; the v1 bytes are no longer written, and
	// TestCoverageSnapshotCarriesClaimsAndReadsV1 covers reading them back.
	const want = `{"format":"ledgercore.coverage.v2","ledger_id":"3542b9a6-1111-4222-8333-444455556666",` +
		`"as_of":"2026-10-01T03:59:59Z","data":[` +
		`{"asset":"EUR","customer_assets":"50","customer_liabilities":"0","customer_receivables":"0","negative_accounts":0,"customer_claims":"0"},` +
		`{"asset":"USD","customer_assets":"5000","customer_liabilities":"9700","customer_receivables":"500","negative_accounts":1,"customer_claims":"0"}]}`
	if a.Report != want {
		t.Fatalf("report =\n%s\nwant\n%s", a.Report, want)
	}
	if sum := sha256.Sum256([]byte(a.Report)); string(a.Hash) != string(sum[:]) {
		t.Fatalf("hash is not sha256(report)")
	}

	// Who took it, when, its id and the order the rows came in do not change the hash.
	b := NewCoverageSnapshot(uuid.New(), uuid.New(), ledger, asOf.UTC(), []CoverageRow{rows[1], rows[0]}, "operator", time.Unix(0, 0))
	if string(a.Hash) != string(b.Hash) {
		t.Fatal("same facts hashed differently")
	}

	// A different amount does.
	rows[0].Assets++
	if c := NewCoverageSnapshot(uuid.New(), uuid.New(), ledger, asOf, rows, "x", time.Now()); string(c.Hash) == string(a.Hash) {
		t.Fatal("a different report hashed the same")
	}

	got, err := a.Rows()
	if err != nil || len(got) != 2 || got[0].Asset != "EUR" || got[1] != (CoverageRow{Asset: "USD", Assets: 5000, Liabilities: 9700, Receivables: 500, NegativeAccounts: 1}) {
		t.Fatalf("Rows() = %+v (%v)", got, err)
	}
}
