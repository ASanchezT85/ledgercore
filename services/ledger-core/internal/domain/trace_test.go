// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"reflect"
	"testing"

	"github.com/google/uuid"
)

// traceBook builds postings for TraceExposure by account path.
type traceBook struct {
	accts    map[uuid.UUID]TraceAccount
	ids      map[string]uuid.UUID
	postings []TracePosting
}

func newTraceBook() *traceBook {
	b := &traceBook{accts: map[uuid.UUID]TraceAccount{}, ids: map[string]uuid.UUID{}}
	for _, p := range []string{"bank_x", "psp_z"} {
		b.add("assets:provider:"+p+":custody", AccountAsset, FundCustomer, false)
		b.add("assets:provider:"+p+":receivable", AccountAsset, FundCustomer, false)
	}
	for _, h := range []string{"ana", "beto", "carla", "dario"} {
		b.add("liabilities:holder:"+h+":available", AccountLiability, FundCustomer, false)
	}
	b.add("liabilities:transit", AccountLiability, FundCustomer, true)
	b.add("revenue:fees", AccountRevenue, FundOwn, false)
	b.add("expenses:provider_fees", AccountExpense, FundOwn, false)
	b.add("assets:fx:conversion", AccountAsset, FundOwn, false)
	b.add("equity:capital", AccountEquity, FundOwn, false)
	return b
}

func (b *traceBook) add(path string, typ AccountType, fc FundClass, transit bool) {
	id := uuid.New()
	b.ids[path] = id
	p, _ := ProviderOf(path, nil)
	cp, _ := ClaimProviderOf(path)
	b.accts[id] = TraceAccount{Path: path, Provider: p, ClaimProvider: cp, Type: typ, FundClass: fc, Transit: transit}
}

type tleg struct {
	path   string
	debit  bool
	amount int64
	asset  string
}

func dr(path string, v int64) tleg { return tleg{path, true, v, "USD"} }
func cr(path string, v int64) tleg { return tleg{path, false, v, "USD"} }

// tx appends one transaction, tagged with movement m (uuid.Nil = untagged).
func (b *traceBook) tx(m uuid.UUID, legs ...tleg) {
	id := uuid.New()
	for _, l := range legs {
		acct, ok := b.ids[l.path]
		if !ok {
			panic("unknown account " + l.path)
		}
		b.postings = append(b.postings, TracePosting{Tx: id, Movement: m, Account: acct, Asset: l.asset, Debit: l.debit, Amount: l.amount})
	}
}

func (b *traceBook) rows() []HolderExposure { return TraceExposure(b.accts, b.postings) }

const (
	bankX = "assets:provider:bank_x:custody"
	pspZ  = "assets:provider:psp_z:custody"
	recvZ = "assets:provider:psp_z:receivable"
	anaW  = "liabilities:holder:ana:available"
	betoW = "liabilities:holder:beto:available"
	carW  = "liabilities:holder:carla:available"
	darW  = "liabilities:holder:dario:available"
	trn   = "liabilities:transit"
)

func shares(pairs ...any) []ProviderShare {
	var out []ProviderShare
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, ProviderShare{Provider: pairs[i].(string), Amount: int64(pairs[i+1].(int))})
	}
	return out
}

func row(h string, bal int64, unplacedAmt int64, s []ProviderShare) HolderExposure {
	return HolderExposure{Holder: h, Asset: "USD", Balance: bal, Shares: s, Unplaced: unplacedAmt}
}

func check(t *testing.T, got, want []HolderExposure) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matrix =\n%+v\nwant\n%+v", got, want)
	}
}

