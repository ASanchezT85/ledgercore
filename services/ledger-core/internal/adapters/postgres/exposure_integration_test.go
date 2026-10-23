// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// exposureFixture is a ledger with two providers' customer custody accounts
// (bank_x 600, psp_z 300) and three holders (ana 500, beto 300, carla 100).
type exposureFixture struct {
	fixture
	svc       *app.Service
	bank, psp domain.Account
}

func (f exposureFixture) account(t *testing.T, s *Store, path string, typ domain.AccountType, nb domain.NormalBalance, fc domain.FundClass) domain.Account {
	t.Helper()
	provider, _ := domain.ProviderOf(path, nil)
	a := domain.Account{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: path, Path: path, Provider: provider,
		Type: typ, NormalBalance: nb, FundClass: fc, Status: "active", CreatedAt: time.Now().UTC(),
		AllowNegative: typ == domain.AccountAsset} // a custody that goes negative is what the check exists to catch
	if _, err := s.CreateAccount(context.Background(), a); err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	return a
}

func (f exposureFixture) post(t *testing.T, s *Store, key string, legs ...domain.Posting) {
	t.Helper()
	now := time.Now().UTC()
	tx := domain.Transaction{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, IdempotencyKey: key,
		Status: domain.TransactionPosted, EffectiveAt: now, PostedAt: &now, CreatedAt: now, Postings: legs}
	if _, _, err := s.CreateTransaction(context.Background(), tx); err != nil {
		t.Fatalf("post %s: %v", key, err)
	}
}

func usdLeg(a domain.Account, d domain.Direction, units int64) domain.Posting {
	return domain.Posting{ID: uuid.New(), AccountID: a.ID, Direction: d, Amount: money.Amount{Asset: "USD", Units: units}}
}

func newExposureFixture(t *testing.T, s *Store) exposureFixture {
	t.Helper()
	f := exposureFixture{fixture: newFixture(t, s), svc: app.NewService(s)}
	asset, liab := domain.AccountAsset, domain.AccountLiability
	f.bank = f.account(t, s, "assets:provider:bank_x:custody", asset, domain.NormalDebit, domain.FundCustomer)
	f.psp = f.account(t, s, "assets:provider:psp_z:custody", asset, domain.NormalDebit, domain.FundCustomer)
	holder := func(h string) domain.Account {
		return f.account(t, s, "liabilities:holder:"+h+":available", liab, domain.NormalCredit, domain.FundCustomer)
	}
	ana, beto, carla := holder("ana"), holder("beto"), holder("carla")
	f.post(t, s, "exp-bank", usdLeg(f.bank, domain.DirectionDebit, 600),
		usdLeg(ana, domain.DirectionCredit, 500), usdLeg(carla, domain.DirectionCredit, 100))
	f.post(t, s, "exp-psp", usdLeg(f.psp, domain.DirectionDebit, 300), usdLeg(beto, domain.DirectionCredit, 300))
	return f
}

