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

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// claimFixture: bank_x and psp_z custody; ana 500 at X, beto 300 at Z, carla
// 100 at X and 200 at Z (sim_provider_failure's Carla).
type claimFixture struct {
	exposureFixture
	ana, beto, carla domain.Account
}

func newClaimFixture(t *testing.T, s *Store, rule domain.LossAllocation) claimFixture {
	t.Helper()
	f := claimFixture{exposureFixture: exposureFixture{fixture: newFixture(t, s), svc: app.NewService(s)}}
	asset, liab := domain.AccountAsset, domain.AccountLiability
	f.bank = f.account(t, s, "assets:provider:bank_x:custody", asset, domain.NormalDebit, domain.FundCustomer)
	f.psp = f.account(t, s, "assets:provider:psp_z:custody", asset, domain.NormalDebit, domain.FundCustomer)
	holder := func(h string) domain.Account {
		return f.account(t, s, "liabilities:holder:"+h+":available", liab, domain.NormalCredit, domain.FundCustomer)
	}
	f.ana, f.beto, f.carla = holder("ana"), holder("beto"), holder("carla")
	f.post(t, s, "claim-x", usdLeg(f.bank, domain.DirectionDebit, 600),
		usdLeg(f.ana, domain.DirectionCredit, 500), usdLeg(f.carla, domain.DirectionCredit, 100))
	f.post(t, s, "claim-z", usdLeg(f.psp, domain.DirectionDebit, 500),
		usdLeg(f.beto, domain.DirectionCredit, 300), usdLeg(f.carla, domain.DirectionCredit, 200))
	if _, err := f.svc.SetLossAllocation(context.Background(), f.tenantID, f.ledger.ID, rule); err != nil {
		t.Fatalf("set %s: %v", rule, err)
	}
	return f
}

func (f claimFixture) byPath(t *testing.T, s *Store, path string) (domain.Account, bool) {
	t.Helper()
	var id uuid.UUID
	err := pgxutil.WithTenantTx(context.Background(), s.pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT id FROM accounts WHERE ledger_id = $1 AND path = $2`, f.ledger.ID, path).Scan(&id)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Account{}, false
	}
	if err != nil {
		t.Fatalf("account %s: %v", path, err)
	}
	a, err := s.GetAccount(context.Background(), f.tenantID, id)
	if err != nil {
		t.Fatalf("get %s: %v", path, err)
	}
	return a, true
}

func (f claimFixture) usd(t *testing.T, s *Store, a domain.Account) int64 {
	t.Helper()
	return balanceFor(t, s, f.tenantID, a.ID, "USD").PostedNet(domain.NormalCredit)
}

func claimTransactions(t *testing.T, s *Store, f fixture) int {
	t.Helper()
	var n int
	err := pgxutil.WithTenantTx(context.Background(), s.pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM transactions WHERE ledger_id = $1 AND reference LIKE 'provider_claim:%'`, f.ledger.ID).Scan(&n)
	})
	if err != nil {
		t.Fatalf("count claim transactions: %v", err)
	}
	return n
}