// Deposits: one untagged, one staged through the movement's transit
// (authorize to receivable, capture to custody, complete to the wallet). The
// staged one is P's even though its complete stage names no provider.
func TestTraceDepositsAndP2P(t *testing.T) {
	b := newTraceBook()
	b.tx(uuid.Nil, dr(bankX, 500), cr(anaW, 500))
	m := uuid.New()
	b.tx(m, dr(recvZ, 300), cr(trn, 300))  // authorize
	b.tx(m, dr(pspZ, 300), cr(recvZ, 300)) // capture
	check(t, b.rows(), []HolderExposure{   // in transit: still customer money, at Z
		row("", 300, 0, shares("psp_z", 300)),
		row("ana", 500, 0, shares("bank_x", 500)),
	})
	b.tx(m, dr(trn, 300), cr(betoW, 300)) // complete
	check(t, b.rows(), []HolderExposure{
		row("ana", 500, 0, shares("bank_x", 500)),
		row("beto", 300, 0, shares("psp_z", 300)),
	})

	// Beto pays Carla 150: his portions move, pro rata (all Z), and a fee of 30
	// from Ana shrinks hers.
	b.tx(uuid.Nil, dr(betoW, 150), cr(carW, 150))
	b.tx(uuid.Nil, dr(anaW, 30), cr("revenue:fees", 30))
	check(t, b.rows(), []HolderExposure{
		row("ana", 470, 0, shares("bank_x", 470)),
		row("beto", 150, 0, shares("psp_z", 150)),
		row("carla", 150, 0, shares("psp_z", 150)),
	})
}

// A payout through P takes from the holder's portion at P first, then pro rata
// from the rest; the capture into transit already knows P from the movement's
// later complete stage.
func TestTracePayoutTakesFromItsProviderFirst(t *testing.T) {
	b := newTraceBook()
	b.tx(uuid.Nil, dr(bankX, 100), cr(anaW, 100))
	b.tx(uuid.Nil, dr(pspZ, 100), cr(anaW, 100))
	m := uuid.New()
	b.tx(m, dr(anaW, 150), cr(trn, 150))                                          // capture
	b.tx(m, dr(trn, 150), cr(pspZ, 145), cr("revenue:fees", 5))                   // complete: 145 out through Z, fee 5
	check(t, b.rows(), []HolderExposure{row("ana", 50, 0, shares("bank_x", 50))}) // Z's 100 first, then 50 of X
	if br := TracedBreaks(b.rows(), []ProviderExposure{{Provider: "bank_x", Asset: "USD", Custody: 100}, {Provider: "psp_z", Asset: "USD", Custody: -45}}); len(br) != 0 {
		t.Fatalf("breaks = %+v, want none (Z's own negative custody is the provider-level check's)", br)
	}
}

// ADR-020 data point 1 and roadmap E1/E2: a settlement of PSP Z into Bank X is
// one treasury write, every holder's Z portion follows it pro rata (no
// owner-by-owner reassignment, nothing to misassign), and Z's fee paid out of
// customer money shows as a shortfall at X, the provider that received less
// than the holders' portions that moved.
func TestTraceSettlementMovesEveryHolderAndFlagsTheFee(t *testing.T) {
	b := newTraceBook()
	b.tx(uuid.Nil, dr(bankX, 97), cr(anaW, 97))
	b.tx(uuid.Nil, dr(pspZ, 650), cr(anaW, 150), cr(betoW, 300), cr(carW, 200))
	// Settlement: Z pays 532 into X and keeps a fee of 18 (the operator's cost).
	b.tx(uuid.Nil, dr(bankX, 532), dr("expenses:provider_fees", 18), cr(pspZ, 550))
	rows := b.rows()
	check(t, rows, []HolderExposure{
		row("ana", 247, 0, shares("bank_x", 224, "psp_z", 23)),
		row("beto", 300, 0, shares("bank_x", 254, "psp_z", 46)),
		row("carla", 200, 0, shares("bank_x", 169, "psp_z", 31)),
	})
	prov := []ProviderExposure{{Provider: "bank_x", Asset: "USD", Custody: 629}, {Provider: "psp_z", Asset: "USD", Custody: 100}}
	want := []BackingBreak{{Kind: BreakProviderShortfall, Provider: "bank_x", Asset: "USD", Amount: 18}}
	if got := TracedBreaks(rows, prov); !reflect.DeepEqual(got, want) {
		t.Fatalf("breaks = %+v, want %+v", got, want)
	}
	// The operator tops X up with its own money: backed again.
	b.tx(uuid.Nil, dr(bankX, 18), cr("equity:capital", 18))
	prov[0].Custody += 18
	if got := TracedBreaks(b.rows(), prov); len(got) != 0 {
		t.Fatalf("breaks after the top-up = %+v, want none", got)
	}
	// A fee paid straight from Z's custody (E1): nothing moves, Z is short by it.
	b.tx(uuid.Nil, dr("expenses:provider_fees", 2), cr(pspZ, 2))
	prov[1].Custody -= 2
	want = []BackingBreak{{Kind: BreakProviderShortfall, Provider: "psp_z", Asset: "USD", Amount: 2}}
	if got := TracedBreaks(b.rows(), prov); !reflect.DeepEqual(got, want) {
		t.Fatalf("breaks after a fee from custody = %+v, want %+v", got, want)
	}
}