// ADR-020 §2/§6: the provider level always works; the owner matrix is refused
// until the tenant sets loss_allocation (no default), and pro_rata_pool spreads
// each holder's balance over the providers by custody.
func TestExposureMatrixPoolAndNoDefault(t *testing.T) {
	s, pool := newTestStore(t)
	f := newExposureFixture(t, s)
	ctx := apiContext(t, "req-exposure", "api_key:"+uuid.NewString())

	prov, err := f.svc.ProviderExposure(ctx, f.tenantID, f.ledger.ID, nil)
	if err != nil {
		t.Fatalf("provider exposure: %v", err)
	}
	wantProv := []domain.ProviderExposure{
		{Provider: "bank_x", Asset: "USD", Custody: 600},
		{Provider: "psp_z", Asset: "USD", Custody: 300},
	}
	if !reflect.DeepEqual(prov.Providers, wantProv) || len(prov.Breaks) != 0 || prov.Ledger.LossAllocation != "" {
		t.Fatalf("provider level = %+v, want %+v, no breaks, no rule", prov, wantProv)
	}

	if _, err := f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, nil); !errors.Is(err, domain.ErrLossAllocationNotConfigured) {
		t.Fatalf("matrix with no rule = %v, want ErrLossAllocationNotConfigured", err)
	}
	if _, err := f.svc.SetLossAllocation(ctx, f.tenantID, f.ledger.ID, "lifo"); !errors.Is(err, domain.ErrInvalidLossAllocation) {
		t.Fatalf("set an unknown rule = %v, want ErrInvalidLossAllocation", err)
	}

	l, err := f.svc.SetLossAllocation(ctx, f.tenantID, f.ledger.ID, domain.LossProRataPool)
	if err != nil || l.LossAllocation != domain.LossProRataPool {
		t.Fatalf("set pool = %+v, %v", l, err)
	}
	if _, err := f.svc.SetLossAllocation(ctx, f.tenantID, f.ledger.ID, domain.LossProRataPool); err != nil { // no-op
		t.Fatalf("set pool again: %v", err)
	}
	got, err := f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, nil)
	if err != nil {
		t.Fatalf("matrix: %v", err)
	}
	sh := func(x, z int64) []domain.ProviderShare {
		return []domain.ProviderShare{{Provider: "bank_x", Amount: x}, {Provider: "psp_z", Amount: z}}
	}
	want := []domain.HolderExposure{
		{Holder: "ana", Asset: "USD", Balance: 500, Shares: sh(333, 167)},
		{Holder: "beto", Asset: "USD", Balance: 300, Shares: sh(200, 100)},
		{Holder: "carla", Asset: "USD", Balance: 100, Shares: sh(67, 33)},
	}
	if !reflect.DeepEqual(got.Rows, want) {
		t.Fatalf("matrix = %+v\nwant %+v", got.Rows, want)
	}

	// as_of before any posting: nothing to spread. The rule shown is today's.
	before := time.Now().UTC().Add(-time.Hour)
	if got, err := f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, &before); err != nil || len(got.Rows) != 0 {
		t.Fatalf("matrix as_of before the postings = %+v, %v; want no rows", got.Rows, err)
	}

	// by_provider traces each deposit to the provider it came through.
	if _, err := f.svc.SetLossAllocation(ctx, f.tenantID, f.ledger.ID, domain.LossByProvider); err != nil {
		t.Fatalf("set by_provider: %v", err)
	}
	got, err = f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, nil)
	want = []domain.HolderExposure{
		{Holder: "ana", Asset: "USD", Balance: 500, Shares: []domain.ProviderShare{{Provider: "bank_x", Amount: 500}}},
		{Holder: "beto", Asset: "USD", Balance: 300, Shares: []domain.ProviderShare{{Provider: "psp_z", Amount: 300}}},
		{Holder: "carla", Asset: "USD", Balance: 100, Shares: []domain.ProviderShare{{Provider: "bank_x", Amount: 100}}},
	}
	if err != nil || !reflect.DeepEqual(got.Rows, want) {
		t.Fatalf("by_provider matrix = %+v, %v\nwant %+v", got.Rows, err, want)
	}

	// Two real changes were audited with the previous and the new rule; the repeat left nothing.
	var changes [][2]any
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "ledger.custody_policy.update" {
			changes = append(changes, [2]any{jsonField(t, e.Before, "loss_allocation"), jsonField(t, e.After, "loss_allocation")})
		}
	}
	wantChanges := [][2]any{{nil, "pro_rata_pool"}, {"pro_rata_pool", "by_provider"}}
	if !reflect.DeepEqual(changes, wantChanges) {
		t.Fatalf("audited changes = %+v, want %+v", changes, wantChanges)
	}
}

