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
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// dormantFixture: bank_x and psp_z custody; carla (available + incoming) has
// 100 at X and 200 + 50 at Z; ana has 500 at X. Loss allocation by_provider, so
// the per-provider portions are traced.
type dormantFixture struct {
	claimFixture
	root, avail, incoming domain.Account
}

func newDormantFixture(t *testing.T, s *Store) dormantFixture {
	t.Helper()
	f := dormantFixture{claimFixture: claimFixture{exposureFixture: exposureFixture{fixture: newFixture(t, s), svc: app.NewService(s)}}}
	asset := domain.AccountAsset
	f.bank = f.account(t, s, "assets:provider:bank_x:custody", asset, domain.NormalDebit, domain.FundCustomer)
	f.psp = f.account(t, s, "assets:provider:psp_z:custody", asset, domain.NormalDebit, domain.FundCustomer)
	got, err := f.svc.OnboardHolder(context.Background(), f.tenantID, f.ledger.ID, "carla", []string{domain.HolderAvailable, domain.HolderIncoming})
	if err != nil {
		t.Fatalf("onboard carla: %v", err)
	}
	f.root, f.avail, f.incoming = got[0].Account, got[1].Account, got[2].Account
	f.ana = f.account(t, s, "liabilities:holder:ana:available", domain.AccountLiability, domain.NormalCredit, domain.FundCustomer)
	f.post(t, s, "dorm-x", usdLeg(f.bank, domain.DirectionDebit, 600),
		usdLeg(f.ana, domain.DirectionCredit, 500), usdLeg(f.avail, domain.DirectionCredit, 100))
	f.post(t, s, "dorm-z", usdLeg(f.psp, domain.DirectionDebit, 250),
		usdLeg(f.avail, domain.DirectionCredit, 200), usdLeg(f.incoming, domain.DirectionCredit, 50))
	if _, err := f.svc.SetLossAllocation(context.Background(), f.tenantID, f.ledger.ID, domain.LossByProvider); err != nil {
		t.Fatalf("set by_provider: %v", err)
	}
	return f
}

func (f dormantFixture) sweep(s *Store, reason string) (app.DormantSweep, error) {
	return s.SweepHolder(context.Background(), f.tenantID, f.root.ID, domain.FreezeChange{Mode: domain.FreezeAll, Reason: reason, CaseRef: "CASE-9"}, time.Now().UTC())
}

