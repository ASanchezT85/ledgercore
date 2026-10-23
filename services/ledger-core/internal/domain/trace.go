// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"sort"
	"strings"

	"github.com/google/uuid"
)

// ---- by_provider: the fold over movements (ADR-020 §2) -------------------------

// TraceAccount is what the by_provider fold needs to know about an account.
type TraceAccount struct {
	Path          string
	Metadata      map[string]string
	Provider      string // accounts.provider
	ClaimProvider string // accounts.claim_provider
	Type          AccountType
	FundClass     FundClass
	Transit       bool
}

// TracePosting is one posting of a posted (or later reversed) transaction.
// The fold reads them in commit order (journal_number). Movement is uuid.Nil
// for an untagged transaction.
type TracePosting struct {
	Tx       uuid.UUID
	Movement uuid.UUID
	Account  uuid.UUID
	Asset    string
	Debit    bool
	Amount   int64
}

// BreakProviderShortfall: under by_provider, the holders' traced portion at a
// provider is more than the customer money the provider holds.
const BreakProviderShortfall = "provider_shortfall"

// unplaced is the portion key of money no provider custody backs yet.
const unplaced = ""

// transitBucket prefixes the bucket of one movement's transit: each movement
// carries its own portions, so two movements on one transit account never mix.
// A bucket name is the holder up to the first NUL; a transit has none.
const transitBucket = "\x00transit:"

// claimBucket follows the holder in the bucket of its provider_claim:<P>
// accounts (6.26): they hold only P's portion, apart from the wallet.
const claimBucket = "\x00claim:"

// ProviderClaimPath is the account that holds holder h's claim on provider p
// once p is frozen under by_provider (ADR-020 §4): a customer liability in the
// holder's subtree.
func ProviderClaimPath(holder, provider string) string {
	return "liabilities:holder:" + holder + ":provider_claim:" + provider
}

// ClaimProviderOf infers p from a path with a provider_claim:<p> segment: the
// default for accounts.claim_provider, like ProviderOf (6.6).
func ClaimProviderOf(path string) (string, bool) {
	segs := strings.FieldsFunc(path, func(r rune) bool { return r == ':' || r == '/' })
	for i := 0; i+1 < len(segs); i++ {
		if strings.EqualFold(segs[i], "provider_claim") && segs[i+1] != "" {
			return strings.ToLower(segs[i+1]), true
		}
	}
	return "", false
}

func holderOfBucket(b string) string {
	if i := strings.IndexByte(b, 0); i >= 0 {
		return b[:i]
	}
	return b
}

type traceRole struct {
	provider string // set for a customer-class asset of a provider
	bucket   string // set (or holderless) for a customer-class liability
	isBucket bool
}

func roleOf(a TraceAccount, movement uuid.UUID) traceRole {
	if a.FundClass != FundCustomer {
		return traceRole{}
	}
	p, isProvider := a.Provider, a.Provider != ""
	switch {
	case a.Type == AccountAsset && isProvider:
		return traceRole{provider: p}
	case a.Type == AccountLiability && !isProvider && a.Transit:
		return traceRole{bucket: transitBucket + movement.String(), isBucket: true}
	case a.Type == AccountLiability && !isProvider:
		h, _ := HolderOf(a.Path, a.Metadata)
		if p := a.ClaimProvider; p != "" {
			return traceRole{bucket: h + claimBucket + p, isBucket: true}
		}
		return traceRole{bucket: h, isBucket: true}
	}
	return traceRole{}
}

// TraceExposure is the provider × holder matrix under by_provider (ADR-020
// §2): a fold over the ledger's postings in commit order that keeps, per asset,
// a portion per (holder, provider). Customer liabilities are the holders'
// buckets (one per holder; one per movement for a transit account; one for
// customer liabilities that name no holder); customer-class assets that name a
// provider are where money is.
//
// The provider context of a write is its movement's (all the movement's
// transactions in the fold) or, untagged, its own: the net change of each
// provider's customer assets. Per transaction and asset:
//
//   - a bucket debited gives up x from its portion at the context's outflow
//     providers first, then pro rata from its other portions (unplaced
//     included); past what it has, its unplaced goes negative;
//   - what the debited buckets gave up is credited to the credited buckets
//     first, pro rata (P2P, a stage into or out of transit); the rest of a
//     credit comes from the context's inflow providers, or is unplaced when
//     there is none (a conversion's bought currency, ADR-020 §5);
//   - what was given up and not credited left the holders (a fee, a payout);
//   - a transaction whose context touches no bucket is treasury: what leaves
//     P for Q moves every bucket's portion at P to Q pro rata, in one step,
//     capped by what the buckets have at P. Money out of P with nothing in
//     (a cost paid from custody) moves nothing, so the shortfall shows. Money
//     into Q beyond what moved places unplaced portions at Q.
//
// A holder's provider_claim:<P> accounts (6.26) are a bucket of their own, and
// a transaction that credits one takes the debits from P first: the claim
// carries exactly the holder's portion at P.
//
// Rows are by holder and asset (claims included); transit and holderless
// buckets add up in the row with an empty holder. A row's Balance is the sum of its portions, so it
// matches the bucket's net balance; a bucket at zero everywhere has no row.
// ponytail: the fold runs from the start of the ledger on every read; start it
// from 6.33's monthly snapshot when it gets slow.
func TraceExposure(accts map[uuid.UUID]TraceAccount, postings []TracePosting) []HolderExposure {
	return traceFold(accts, postings).rows()
}

