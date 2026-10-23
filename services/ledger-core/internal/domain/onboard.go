// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"fmt"
	"regexp"
	"strings"
)

// Fixed chart of a holder and of a provider (6.5, ADR-020 §1). A holder is one
// parent account and 1 to 3 leaves; a provider is its own accounts only, so a
// new provider adds nothing per holder. The accounts carry their attributes
// (provider, fund_class, liquidity): nothing reads the names (6.6).

// Leaves of a holder.
const (
	HolderAvailable  = "available"  // what the holder can spend
	HolderIncoming   = "incoming"   // funds not yet released
	HolderReceivable = "receivable" // what the holder owes (an asset)
)

// Leaves of a provider.
const (
	ProviderCustody    = "custody"    // money physically there (customer, liquid)
	ProviderReceivable = "receivable" // settlements still to arrive (own)
	ProviderPayable    = "payable"    // what the operator owes it (own)
)

var onboardName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,63}$`)

// CheckOnboardName refuses a holder or provider id that would break the path
// (":" and "/" separate levels) or is empty or too long.
func CheckOnboardName(kind, name string) error {
	if !onboardName.MatchString(name) {
		return fmt.Errorf("%s must be 1-64 characters of letters, digits, _ . @ -, starting with a letter or digit", kind)
	}
	return nil
}

// HolderAccounts returns the accounts of holder h: the parent
// liabilities:holder:<h> (so the subtree can be frozen or read as one) and the
// requested leaves, "available" by default. Callers fill ID, tenant, ledger,
// status and time.
func HolderAccounts(h string, leaves []string) ([]Account, error) {
	if err := CheckOnboardName("holder", h); err != nil {
		return nil, err
	}
	if len(leaves) == 0 {
		leaves = []string{HolderAvailable}
	}
	base := "liabilities:holder:" + h
	out := []Account{{Name: base, Path: base, Type: AccountLiability, NormalBalance: NormalCredit, FundClass: FundCustomer, Liquidity: LiquidityLiquid}}
	seen := map[string]bool{}
	for _, l := range leaves {
		if seen[l] {
			return nil, fmt.Errorf("leaf %q listed twice", l)
		}
		seen[l] = true
		a := Account{Name: base + ":" + l, Path: base + ":" + l, Liquidity: LiquidityLiquid}
		switch l {
		case HolderAvailable, HolderIncoming:
			a.Type, a.NormalBalance, a.FundClass = AccountLiability, NormalCredit, FundCustomer
		case HolderReceivable:
			// owed by the holder to the operator: it backs nobody's money
			a.Type, a.NormalBalance, a.FundClass, a.AllowNegative = AccountAsset, NormalDebit, FundOwn, true
		default:
			return nil, fmt.Errorf("leaf %q is not one of available, incoming, receivable", l)
		}
		out = append(out, a)
	}
	return out, nil
}

// ProviderAccounts returns provider p's accounts, all three by default. The
// provider is lower-cased and stored as the accounts' provider attribute.
func ProviderAccounts(p string, leaves []string) ([]Account, error) {
	if err := CheckOnboardName("provider", p); err != nil {
		return nil, err
	}
	p = strings.ToLower(p)
	if len(leaves) == 0 {
		leaves = []string{ProviderCustody, ProviderReceivable, ProviderPayable}
	}
	var out []Account
	seen := map[string]bool{}
	for _, l := range leaves {
		if seen[l] {
			return nil, fmt.Errorf("leaf %q listed twice", l)
		}
		seen[l] = true
		a := Account{Provider: p, Liquidity: LiquidityLiquid, AllowNegative: true}
		switch l {
		case ProviderCustody:
			a.Path, a.Type, a.NormalBalance, a.FundClass = "assets:provider:"+p+":custody", AccountAsset, NormalDebit, FundCustomer
		case ProviderReceivable:
			a.Path, a.Type, a.NormalBalance, a.FundClass = "assets:provider:"+p+":receivable", AccountAsset, NormalDebit, FundOwn
		case ProviderPayable:
			a.Path, a.Type, a.NormalBalance, a.FundClass = "liabilities:provider:"+p+":payable", AccountLiability, NormalCredit, FundOwn
		default:
			return nil, fmt.Errorf("leaf %q is not one of custody, receivable, payable", l)
		}
		a.Name = a.Path
		out = append(out, a)
	}
	return out, nil
}

// SameShape reports whether an existing account is what onboarding would
// create (type, normal balance, fund class, liquidity, provider), so a repeat
// call is a no-op and a clash with a differently configured account is not.
func (a Account) SameShape(want Account) bool {
	return a.Type == want.Type && a.NormalBalance == want.NormalBalance && a.FundClass == want.FundClass &&
		a.Liquidity == want.Liquidity && a.Provider == want.Provider
}