// Customer money that left the providers is flagged by the provider level: the
// ledger shortfall (the one /coverage reports) and a provider whose customer
// custody went negative.
func TestProviderExposureFlagsUnbackedFunds(t *testing.T) {
	s, _ := newTestStore(t)
	f := newExposureFixture(t, s)

	// 700 of bank_x's 600 custody go to the operator's own cash: bank_x -100.
	own := f.account(t, s, "assets:own:cash", domain.AccountAsset, domain.NormalDebit, domain.FundOwn)
	f.post(t, s, "exp-leak", usdLeg(own, domain.DirectionDebit, 700), usdLeg(f.bank, domain.DirectionCredit, 700))

	rep, err := f.svc.ProviderExposure(context.Background(), f.tenantID, f.ledger.ID, nil)
	if err != nil {
		t.Fatalf("provider exposure: %v", err)
	}
	// Customer assets: bank_x -100 + psp_z 300 = 200 against 900 owed.
	wantBreaks := []domain.BackingBreak{
		{Kind: domain.BreakLedgerShortfall, Asset: "USD", Amount: 700},
		{Kind: domain.BreakNegativeCustody, Provider: "bank_x", Asset: "USD", Amount: 100},
	}
	if !reflect.DeepEqual(rep.Breaks, wantBreaks) {
		t.Fatalf("breaks = %+v, want %+v", rep.Breaks, wantBreaks)
	}
	cov := coverageAt(t, s, f.fixture, nil)
	if len(cov) != 1 || cov[0].Shortfall() != 700 {
		t.Fatalf("/coverage = %+v, want the same 700 shortfall", cov)
	}
}

