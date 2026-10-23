// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Only an asset can be a claim: liquidity says how fast an asset pays out.
func TestLiquidityIsClaimOnlyForAssets(t *testing.T) {
	if err := CheckLiquidity(AccountAsset, LiquidityClaim); err != nil {
		t.Errorf("claim on an asset = %v, want nil", err)
	}
	if err := CheckLiquidity(AccountLiability, LiquidityClaim); !errors.Is(err, ErrLiquidityNotAsset) {
		t.Errorf("claim on a liability = %v, want ErrLiquidityNotAsset", err)
	}
	if err := CheckLiquidity(AccountLiability, LiquidityLiquid); err != nil {
		t.Errorf("liquid liability = %v, want nil", err)
	}
}

// PATCH changes liquidity like the other controls: a real change is applied,
// the same value is a no-op, and a claim on a liability is refused.
func TestApplyChangesLiquidity(t *testing.T) {
	claim := LiquidityClaim
	asset := Account{ID: uuid.New(), Type: AccountAsset, Status: AccountActive, FundClass: FundCustomer,
		Liquidity: LiquidityLiquid, Postable: true, CreatedAt: time.Now()}
	next, changed, err := asset.Apply(AccountUpdate{Liquidity: &claim}, nil)
	if err != nil || !changed || next.Liquidity != LiquidityClaim {
		t.Fatalf("claim on an asset = (%+v, %v, %v), want changed to claim", next.Liquidity, changed, err)
	}
	if _, changed, err := next.Apply(AccountUpdate{Liquidity: &claim}, nil); err != nil || changed {
		t.Errorf("same liquidity again = (changed %v, %v), want a no-op", changed, err)
	}

	liability := Account{ID: uuid.New(), Type: AccountLiability, Status: AccountActive, FundClass: FundCustomer,
		Liquidity: LiquidityLiquid, Postable: true, CreatedAt: time.Now()}
	if _, _, err := liability.Apply(AccountUpdate{Liquidity: &claim}, nil); !errors.Is(err, ErrLiquidityNotAsset) {
		t.Errorf("claim on a liability = %v, want ErrLiquidityNotAsset", err)
	}
}

// A snapshot written now carries the claims; one taken before the split (v1)
// still reads back, with no claims, and keeps the bytes it was hashed with.
func TestCoverageSnapshotCarriesClaimsAndReadsV1(t *testing.T) {
	ledgerID, asOf := uuid.New(), time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	rows := []CoverageRow{{Asset: "USD", Assets: 5000, Liabilities: 9700, Receivables: 100, NegativeAccounts: 1, Claims: 4000}}
	snap := NewCoverageSnapshot(uuid.New(), uuid.New(), ledgerID, asOf, rows, "test", asOf)
	got, err := snap.Rows()
	if err != nil || len(got) != 1 || got[0] != rows[0] {
		t.Fatalf("v2 rows = %+v (%v), want %+v", got, err, rows)
	}

	v1 := `{"format":"ledgercore.coverage.v1","ledger_id":"` + ledgerID.String() + `","as_of":"2026-10-01T00:00:00Z",` +
		`"data":[{"asset":"USD","customer_assets":"5000","customer_liabilities":"9700","customer_receivables":"100","negative_accounts":1}]}`
	old := CoverageSnapshot{ID: uuid.New(), LedgerID: ledgerID, AsOf: asOf, Report: v1}
	got, err = old.Rows()
	want := CoverageRow{Asset: "USD", Assets: 5000, Liabilities: 9700, Receivables: 100, NegativeAccounts: 1}
	if err != nil || len(got) != 1 || got[0] != want {
		t.Errorf("v1 rows = %+v (%v), want %+v", got, err, want)
	}

	unknown := CoverageSnapshot{ID: uuid.New(), Report: `{"format":"ledgercore.coverage.v9","data":[]}`}
	if _, err := unknown.Rows(); err == nil {
		t.Error("an unknown report format must not be read")
	}
}
