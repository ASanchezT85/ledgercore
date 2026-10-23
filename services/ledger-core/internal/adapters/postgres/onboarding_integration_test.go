// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// 6.5: a holder's subtree and a provider's accounts in one call, idempotent,
// and carrying the attributes the provider views read (6.6).
func TestOnboardHolderAndProvider(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := apiContext(t, "req-onboard", "api_key:"+uuid.NewString())

	got, err := svc.OnboardHolder(ctx, f.tenantID, f.ledger.ID, "ana", []string{"available", "incoming"})
	if err != nil || len(got) != 3 {
		t.Fatalf("holder = %+v, %v", got, err)
	}
	for _, g := range got {
		if !g.Created {
			t.Errorf("%s not created", g.Account.Path)
		}
	}
	if p, err := s.GetAccount(ctx, f.tenantID, got[0].Account.ID); err != nil || p.Postable {
		t.Errorf("the parent must be an aggregate: %+v, %v", p, err)
	}
	again, err := svc.OnboardHolder(ctx, f.tenantID, f.ledger.ID, "ana", []string{"available", "incoming"})
	if err != nil || len(again) != 3 {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
	for i, g := range again {
		if g.Created || g.Account.ID != got[i].Account.ID {
			t.Errorf("repeat changed %s: %+v", g.Account.Path, g)
		}
	}
	// A third leaf later only adds that leaf.
	more, err := svc.OnboardHolder(ctx, f.tenantID, f.ledger.ID, "ana", []string{"available", "receivable"})
	if err != nil || !more[2].Created || more[1].Created {
		t.Fatalf("add receivable = %+v, %v", more, err)
	}

	prov, err := svc.OnboardProvider(ctx, f.tenantID, f.ledger.ID, "Bank_X", nil)
	if err != nil || len(prov) != 3 {
		t.Fatalf("provider = %+v, %v", prov, err)
	}
	for _, g := range prov {
		if g.Account.Provider != "bank_x" || !g.Created {
			t.Errorf("%+v", g)
		}
	}
	// The provider views find them by attribute: one custody to hold on.
	if c, err := s.ProviderCustody(ctx, f.tenantID, f.ledger.ID, "bank_x"); err != nil || c.Path != "assets:provider:bank_x:custody" {
		t.Fatalf("custody = %+v, %v", c, err)
	}

	// An account of the same name with another shape is a conflict and nothing
	// of the call is created.
	bad := domain.Account{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: "assets:provider:psp_z:custody",
		Path: "assets:provider:psp_z:custody", Type: domain.AccountAsset, NormalBalance: domain.NormalDebit, FundClass: domain.FundOwn,
		Status: domain.AccountActive, AllowNegative: true, CreatedAt: prov[0].Account.CreatedAt}
	if _, err := s.CreateAccount(ctx, bad); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := svc.OnboardProvider(ctx, f.tenantID, f.ledger.ID, "psp_z", nil); !errors.Is(err, app.ErrInvalidState) {
		t.Fatalf("shape clash: err = %v, want invalid state", err)
	}
	if _, err := s.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "psp_z", domain.FreezeChange{Mode: domain.FreezeAll}, prov[0].Account.CreatedAt); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a refused onboarding must create nothing (psp_z has no provider accounts): %v", err)
	}
	if _, err := svc.OnboardHolder(ctx, f.tenantID, uuid.New(), "ana", nil); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown ledger: %v", err)
	}
	if _, err := svc.OnboardHolder(ctx, f.tenantID, f.ledger.ID, "a:b", nil); !errors.Is(err, app.ErrValidation) {
		t.Errorf("bad holder: %v", err)
	}
}