// 6.26 under by_provider (ADR-020 §4): freezing psp_z moves each holder's
// traced portion at Z out of its wallet into a frozen
// liabilities:holder:<h>:provider_claim:psp_z in the same transaction. The
// wallets stay active: Carla keeps spending what she has at X, and Dario's
// side (ana here) receives only X money. A holder frozen on its own is moved
// too, under frozen_override. Freezing again moves nothing.
func TestFreezeProviderMovesTracedPortionsToClaims(t *testing.T) {
	s, pool := newTestStore(t)
	f := newClaimFixture(t, s, domain.LossByProvider)
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := s.FreezeSubtree(ctx, f.tenantID, f.beto.ID, domain.FreezeChange{Mode: domain.FreezeAll, Reason: "kyc"}, now); err != nil {
		t.Fatalf("freeze beto: %v", err)
	}

	got := mustFreezeProvider(t, s, f.fixture, "psp_z", domain.FreezeChange{Mode: domain.FreezeAll, Reason: "PSP Z insolvency", CaseRef: "CASE-7"})
	betoClaim, ok1 := f.byPath(t, s, "liabilities:holder:beto:provider_claim:psp_z")
	carlaClaim, ok2 := f.byPath(t, s, "liabilities:holder:carla:provider_claim:psp_z")
	if !ok1 || !ok2 {
		t.Fatalf("claim accounts beto=%v carla=%v, want both", ok1, ok2)
	}
	if _, ok := f.byPath(t, s, "liabilities:holder:ana:provider_claim:psp_z"); ok {
		t.Fatal("ana had nothing at psp_z but got a claim account")
	}
	returned := map[uuid.UUID]string{}
	for _, a := range got {
		returned[a.ID] = a.Status
	}
	for _, a := range []domain.Account{f.psp, betoClaim, carlaClaim} {
		if returned[a.ID] != "frozen" || statusOf(t, s, f.fixture, a) != "frozen" {
			t.Errorf("%s returned %q, stored %q; want frozen", a.Path, returned[a.ID], statusOf(t, s, f.fixture, a))
		}
	}
	if statusOf(t, s, f.fixture, f.carla) != "active" {
		t.Error("carla's wallet was frozen; it must stay active")
	}
	for _, c := range []struct {
		a    domain.Account
		want int64
	}{{f.beto, 0}, {betoClaim, 300}, {f.carla, 100}, {carlaClaim, 200}, {f.ana, 500}} {
		if got := f.usd(t, s, c.a); got != c.want {
			t.Errorf("%s = %d, want %d", c.a.Path, got, c.want)
		}
	}
	var overrides int
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "transaction.frozen_override" && jsonField(t, e.After, "reason") == "PSP Z insolvency" {
			overrides++
		}
	}
	if overrides != 1 {
		t.Errorf("frozen_override audit rows = %d, want 1 (beto's frozen wallet)", overrides)
	}

	// Carla pays ana 100 after the failure: it can only be X money.
	f.post(t, s, "claim-p2p", usdLeg(f.carla, domain.DirectionDebit, 100), usdLeg(f.ana, domain.DirectionCredit, 100))
	m, err := f.svc.ExposureMatrix(ctx, f.tenantID, f.ledger.ID, nil)
	sh := func(p string, v int64) []domain.ProviderShare {
		return []domain.ProviderShare{{Provider: p, Amount: v}}
	}
	want := []domain.HolderExposure{
		{Holder: "ana", Asset: "USD", Balance: 600, Shares: sh("bank_x", 600)},
		{Holder: "beto", Asset: "USD", Balance: 300, Shares: sh("psp_z", 300)},
		{Holder: "carla", Asset: "USD", Balance: 200, Shares: sh("psp_z", 200)},
	}
	if err != nil || !reflect.DeepEqual(m.Rows, want) {
		t.Fatalf("matrix = %+v, %v\nwant %+v", m.Rows, err, want)
	}

	// Unfreeze and freeze again: the claims stay, and nothing new moves.
	mustFreezeProvider(t, s, f.fixture, "psp_z", domain.FreezeChange{Unfreeze: true, Reason: "reopened"})
	mustFreezeProvider(t, s, f.fixture, "psp_z", domain.FreezeChange{Mode: domain.FreezeAll, Reason: "again"})
	if n := claimTransactions(t, s, f.fixture); n != 1 {
		t.Errorf("claim transactions = %d, want 1", n)
	}
}

// Under pro_rata_pool a freeze reclassifies nothing: the loss is shared over
// the pool when it is recognized.
func TestFreezeProviderUnderPoolMovesNothing(t *testing.T) {
	s, _ := newTestStore(t)
	f := newClaimFixture(t, s, domain.LossProRataPool)
	mustFreezeProvider(t, s, f.fixture, "psp_z", domain.FreezeChange{Mode: domain.FreezeAll, Reason: "PSP Z insolvency"})
	if _, ok := f.byPath(t, s, "liabilities:holder:carla:provider_claim:psp_z"); ok || claimTransactions(t, s, f.fixture) != 0 {
		t.Fatal("a pool ledger got a provider claim")
	}
	if got := f.usd(t, s, f.carla); got != 300 {
		t.Errorf("carla = %d, want 300", got)
	}
}
