// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
)

// ---- Customer funds across providers (ADR-020) ---------------------------------

// LossAllocation says how a provider's loss is shared among the holders. It is
// the tenant's configuration with NO default (ADR-020 §6): which rule applies
// is a legal question, so a ledger that never set it has only the provider-level
// view.
type LossAllocation string

// Loss allocation rules.
const (
	// LossProRataPool shares a loss over every holder's balance (safeguarded
	// funds are one pool). Needs only balances.
	LossProRataPool LossAllocation = "pro_rata_pool"
	// LossByProvider charges a loss to the holders whose money sat at the
	// provider. Needs the traced movements of ADR-019.
	LossByProvider LossAllocation = "by_provider"
)

// Valid reports whether l is one of the two rules.
func (l LossAllocation) Valid() bool { return l == LossProRataPool || l == LossByProvider }

// Errors of the exposure views.
var (
	// ErrLossAllocationNotConfigured: the owner matrix needs the ledger's
	// loss_allocation and none was ever set. Maps to 409.
	ErrLossAllocationNotConfigured = errors.New("domain: loss_allocation is not configured for this ledger")
	// ErrNotAvailableYet: the rule is accepted but the data it needs (the traced
	// movements of ADR-019, step 2) is not there yet. Maps to 501.
	ErrNotAvailableYet = errors.New("domain: not available yet")
)

// HolderOf extracts the holder of a customer liability: metadata.holder wins,
// otherwise the path segment after "holder" (liabilities:holder:<h>:available).
// The bool reports whether the account names one.
func HolderOf(path string, metadata map[string]string) (string, bool) {
	if h := strings.TrimSpace(metadata["holder"]); h != "" {
		return h, true
	}
	segs := strings.FieldsFunc(path, func(r rune) bool { return r == ':' || r == '/' })
	for i := 0; i+1 < len(segs); i++ {
		if strings.EqualFold(segs[i], "holder") && segs[i+1] != "" {
			return segs[i+1], true
		}
	}
	return "", false
}

// ExposureAccount is one account/asset with its posted sums, the input of
// ComputeExposure. fund_class and liquidity are the ones in force for the
// report (see Coverage's as_of).
type ExposureAccount struct {
	Path          string
	Metadata      map[string]string
	Type          AccountType
	FundClass     FundClass
	Liquidity     Liquidity
	Asset         string
	PostedDebits  int64
	PostedCredits int64
}

// CoverageOf folds accounts into the coverage rows, by the same rules as the
// SQL behind GET /coverage (see CoverageRow): customer-class accounts only,
// liquid assets back, claims apart, and a liability in the red is a receivable
// that never lowers what is owed.
func CoverageOf(accts []ExposureAccount) []CoverageRow {
	rows := map[string]*CoverageRow{}
	for _, a := range accts {
		if a.FundClass != FundCustomer {
			continue
		}
		r := rows[a.Asset]
		if r == nil {
			r = &CoverageRow{Asset: a.Asset}
			rows[a.Asset] = r
		}
		switch a.Type {
		case AccountAsset:
			if a.Liquidity == LiquidityClaim {
				r.Claims += a.PostedDebits - a.PostedCredits
			} else {
				r.Assets += a.PostedDebits - a.PostedCredits
			}
		case AccountLiability:
			if a.PostedCredits > a.PostedDebits {
				r.Liabilities += a.PostedCredits - a.PostedDebits
			} else if a.PostedDebits > a.PostedCredits {
				r.Receivables += a.PostedDebits - a.PostedCredits
				r.NegativeAccounts++
			}
		}
	}
	out := make([]CoverageRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Asset < out[j].Asset })
	return out
}

// ProviderExposure is what one provider holds in one asset.
//
// Custody is the posted balance of its liquid customer-class asset accounts:
// the customer money physically there. Claims is the customer-class assets
// marked claim (never backing, see Liquidity). Own is the operator's own money
// at the provider (own-class assets, receivables included). Payable is what
// the operator owes the provider (liability accounts).
type ProviderExposure struct {
	Provider string
	Asset    string
	Custody  int64
	Claims   int64
	Own      int64
	Payable  int64
}

// Backing-break kinds.
const (
	// BreakLedgerShortfall: the ledger's customer assets do not reach its
	// customer liabilities in an asset (the /coverage shortfall).
	BreakLedgerShortfall = "ledger_shortfall"
	// BreakNegativeCustody: a provider's customer custody is below zero; a
	// provider cannot hold negative money.
	BreakNegativeCustody = "negative_custody"
)

// BackingBreak is one way the customer funds are not backed. Provider is empty
// for a ledger-level break; Amount is what is missing, as a positive number.
type BackingBreak struct {
	Kind     string
	Provider string
	Asset    string
	Amount   int64
}

// ProviderExposures folds the accounts that name a provider (ProviderOf) into
// one row per (provider, asset), ordered by provider then asset. Accounts of
// other types than asset and liability are ignored.
func ProviderExposures(accts []ExposureAccount) []ProviderExposure {
	type key struct{ provider, asset string }
	rows := map[key]*ProviderExposure{}
	for _, a := range accts {
		p, ok := ProviderOf(a.Path, a.Metadata)
		if !ok {
			continue
		}
		r := rows[key{p, a.Asset}]
		if r == nil {
			r = &ProviderExposure{Provider: p, Asset: a.Asset}
			rows[key{p, a.Asset}] = r
		}
		switch {
		case a.Type == AccountAsset && a.FundClass == FundCustomer && a.Liquidity == LiquidityClaim:
			r.Claims += a.PostedDebits - a.PostedCredits
		case a.Type == AccountAsset && a.FundClass == FundCustomer:
			r.Custody += a.PostedDebits - a.PostedCredits
		case a.Type == AccountAsset:
			r.Own += a.PostedDebits - a.PostedCredits
		case a.Type == AccountLiability:
			r.Payable += a.PostedCredits - a.PostedDebits
		}
	}
	out := make([]ProviderExposure, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Asset < out[j].Asset
	})
	return out
}