// Closing a holder that has money at two providers (ADR-020 §7): one posted
// transaction moves every liability leaf to the holder's dormant leaf, the leaves
// close and the dormant one is frozen. Coverage, the provider backing check and
// the holder's per-provider portions are exactly what they were; a retry changes
// nothing; unfreezing the dormant leaf lets the operator pay the holder out.
func TestSweepHolderClosesWithBalanceAcrossProviders(t *testing.T) {
	s, pool := newTestStore(t)
	f := newDormantFixture(t, s)
	ctx := context.Background()

	coverage, _ := f.svc.Coverage(ctx, f.tenantID, f.ledger.ID, nil)
	matrix, _ := f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, nil)
	prov, _ := f.svc.ProviderExposure(ctx, f.tenantID, f.ledger.ID, nil)
	if len(prov.Breaks) != 0 {
		t.Fatalf("fixture is not backed: %+v", prov.Breaks)
	}

	// Plain close is still refused: the zero-balance rule of PATCH is unchanged.
	closed := domain.AccountClosed
	if _, err := s.UpdateAccount(ctx, f.tenantID, f.avail.ID, domain.AccountUpdate{Status: &closed}, time.Now().UTC()); !errors.Is(err, domain.ErrAccountNotEmpty) {
		t.Fatalf("PATCH close with balance = %v, want ErrAccountNotEmpty", err)
	}

	got, err := f.sweep(s, "inactive 24 months")
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if want := []money.Amount{{Asset: "USD", Units: 350}}; !reflect.DeepEqual(got.Moved, want) {
		t.Errorf("moved = %+v, want %+v", got.Moved, want)
	}
	if len(got.Closed) != 2 || got.Dormant == nil || got.Dormant.Path != "liabilities:holder:carla:dormant" || got.Dormant.Status != "frozen" {
		t.Fatalf("closed %d, dormant %+v; want 2 closed leaves and a frozen dormant leaf", len(got.Closed), got.Dormant)
	}
	for _, a := range []domain.Account{f.avail, f.incoming} {
		if st := statusOf(t, s, f.fixture, a); st != "closed" {
			t.Errorf("%s is %s, want closed", a.Path, st)
		}
		if bal := balanceFor(t, s, f.tenantID, a.ID, "USD").PostedNet(domain.NormalCredit); bal != 0 {
			t.Errorf("%s still holds %d", a.Path, bal)
		}
	}
	if bal := f.usd(t, s, *got.Dormant); bal != 350 {
		t.Errorf("dormant holds %d, want 350", bal)
	}

	// Nothing the books say about backing moved.
	coverage2, _ := f.svc.Coverage(ctx, f.tenantID, f.ledger.ID, nil)
	matrix2, _ := f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, nil)
	prov2, _ := f.svc.ProviderExposure(ctx, f.tenantID, f.ledger.ID, nil)
	if !reflect.DeepEqual(coverage, coverage2) {
		t.Errorf("coverage changed:\n%+v\n%+v", coverage, coverage2)
	}
	if !reflect.DeepEqual(matrix.Rows, matrix2.Rows) {
		t.Errorf("owner matrix changed:\n%+v\n%+v", matrix.Rows, matrix2.Rows)
	}
	if len(prov2.Breaks) != 0 || !reflect.DeepEqual(prov.Providers, prov2.Providers) {
		t.Errorf("provider exposure changed or is not backed: %+v", prov2)
	}

	// Audited: the sweep row, the frozen_override-free transaction and one close per leaf.
	var sweeps, updates int
	for _, e := range auditTrail(t, pool, f.tenantID) {
		switch e.Action {
		case "holder.sweep":
			sweeps++
			if jsonField(t, e.After, "reason") != "inactive 24 months" {
				t.Errorf("sweep audit reason = %q", jsonField(t, e.After, "reason"))
			}
		case "account.update":
			updates++
		}
	}
	if sweeps != 1 || updates != 2 {
		t.Errorf("audit rows: %d sweep, %d account.update; want 1 and 2", sweeps, updates)
	}

	// A retry finds everything done.
	again, err := f.sweep(s, "inactive 24 months")
	if err != nil || again.TransactionID != uuid.Nil || len(again.Moved) != 0 || len(again.Closed) != 0 {
		t.Fatalf("retry = %+v, %v; want a no-op", again, err)
	}
	if n := sweepTransactions(t, s, f.fixture); n != 1 {
		t.Errorf("sweep transactions = %d, want 1", n)
	}

	// Claiming later: unfreeze the dormant leaf and pay out of it.
	mustFreeze(t, s, f.fixture, f.root.ID, domain.FreezeChange{Unfreeze: true, Reason: "claimed"})
	f.post(t, s, "dorm-payout", usdLeg(*got.Dormant, domain.DirectionDebit, 350), usdLeg(f.bank, domain.DirectionCredit, 350))
	if bal := f.usd(t, s, *got.Dormant); bal != 0 {
		t.Errorf("dormant after payout = %d", bal)
	}
}

