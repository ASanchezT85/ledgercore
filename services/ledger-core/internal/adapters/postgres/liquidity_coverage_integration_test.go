// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// A customer asset marked as a claim (a receivable that may take years) does
// not back the customers: coverage reports it apart. The report as_of a date
// before the mark still shows it as liquid cash, as the audit trail did then
// (6.27).
func TestCoverageReportsClaimsApartFromLiquidFunds(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := apiContext(t, "req-claims", "api_key:"+uuid.NewString())
	now := time.Now().UTC()
	depositAt(t, s, f, "claim-1", 10_000, now.Add(-3*time.Hour)) // cash 10000 debit, wallet owed 9700

	update := func(u domain.AccountUpdate) {
		t.Helper()
		if _, err := s.UpdateAccount(ctx, f.tenantID, f.cash.ID, u, time.Now().UTC()); err != nil {
			t.Fatalf("update cash %+v: %v", u, err)
		}
		time.Sleep(5 * time.Millisecond) // audit rows get distinct, ordered timestamps
	}
	customer, claim, liquid := domain.FundCustomer, domain.LiquidityClaim, domain.LiquidityLiquid
	update(domain.AccountUpdate{FundClass: &customer}) // cash backs the customers
	update(domain.AccountUpdate{Liquidity: &claim})    // ...but it is a claim now
	update(domain.AccountUpdate{Liquidity: &liquid})   // ...and collected

	var changes []time.Time
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "account.update" {
			changes = append(changes, e.OccurredAt)
		}
	}
	if len(changes) != 3 {
		t.Fatalf("audited changes = %d, want 3", len(changes))
	}

	usd := func(assets, claims int64) domain.CoverageRow {
		return domain.CoverageRow{Asset: "USD", Assets: assets, Liabilities: 9_700, Claims: claims}
	}
	if rows := coverageAt(t, s, f, &changes[0]); len(rows) != 1 || rows[0] != usd(10_000, 0) {
		t.Errorf("after the customer mark = %+v, want 10000 liquid", rows)
	}
	before := changes[0].Add(-time.Millisecond)
	if rows := coverageAt(t, s, f, &before); len(rows) != 1 || rows[0] != usd(0, 0) {
		t.Errorf("before the customer mark = %+v, want nothing backing", rows)
	}
	if rows := coverageAt(t, s, f, &changes[1]); len(rows) != 1 || rows[0] != usd(0, 10_000) || rows[0].Covered() {
		t.Errorf("while it is a claim = %+v, want 10000 claims and not covered", rows)
	}
	if rows := coverageAt(t, s, f, nil); len(rows) != 1 || rows[0] != usd(10_000, 0) {
		t.Errorf("live after collecting = %+v, want 10000 liquid", rows)
	}

	// Only assets may be claims: a liability refuses the mark.
	if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, domain.AccountUpdate{Liquidity: &claim}, time.Now().UTC()); !errors.Is(err, domain.ErrLiquidityNotAsset) {
		t.Errorf("claim on a liability = %v, want ErrLiquidityNotAsset", err)
	}
}