// The backing sweeper finds ledgers with provider accounts across tenants
// (provider_ledgers()), and publishes one event per break to the outbox of
// the ledger's own tenant. A backed ledger publishes no break; every pass
// publishes one checked event per ledger, healthy or not (6.24).
func TestSweepProviderBackingPublishesBreaks(t *testing.T) {
	s, pool := newTestStore(t)
	backed := newExposureFixture(t, s)
	leaky := newExposureFixture(t, s)
	other := newFixture(t, s) // no provider account: not even listed

	own := leaky.account(t, s, "assets:own:cash", domain.AccountAsset, domain.NormalDebit, domain.FundOwn)
	leaky.post(t, s, "exp-sweep-leak", usdLeg(own, domain.DirectionDebit, 700), usdLeg(leaky.bank, domain.DirectionCredit, 700))

	refs, err := s.ProviderLedgers(context.Background())
	if err != nil {
		t.Fatalf("provider ledgers: %v", err)
	}
	listed := map[uuid.UUID]bool{}
	for _, r := range refs {
		listed[r.ID] = true
	}
	if !listed[backed.ledger.ID] || !listed[leaky.ledger.ID] || listed[other.ledger.ID] {
		t.Fatalf("listed backed=%v leaky=%v other=%v, want true true false", listed[backed.ledger.ID], listed[leaky.ledger.ID], listed[other.ledger.ID])
	}

	if _, err := leaky.svc.SweepProviderBacking(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n := countOutbox(t, pool, backed.tenantID, events.TopicProviderBackingChecked); n != 1 {
		t.Errorf("backed ledger published %d checked events, want 1 (an empty pass)", n)
	}
	if n := countOutbox(t, pool, leaky.tenantID, events.TopicProviderBackingChecked); n != 1 {
		t.Errorf("leaky ledger published %d checked events, want 1", n)
	}
	if n := countOutbox(t, pool, leaky.tenantID, events.TopicProviderBackingBroken); n != 2 {
		t.Errorf("leaky ledger published %d break events, want 2 (shortfall + negative custody)", n)
	}
	if n := countOutbox(t, pool, backed.tenantID, events.TopicProviderBackingBroken); n != 0 {
		t.Errorf("backed ledger published %d break events, want 0", n)
	}
}

// ADR-020 §2 under by_provider, against the database: a deposit staged through
// a movement's transit is traced to its provider, a settlement of psp_z into
// bank_x moves every holder's psp_z portion in one write, and the fee psp_z
// kept out of customer money (E1) is a provider_shortfall at bank_x that the
// sweeper publishes.
func TestByProviderMatrixFollowsMovementsAndSettlements(t *testing.T) {
	s, pool := newTestStore(t)
	f := newExposureFixture(t, s)
	ctx := apiContext(t, "req-by-provider", "api_key:"+uuid.NewString())
	if _, err := f.svc.SetLossAllocation(ctx, f.tenantID, f.ledger.ID, domain.LossByProvider); err != nil {
		t.Fatalf("set by_provider: %v", err)
	}
	dario := f.account(t, s, "liabilities:holder:dario:available", domain.AccountLiability, domain.NormalCredit, domain.FundCustomer)
	fees := f.account(t, s, "expenses:provider_fees", domain.AccountExpense, domain.NormalDebit, domain.FundOwn)
	tr := addTransit(t, s, f.fixture, "liabilities:transit")
	m := mustOpen(t, s, newMovement(f.fixture, "dep-"+uuid.NewString()))
	mustWrite(t, s, leg(f.fixture, "dep-capture", ref(m, domain.StageCapture), f.psp.ID, tr.ID, 200))
	mustWrite(t, s, leg(f.fixture, "dep-complete", ref(m, domain.StageComplete), tr.ID, dario.ID, 200))

	// Settlement: psp_z pays 280 into bank_x and keeps 20.
	f.post(t, s, "settle", usdLeg(f.bank, domain.DirectionDebit, 280), usdLeg(fees, domain.DirectionDebit, 20),
		usdLeg(f.psp, domain.DirectionCredit, 300))

	got, err := f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, nil)
	sh := func(x, z int64) []domain.ProviderShare {
		var out []domain.ProviderShare
		if x != 0 {
			out = append(out, domain.ProviderShare{Provider: "bank_x", Amount: x})
		}
		if z != 0 {
			out = append(out, domain.ProviderShare{Provider: "psp_z", Amount: z})
		}
		return out
	}
	want := []domain.HolderExposure{ // psp_z held beto 300 + dario 200; 300 of 500 moved
		{Holder: "ana", Asset: "USD", Balance: 500, Shares: sh(500, 0)},
		{Holder: "beto", Asset: "USD", Balance: 300, Shares: sh(180, 120)},
		{Holder: "carla", Asset: "USD", Balance: 100, Shares: sh(100, 0)},
		{Holder: "dario", Asset: "USD", Balance: 200, Shares: sh(120, 80)},
	}
	if err != nil || !reflect.DeepEqual(got.Rows, want) {
		t.Fatalf("matrix = %+v, %v\nwant %+v", got.Rows, err, want)
	}

	rep, err := f.svc.ProviderExposure(ctx, f.tenantID, f.ledger.ID, nil)
	wantBreaks := []domain.BackingBreak{
		{Kind: domain.BreakLedgerShortfall, Asset: "USD", Amount: 20},
		{Kind: domain.BreakProviderShortfall, Provider: "bank_x", Asset: "USD", Amount: 20},
	}
	if err != nil || !reflect.DeepEqual(rep.Breaks, wantBreaks) {
		t.Fatalf("breaks = %+v, %v; want %+v", rep.Breaks, err, wantBreaks)
	}
	if _, err := f.svc.SweepProviderBacking(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n := countOutbox(t, pool, f.tenantID, events.TopicProviderBackingBroken); n != 2 {
		t.Errorf("published %d break events, want 2", n)
	}

	// as_of before every posting: nothing traced yet.
	before := time.Now().UTC().Add(-time.Hour)
	if got, err := f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, &before); err != nil || len(got.Rows) != 0 {
		t.Fatalf("matrix as_of an hour ago = %+v, %v; want no rows", got.Rows, err)
	}
}