// A holder the operator cannot close yet is refused whole: nothing moves.
func TestSweepHolderRefusals(t *testing.T) {
	s, _ := newTestStore(t)
	f := newDormantFixture(t, s)
	ctx := context.Background()
	untouched := func(why string) {
		t.Helper()
		if n := sweepTransactions(t, s, f.fixture); n != 0 || statusOf(t, s, f.fixture, f.avail) != "active" {
			t.Errorf("%s: the refused sweep left traces (%d transactions, available %s)", why, n, statusOf(t, s, f.fixture, f.avail))
		}
	}

	// Not a holder's parent.
	if _, err := s.SweepHolder(ctx, f.tenantID, f.avail.ID, domain.FreezeChange{Reason: "x"}, time.Now().UTC()); !errors.Is(err, app.ErrValidation) {
		t.Errorf("sweep on a leaf = %v, want a validation error", err)
	}

	// An active hold on a leaf.
	hold, _, err := s.CreateHold(ctx, domain.Hold{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, AccountID: f.avail.ID,
		IdempotencyKey: "dorm-hold", Amount: money.Amount{Asset: "USD", Units: 10}, Status: domain.HoldActive,
		ExpiresAt: time.Now().UTC().Add(time.Hour), CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	if _, err := f.sweep(s, "x"); !errors.Is(err, domain.ErrAccountNotEmpty) {
		t.Errorf("sweep with a hold = %v, want ErrAccountNotEmpty", err)
	}
	untouched("hold")
	if _, err := s.ReleaseHold(ctx, f.tenantID, hold.ID, nil, time.Now().UTC()); err != nil {
		t.Fatalf("release hold: %v", err)
	}

	// A frozen leaf (a compliance freeze must be lifted first).
	mustFreeze(t, s, f.fixture, f.root.ID, freezeAll("kyc review"))
	if _, err := f.sweep(s, "x"); !errors.Is(err, domain.ErrAccountInactive) {
		t.Errorf("sweep of a frozen holder = %v, want ErrAccountInactive", err)
	}
	mustFreeze(t, s, f.fixture, f.root.ID, domain.FreezeChange{Unfreeze: true, Reason: "cleared"})

	// A reason is required.
	if _, err := f.svc.SweepHolder(ctx, f.tenantID, f.root.ID, "", ""); !errors.Is(err, app.ErrValidation) {
		t.Errorf("sweep without a reason = %v, want a validation error", err)
	}
	untouched("frozen")
}

// A holder who owes the operator (a receivable) is not closed by a sweep.
func TestSweepHolderRefusesAReceivable(t *testing.T) {
	s, _ := newTestStore(t)
	f := newDormantFixture(t, s)
	got, err := f.svc.OnboardHolder(context.Background(), f.tenantID, f.ledger.ID, "carla", []string{domain.HolderReceivable})
	if err != nil {
		t.Fatalf("onboard receivable: %v", err)
	}
	rec := got[len(got)-1].Account
	f.post(t, s, "dorm-debt", usdLeg(rec, domain.DirectionDebit, 5), usdLeg(f.ana, domain.DirectionCredit, 5))
	if _, err := f.sweep(s, "x"); !errors.Is(err, domain.ErrAccountNotEmpty) {
		t.Fatalf("sweep with a receivable = %v, want ErrAccountNotEmpty", err)
	}
	if n := sweepTransactions(t, s, f.fixture); n != 0 || statusOf(t, s, f.fixture, f.avail) != "active" {
		t.Errorf("the refused sweep left traces: %d transactions, available %s", n, statusOf(t, s, f.fixture, f.avail))
	}
}

// Inactive = money in a liability leaf and no balance change since the cutoff.
// A holder swept to dormant, or with nothing, is not listed.
func TestInactiveHolders(t *testing.T) {
	s, _ := newTestStore(t)
	f := newDormantFixture(t, s)
	ctx := context.Background()
	soon := time.Now().UTC().Add(time.Hour)

	got, err := s.InactiveHolders(ctx, f.tenantID, f.ledger.ID, soon, 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("inactive = %+v, %v; want ana and carla", got, err)
	}
	for _, g := range got {
		want := map[string]int64{"ana": 500, "carla": 350}[g.Holder]
		if len(g.Balances) != 1 || g.Balances[0].Units != want {
			t.Errorf("%s balances = %+v, want USD %d", g.Holder, g.Balances, want)
		}
	}
	if g := got[0]; g.Holder != "ana" && g.Holder != "carla" || g.LastActivity.After(got[1].LastActivity) {
		t.Errorf("not oldest first: %+v", got)
	}
	if got, _ := s.InactiveHolders(ctx, f.tenantID, f.ledger.ID, time.Now().UTC().Add(-time.Hour), 10); len(got) != 0 {
		t.Errorf("a cutoff before any movement listed %+v", got)
	}
	if got, _ := s.InactiveHolders(ctx, f.tenantID, f.ledger.ID, soon, 1); len(got) != 1 {
		t.Errorf("limit 1 listed %d", len(got))
	}

	if _, err := f.sweep(s, "inactive"); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	got, _ = s.InactiveHolders(ctx, f.tenantID, f.ledger.ID, soon, 10)
	if len(got) != 1 || got[0].Holder != "ana" {
		t.Errorf("after the sweep inactive = %+v, want only ana", got)
	}
}

func sweepTransactions(t *testing.T, s *Store, f fixture) int {
	t.Helper()
	var n int
	err := pgxutil.WithTenantTx(context.Background(), s.pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM transactions WHERE ledger_id = $1 AND reference LIKE 'dormant_sweep:%'`, f.ledger.ID).Scan(&n)
	})
	if err != nil {
		t.Fatalf("count sweep transactions: %v", err)
	}
	return n
}
