// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"reflect"
	"testing"
)

func asset(path string, fc FundClass, liq Liquidity, units int64) ExposureAccount {
	p, _ := ProviderOf(path, nil)
	return ExposureAccount{Path: path, Provider: p, Type: AccountAsset, FundClass: fc, Liquidity: liq, Asset: "MXN", PostedDebits: units}
}

func wallet(path string, units int64) ExposureAccount {
	return ExposureAccount{Path: path, Type: AccountLiability, FundClass: FundCustomer, Liquidity: LiquidityLiquid, Asset: "MXN", PostedCredits: units}
}

func TestHolderOf(t *testing.T) {
	for _, c := range []struct {
		path string
		meta map[string]string
		want string
		ok   bool
	}{
		{"liabilities:holder:ana:available", nil, "ana", true},
		{"liabilities/holder/ana", nil, "ana", true},
		{"liabilities:holder:ana", map[string]string{"holder": "beto"}, "beto", true},
		{"liabilities:wallets", nil, "", false},
		{"liabilities:holder", nil, "", false},
	} {
		got, ok := HolderOf(c.path, c.meta)
		if got != c.want || ok != c.ok {
			t.Errorf("HolderOf(%q) = %q, %v; want %q, %v", c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestProviderExposures(t *testing.T) {
	accts := []ExposureAccount{
		asset("assets:provider:bank_x:custody", FundCustomer, LiquidityLiquid, 600),
		asset("assets:provider:bank_x:fees", FundOwn, LiquidityLiquid, 40),
		asset("assets:provider:bank_x:estate", FundCustomer, LiquidityClaim, 25),
		{Path: "liabilities:provider:bank_x:payable", Provider: "bank_x", Type: AccountLiability, FundClass: FundOwn, Asset: "MXN", PostedCredits: 7},
		asset("assets:provider:psp_z:custody", FundCustomer, LiquidityLiquid, 300),
		asset("assets:cash", FundOwn, LiquidityLiquid, 999), // names no provider
		{Path: "revenue:provider:bank_x:fees", Provider: "bank_x", Type: AccountRevenue, Asset: "MXN", PostedCredits: 5},
	}
	want := []ProviderExposure{
		{Provider: "bank_x", Asset: "MXN", Custody: 600, Claims: 25, Own: 40, Payable: 7},
		{Provider: "psp_z", Asset: "MXN", Custody: 300},
	}
	if got := ProviderExposures(accts); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestPoolMatrix(t *testing.T) {
	accts := []ExposureAccount{
		asset("assets:provider:bank_x:custody", FundCustomer, LiquidityLiquid, 600),
		asset("assets:provider:psp_z:custody", FundCustomer, LiquidityLiquid, 300),
		asset("assets:provider:old:estate", FundCustomer, LiquidityClaim, 5000), // a claim never weighs
		wallet("liabilities:holder:ana:available", 500),
		wallet("liabilities:holder:ana:incoming", 100),
		wallet("liabilities:holder:beto:available", 301),
		wallet("liabilities:customers:legacy", 1),
		{Path: "liabilities:holder:carla:available", Type: AccountLiability, FundClass: FundCustomer, Liquidity: LiquidityLiquid,
			Asset: "MXN", PostedDebits: 50}, // in the red: no exposure, and it lowers nobody's
	}
	got := PoolMatrix(accts, ProviderExposures(accts))
	want := []HolderExposure{
		{Holder: "", Asset: "MXN", Balance: 1, Shares: []ProviderShare{{"bank_x", 1}, {"psp_z", 0}}},
		{Holder: "ana", Asset: "MXN", Balance: 600, Shares: []ProviderShare{{"bank_x", 400}, {"psp_z", 200}}},
		{Holder: "beto", Asset: "MXN", Balance: 301, Shares: []ProviderShare{{"bank_x", 201}, {"psp_z", 100}}}, // 200.67 / 100.33: the remainder goes to the larger one
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	for _, r := range got {
		var sum int64
		for _, s := range r.Shares {
			sum += s.Amount
		}
		if sum != r.Balance {
			t.Errorf("%q: shares add up to %d, balance %d", r.Holder, sum, r.Balance)
		}
	}
}

func TestPoolMatrixNoCustodyLeavesBalanceUnplaced(t *testing.T) {
	accts := []ExposureAccount{
		asset("assets:provider:bank_x:custody", FundCustomer, LiquidityLiquid, -50),
		wallet("liabilities:holder:ana:available", 80),
	}
	got := PoolMatrix(accts, ProviderExposures(accts))
	want := []HolderExposure{{Holder: "ana", Asset: "MXN", Balance: 80, Unplaced: 80}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestPoolMatrixDoesNotOverflow(t *testing.T) {
	const big = int64(1) << 62
	accts := []ExposureAccount{
		asset("assets:provider:a:custody", FundCustomer, LiquidityLiquid, big),
		asset("assets:provider:b:custody", FundCustomer, LiquidityLiquid, big/2),
		wallet("liabilities:holder:ana:available", big),
	}
	got := PoolMatrix(accts, ProviderExposures(accts))
	if len(got) != 1 || got[0].Shares[0].Amount+got[0].Shares[1].Amount != big {
		t.Fatalf("got %+v", got)
	}
}

func TestBackingBreaksAndCoverageOf(t *testing.T) {
	accts := []ExposureAccount{
		asset("assets:provider:bank_x:custody", FundCustomer, LiquidityLiquid, 100),
		asset("assets:provider:psp_z:custody", FundCustomer, LiquidityLiquid, -30),
		wallet("liabilities:holder:ana:available", 150),
	}
	cov := CoverageOf(accts)
	if want := []CoverageRow{{Asset: "MXN", Assets: 70, Liabilities: 150}}; !reflect.DeepEqual(cov, want) {
		t.Fatalf("coverage = %+v, want %+v", cov, want)
	}
	got := BackingBreaks(ProviderExposures(accts), cov)
	want := []BackingBreak{
		{Kind: BreakLedgerShortfall, Asset: "MXN", Amount: 80},
		{Kind: BreakNegativeCustody, Provider: "psp_z", Asset: "MXN", Amount: 30},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if b := BackingBreaks(nil, nil); len(b) != 0 {
		t.Fatalf("a ledger with nothing has no breaks, got %+v", b)
	}
}
