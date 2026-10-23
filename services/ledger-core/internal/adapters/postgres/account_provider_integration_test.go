// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// 6.6: the provider of an account is a stored attribute. The name only
// provides the default when the client says nothing, and never for transit.
func TestAccountProviderIsAnAttribute(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := apiContext(t, "req-acct-provider", "api_key:"+uuid.NewString())
	str := func(v string) *string { return &v }
	mk := func(name string, provider *string, transit bool) (domain.Account, error) {
		return svc.CreateAccount(ctx, f.tenantID, app.CreateAccountInput{LedgerID: f.ledger.ID, Name: name,
			Type: domain.AccountAsset, NormalBalance: domain.NormalDebit, Provider: provider, Transit: transit})
	}

	for name, c := range map[string]struct {
		path     string
		provider *string
		transit  bool
		want     string
	}{
		"inferred from the name":      {"assets:provider:acme:custody", nil, false, "acme"},
		"explicit, any path, folded":  {"assets:settlement:y", str(" Bank_Y "), false, "bank_y"},
		"explicit none beats a name":  {"assets:provider:oops:custody", str(""), false, ""},
		"transit never infers":        {"assets:provider:acme:transit", nil, true, ""},
		"no convention, no provider":  {"assets:cash2", nil, false, ""},
		"explicit beats the name too": {"assets:provider:acme:other", str("zeta"), false, "zeta"},
	} {
		a, err := mk(c.path, c.provider, c.transit)
		if err != nil || a.Provider != c.want {
			t.Errorf("%s: provider = %q (%v), want %q", name, a.Provider, err, c.want)
		}
	}
	if _, err := mk("assets:t2", str("acme"), true); !errors.Is(err, app.ErrValidation) {
		t.Errorf("transit with a provider: err = %v, want validation", err)
	}

	// The provider views follow the attribute: bank_y's account has no
	// "provider" in its path and is frozen with it; oops, which has the word in
	// its path and no attribute, is not.
	frozen, err := s.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "bank_y", domain.FreezeChange{Mode: domain.FreezeAll}, time.Now().UTC())
	if err != nil || len(frozen) != 1 || frozen[0].Path != "assets:settlement:y" {
		t.Fatalf("freeze bank_y = %+v, %v; want only assets:settlement:y", frozen, err)
	}
	if _, err := s.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "oops", domain.FreezeChange{Mode: domain.FreezeAll}, time.Now().UTC()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("freeze oops: err = %v, want not found", err)
	}
}