// ADR-020 §5: a conversion's bought currency is unplaced until treasury
// executes it into a custody; then it is that custody's.
func TestTraceConversionIsUnplacedUntilExecuted(t *testing.T) {
	b := newTraceBook()
	b.tx(uuid.Nil, dr(bankX, 1000), cr(anaW, 1000))
	b.tx(uuid.Nil, dr(anaW, 1000), cr("assets:fx:conversion", 1000), // sells 1000 USD…
		tleg{"assets:fx:conversion", true, 54, "EUR"}, tleg{anaW, false, 54, "EUR"}) // …for 54 EUR
	eur := func(r []HolderExposure) []HolderExposure {
		var out []HolderExposure
		for _, x := range r {
			if x.Asset == "EUR" {
				out = append(out, x)
			}
		}
		return out
	}
	want := []HolderExposure{{Holder: "ana", Asset: "EUR", Balance: 54, Unplaced: 54}}
	if got := eur(b.rows()); !reflect.DeepEqual(got, want) {
		t.Fatalf("before execution = %+v, want %+v", got, want)
	}
	b.tx(uuid.Nil, tleg{bankX, true, 54, "EUR"}, tleg{"assets:fx:conversion", false, 54, "EUR"})
	want = []HolderExposure{{Holder: "ana", Asset: "EUR", Balance: 54, Shares: shares("bank_x", 54)}}
	if got := eur(b.rows()); !reflect.DeepEqual(got, want) {
		t.Fatalf("after execution = %+v, want %+v", got, want)
	}
}

// Two movements on one transit account keep their own portions.
func TestTraceTransitIsPerMovement(t *testing.T) {
	b := newTraceBook()
	m1, m2 := uuid.New(), uuid.New()
	b.tx(m1, dr(bankX, 100), cr(trn, 100))
	b.tx(m2, dr(pspZ, 100), cr(trn, 100))
	b.tx(m2, dr(trn, 100), cr(darW, 100))
	b.tx(m1, dr(trn, 100), cr(anaW, 100))
	check(t, b.rows(), []HolderExposure{
		row("ana", 100, 0, shares("bank_x", 100)),
		row("dario", 100, 0, shares("psp_z", 100)),
	})
}

// Roadmap 6.26, sim_provider_failure: once PSP Z is frozen under by_provider,
// Carla's Z portion sits in provider_claim:psp_z and what she spends after
// comes from her other portions, so Dario receives no Z money after the
// failure. TracedClaims is what the freeze moves.
func TestTraceClaimKeepsTheFrozenProvidersPortion(t *testing.T) {
	b := newTraceBook()
	b.add("liabilities:holder:carla:provider_claim:psp_z", AccountLiability, FundCustomer, false)
	b.tx(uuid.Nil, dr(bankX, 100), cr(carW, 100))
	b.tx(uuid.Nil, dr(pspZ, 300), cr(carW, 300))
	claims := TracedClaims(b.accts, b.postings, "psp_z")
	if want := []HolderClaim{{Holder: "carla", Asset: "USD", Amount: 300}}; !reflect.DeepEqual(claims, want) {
		t.Fatalf("claims = %+v, want %+v", claims, want)
	}
	b.tx(uuid.Nil, dr(carW, 300), cr("liabilities:holder:carla:provider_claim:psp_z", 300)) // the freeze
	if claims := TracedClaims(b.accts, b.postings, "psp_z"); len(claims) != 0 {
		t.Fatalf("claims after the move = %+v, want none (a second freeze moves nothing)", claims)
	}
	b.tx(uuid.Nil, dr(carW, 100), cr(darW, 100)) // Carla pays Dario after the failure
	check(t, b.rows(), []HolderExposure{
		row("carla", 300, 0, shares("psp_z", 300)), // her claim, nothing else left
		row("dario", 100, 0, shares("bank_x", 100)),
	})
}