// BackingBreaks lists what is wrong with the backing of customer funds: the
// ledger-level shortfall of every asset (cov, the /coverage rows) and any
// provider whose customer custody is negative. Under pro_rata_pool that is the
// whole check, since per-provider backing has no owner meaning in a pool.
func BackingBreaks(prov []ProviderExposure, cov []CoverageRow) []BackingBreak {
	var out []BackingBreak
	for _, c := range cov {
		if s := c.Shortfall(); s > 0 {
			out = append(out, BackingBreak{Kind: BreakLedgerShortfall, Asset: c.Asset, Amount: s})
		}
	}
	for _, p := range prov {
		if p.Custody < 0 {
			out = append(out, BackingBreak{Kind: BreakNegativeCustody, Provider: p.Provider, Asset: p.Asset, Amount: -p.Custody})
		}
	}
	return out
}

// ProviderShare is the part of a holder's balance that sits at a provider.
type ProviderShare struct {
	Provider string
	Amount   int64
}

// HolderExposure is one holder's balance in one asset spread over the
// providers. Holder is empty for customer liabilities that name no holder.
// Unplaced is the part no provider custody backs: all of it when the ledger
// has no positive customer custody in the asset.
type HolderExposure struct {
	Holder   string
	Asset    string
	Balance  int64
	Shares   []ProviderShare
	Unplaced int64
}

// PoolMatrix is the provider × holder matrix under pro_rata_pool (ADR-020 §2):
// holder h's exposure to provider P = balance(h) × custody(P) / Σ customer
// custody, per asset. A holder's balance is the sum of its customer liability
// accounts with a positive balance; one in the red never lowers it (the same
// rule as /coverage). Accounts that name a provider are the provider's, not a
// holder's. Only positive custody weighs: a negative one is reported by
// BackingBreaks, not used to inflate the others. The shares of a holder add up
// to its balance exactly (largest remainder, ties to the provider name).
func PoolMatrix(accts []ExposureAccount, prov []ProviderExposure) []HolderExposure {
	type hk struct{ holder, asset string }
	balances := map[hk]int64{}
	for _, a := range accts {
		if a.Type != AccountLiability || a.FundClass != FundCustomer {
			continue
		}
		if _, isProvider := ProviderOf(a.Path, a.Metadata); isProvider {
			continue
		}
		if net := a.PostedCredits - a.PostedDebits; net > 0 {
			h, _ := HolderOf(a.Path, a.Metadata)
			balances[hk{h, a.Asset}] += net
		}
	}
	weights := map[string][]ProviderShare{} // asset -> positive custodies, by provider
	totals := map[string]int64{}
	for _, p := range prov {
		if p.Custody > 0 {
			weights[p.Asset] = append(weights[p.Asset], ProviderShare{p.Provider, p.Custody})
			totals[p.Asset] += p.Custody
		}
	}
	out := make([]HolderExposure, 0, len(balances))
	for k, bal := range balances {
		row := HolderExposure{Holder: k.holder, Asset: k.asset, Balance: bal}
		if totals[k.asset] == 0 {
			row.Unplaced = bal
		} else {
			row.Shares = apportion(bal, weights[k.asset], totals[k.asset])
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Asset != out[j].Asset {
			return out[i].Asset < out[j].Asset
		}
		return out[i].Holder < out[j].Holder
	})
	return out
}

// apportion splits amount over weights (already ordered by provider) in
// proportion to them, so the parts add up to amount. 128-bit math: amount ×
// weight can pass int64.
func apportion(amount int64, weights []ProviderShare, total int64) []ProviderShare {
	out := make([]ProviderShare, len(weights))
	type rem struct {
		idx int
		r   *big.Int
	}
	rems := make([]rem, len(weights))
	var given int64
	bt := big.NewInt(total)
	for i, w := range weights {
		num := new(big.Int).Mul(big.NewInt(amount), big.NewInt(w.Amount))
		q, r := new(big.Int).QuoRem(num, bt, new(big.Int))
		out[i] = ProviderShare{Provider: w.Provider, Amount: q.Int64()}
		rems[i] = rem{i, r}
		given += out[i].Amount
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].r.Cmp(rems[b].r) > 0 })
	for left, i := amount-given, 0; left > 0; left, i = left-1, i+1 {
		out[rems[i].idx].Amount++
	}
	return out
}

// CheckLossAllocation validates a requested rule.
func CheckLossAllocation(l LossAllocation) error {
	if !l.Valid() {
		return fmt.Errorf("%w: loss_allocation must be %s or %s", ErrInvalidLossAllocation, LossProRataPool, LossByProvider)
	}
	return nil
}

// ErrInvalidLossAllocation: the rule is neither pro_rata_pool nor by_provider.
var ErrInvalidLossAllocation = errors.New("domain: invalid loss_allocation")