// HolderClaim is the part of a holder's wallet traced to a provider.
type HolderClaim struct {
	Holder string
	Asset  string
	Amount int64
}

// TracedClaims is each named holder's portion at provider p still in its
// wallet (claim, transit and holderless buckets left out), by holder then
// asset: what a by_provider freeze of p moves to provider_claim:<p>.
func TracedClaims(accts map[uuid.UUID]TraceAccount, postings []TracePosting, p string) []HolderClaim {
	var out []HolderClaim
	for asset, buckets := range traceFold(accts, postings).portions {
		for b, port := range buckets {
			if b != "" && holderOfBucket(b) == b && port[p] > 0 {
				out = append(out, HolderClaim{Holder: b, Asset: asset, Amount: port[p]})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Holder != out[j].Holder {
			return out[i].Holder < out[j].Holder
		}
		return out[i].Asset < out[j].Asset
	})
	return out
}

func traceFold(accts map[uuid.UUID]TraceAccount, postings []TracePosting) *fold {
	ctxKey := func(p TracePosting) uuid.UUID {
		if p.Movement != uuid.Nil {
			return p.Movement
		}
		return p.Tx
	}
	type ck struct {
		ctx   uuid.UUID
		asset string
	}
	flows := map[ck]map[string]int64{}
	touchesBucket := map[uuid.UUID]bool{}
	for _, p := range postings {
		r := roleOf(accts[p.Account], p.Movement)
		k := ck{ctxKey(p), p.Asset}
		if r.isBucket {
			touchesBucket[k.ctx] = true
		}
		if r.provider != "" {
			if flows[k] == nil {
				flows[k] = map[string]int64{}
			}
			flows[k][r.provider] += signed(p, true)
		}
	}

	f := fold{portions: map[string]map[string]map[string]int64{}}
	for i := 0; i < len(postings); {
		j := i
		for j < len(postings) && postings[j].Tx == postings[i].Tx {
			j++
		}
		tx := postings[i:j]
		buckets := map[string]map[string]int64{} // asset -> bucket -> delta
		provs := map[string]map[string]int64{}   // asset -> provider -> delta
		for _, p := range tx {
			r := roleOf(accts[p.Account], p.Movement)
			switch {
			case r.isBucket:
				addTo(buckets, p.Asset, r.bucket, signed(p, false))
			case r.provider != "":
				addTo(provs, p.Asset, r.provider, signed(p, true))
			}
		}
		key := ctxKey(tx[0])
		if !touchesBucket[key] {
			for _, asset := range sortedKeys(provs) {
				f.treasury(asset, provs[asset])
			}
		}
		for _, asset := range sortedKeys(buckets) {
			f.holders(asset, buckets[asset], flows[ck{key, asset}])
		}
		i = j
	}
	return &f
}

// TracedBreaks is the per-holder backing check under by_provider: the holders'
// traced portions at P (every bucket, transit included) above P's customer
// assets (custody plus claims: under by_provider a claim on P is still the
// holders' money at P) is a provider_shortfall.
func TracedBreaks(rows []HolderExposure, prov []ProviderExposure) []BackingBreak {
	type pk struct{ provider, asset string }
	traced := map[pk]int64{}
	for _, r := range rows {
		for _, s := range r.Shares {
			traced[pk{s.Provider, r.Asset}] += s.Amount
		}
	}
	held := map[pk]int64{}
	for _, p := range prov {
		held[pk{p.Provider, p.Asset}] = p.Custody + p.Claims
	}
	var out []BackingBreak
	for k, t := range traced {
		if gap := t - held[k]; gap > 0 {
			out = append(out, BackingBreak{Kind: BreakProviderShortfall, Provider: k.provider, Asset: k.asset, Amount: gap})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Asset < out[j].Asset
	})
	return out
}

// signed is a posting's effect on an asset account (debit +) or on a
// liability (credit +).
func signed(p TracePosting, debitNormal bool) int64 {
	if p.Debit == debitNormal {
		return p.Amount
	}
	return -p.Amount
}

func addTo(m map[string]map[string]int64, a, b string, v int64) {
	if m[a] == nil {
		m[a] = map[string]int64{}
	}
	m[a][b] += v
}

// positives returns the positive entries of m as ordered weights and their total.
func positives(m map[string]int64, only func(string) bool) ([]ProviderShare, int64) {
	var w []ProviderShare
	var total int64
	for _, k := range sortedKeys(m) {
		if v := m[k]; v > 0 && (only == nil || only(k)) {
			w = append(w, ProviderShare{Provider: k, Amount: v})
			total += v
		}
	}
	return w, total
}

// split apportions amount over the positive weights of m; nothing when m has none.
func split(amount int64, m map[string]int64, only func(string) bool) []ProviderShare {
	w, total := positives(m, only)
	if amount <= 0 || total == 0 {
		return nil
	}
	return apportion(amount, w, total)
}

type fold struct {
	portions map[string]map[string]map[string]int64 // asset -> bucket -> provider -> amount
}

func (f *fold) bucket(asset, b string) map[string]int64 {
	if f.portions[asset] == nil {
		f.portions[asset] = map[string]map[string]int64{}
	}
	if f.portions[asset][b] == nil {
		f.portions[asset][b] = map[string]int64{}
	}
	return f.portions[asset][b]
}

// holders applies one transaction's changes to the buckets of one asset.
func (f *fold) holders(asset string, deltas, flow map[string]int64) {
	outs := map[string]int64{}
	ins := map[string]int64{}
	for p, v := range flow {
		if v < 0 {
			outs[p] = -v
		} else if v > 0 {
			ins[p] = v
		}
	}
	for b, d := range deltas {
		if i := strings.Index(b, claimBucket); i >= 0 && d > 0 {
			outs[b[i+len(claimBucket):]] = d
		}
	}
	pool := map[string]int64{}
	credits := map[string]int64{}
	for _, b := range sortedKeys(deltas) {
		d := deltas[b]
		if d > 0 {
			credits[b] = d
			continue
		}
		x := -d
		port := f.bucket(asset, b)
		take := func(amount int64, only func(string) bool) int64 {
			var got int64
			for _, s := range split(amount, port, only) {
				port[s.Provider] -= s.Amount
				pool[s.Provider] += s.Amount
				got += s.Amount
			}
			return got
		}
		isOut := func(p string) bool { _, ok := outs[p]; return ok }
		_, atOuts := positives(port, isOut)
		x -= take(min(x, atOuts), isOut)
		_, rest := positives(port, nil)
		x -= take(min(x, rest), nil)
		if x > 0 { // overdrawn past every portion
			port[unplaced] -= x
			pool[unplaced] += x
		}
	}
	_, pooled := positives(pool, nil)
	var credited int64
	for _, v := range credits {
		credited += v
	}
	fromPool := map[string]int64{}
	for _, s := range split(min(pooled, credited), credits, nil) {
		fromPool[s.Provider] = s.Amount
	}
	for _, b := range sortedKeys(credits) {
		port := f.bucket(asset, b)
		for _, s := range split(fromPool[b], pool, nil) {
			port[s.Provider] += s.Amount
			pool[s.Provider] -= s.Amount
		}
		rest := credits[b] - fromPool[b]
		if parts := split(rest, ins, nil); parts != nil {
			for _, s := range parts {
				port[s.Provider] += s.Amount
			}
		} else if rest > 0 {
			port[unplaced] += rest
		}
	}
}

// treasury moves the buckets' portions between providers for a transaction
// that touches no bucket (a settlement, a rebalance, treasury executing a
// conversion).
func (f *fold) treasury(asset string, flow map[string]int64) {
	ins := map[string]int64{}
	var inTotal int64
	for p, v := range flow {
		if v > 0 {
			ins[p] = v
			inTotal += v
		}
	}
	if inTotal == 0 {
		return
	}
	buckets := f.portions[asset]
	moveFrom := func(from string, amount int64) int64 {
		at := map[string]int64{}
		for b, port := range buckets {
			at[b] = port[from]
		}
		var moved int64
		for _, s := range split(amount, at, nil) {
			port := buckets[s.Provider]
			port[from] -= s.Amount
			for _, d := range split(s.Amount, ins, nil) {
				port[d.Provider] += d.Amount
			}
			moved += s.Amount
		}
		return moved
	}
	var moved int64
	for _, p := range sortedKeys(flow) {
		if out := -flow[p]; out > 0 {
			var held int64
			for _, port := range buckets {
				if port[p] > 0 {
					held += port[p]
				}
			}
			moved += moveFrom(p, min(out, held))
		}
	}
	if left := inTotal - moved; left > 0 {
		var loose int64
		for _, port := range buckets {
			if port[unplaced] > 0 {
				loose += port[unplaced]
			}
		}
		moveFrom(unplaced, min(left, loose))
	}
}

func (f *fold) rows() []HolderExposure {
	type hk struct{ holder, asset string }
	sums := map[hk]map[string]int64{}
	for asset, buckets := range f.portions {
		for b, port := range buckets {
			k := hk{holderOfBucket(b), asset}
			if sums[k] == nil {
				sums[k] = map[string]int64{}
			}
			for p, v := range port {
				sums[k][p] += v
			}
		}
	}
	var out []HolderExposure
	for k, port := range sums {
		row := HolderExposure{Holder: k.holder, Asset: k.asset, Unplaced: port[unplaced]}
		for _, p := range sortedKeys(port) {
			row.Balance += port[p]
			if p != unplaced && port[p] != 0 {
				row.Shares = append(row.Shares, ProviderShare{Provider: p, Amount: port[p]})
			}
		}
		if row.Shares == nil && row.Unplaced == 0 {
			continue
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
