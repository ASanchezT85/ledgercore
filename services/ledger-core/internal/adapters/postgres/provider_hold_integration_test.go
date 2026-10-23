// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

func usdHold(key string, units int64) app.CreateHoldInput {
	return app.CreateHoldInput{IdempotencyKey: key, Amount: money.Amount{Asset: "USD", Units: units}}
}

// ADR-020 §3 (6.4): a dispatch reserves the provider's liquidity with a hold on
// custody(P). It cannot reserve more than P has, a frozen P reserves nothing,
// and releasing frees the room. The provider is looked up, never passed as an
// account.
func TestProviderHoldReservesCustodyLiquidity(t *testing.T) {
	s, _ := newTestStore(t)
	f := newExposureFixture(t, s) // bank_x custody 600, psp_z custody 300
	ctx := apiContext(t, "req-provider-hold", "api_key:"+uuid.NewString())

	h, replayed, err := f.svc.CreateProviderHold(ctx, f.tenantID, f.ledger.ID, "BANK_X", usdHold("d-1", 400))
	if err != nil || replayed || h.AccountID != f.bank.ID {
		t.Fatalf("hold 400 on bank_x: %+v replayed=%v err=%v (want custody %s)", h, replayed, err, f.bank.ID)
	}
	if _, replayed, err = f.svc.CreateProviderHold(ctx, f.tenantID, f.ledger.ID, "bank_x", usdHold("d-1", 400)); err != nil || !replayed {
		t.Fatalf("same key must replay: replayed=%v err=%v", replayed, err)
	}
	if _, _, err = f.svc.CreateProviderHold(ctx, f.tenantID, f.ledger.ID, "bank_x", usdHold("d-2", 201)); !errors.Is(err, app.ErrInsufficientFunds) {
		t.Fatalf("201 over the 200 left: err = %v, want insufficient funds", err)
	}
	if _, _, err = f.svc.CreateProviderHold(ctx, f.tenantID, f.ledger.ID, "psp_z", usdHold("d-3", 300)); err != nil {
		t.Fatalf("psp_z has its own 300: %v", err)
	}
	if _, err = f.svc.ReleaseHold(ctx, f.tenantID, h.ID, nil); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, _, err = f.svc.CreateProviderHold(ctx, f.tenantID, f.ledger.ID, "bank_x", usdHold("d-4", 600)); err != nil {
		t.Fatalf("released liquidity is free again: %v", err)
	}

	if _, err = f.svc.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "psp_z", app.FreezeInput{Reason: "insolvency"}); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if _, _, err = f.svc.CreateProviderHold(ctx, f.tenantID, f.ledger.ID, "psp_z", usdHold("d-5", 1)); !errors.Is(err, domain.ErrAccountInactive) {
		t.Fatalf("hold on a frozen provider: err = %v, want account inactive", err)
	}
}

// Nobody, another ledger, another tenant: not found. Two custody accounts, or a
// parent with a custody under it: the parent is not custody, two leaves are
// ambiguous and refused with invalid state.
func TestProviderHoldResolution(t *testing.T) {
	s, _ := newTestStore(t)
	f := newExposureFixture(t, s)
	ctx := apiContext(t, "req-provider-resolve", "api_key:"+uuid.NewString())
	hold := func(tenant, ledger uuid.UUID, p string) error {
		_, _, err := f.svc.CreateProviderHold(ctx, tenant, ledger, p, usdHold("k-"+uuid.NewString(), 1))
		return err
	}
	for name, err := range map[string]error{
		"unknown provider": hold(f.tenantID, f.ledger.ID, "nobody"),
		"unknown ledger":   hold(f.tenantID, uuid.New(), "bank_x"),
		"other tenant":     hold(uuid.New(), f.ledger.ID, "bank_x"),
	} {
		if !errors.Is(err, app.ErrNotFound) {
			t.Errorf("%s: err = %v, want not found", name, err)
		}
	}
	if err := hold(f.tenantID, f.ledger.ID, " "); !errors.Is(err, app.ErrValidation) {
		t.Errorf("blank provider: err = %v, want validation", err)
	}

	// A parent and its leaf: the leaf is the custody.
	leaf := f.account(t, s, "assets:provider:acme:custody:usd", domain.AccountAsset, domain.NormalDebit, domain.FundCustomer)
	f.account(t, s, "assets:provider:acme:custody", domain.AccountAsset, domain.NormalDebit, domain.FundCustomer)
	got, err := s.ProviderCustody(context.Background(), f.tenantID, f.ledger.ID, "acme")
	if err != nil || got.ID != leaf.ID {
		t.Fatalf("parent + leaf: got %v err %v, want the leaf %s", got.ID, err, leaf.ID)
	}
	// Own-class and claim accounts of the provider are not custody.
	f.account(t, s, "assets:provider:acme:own", domain.AccountAsset, domain.NormalDebit, domain.FundOwn)
	if got, err = s.ProviderCustody(context.Background(), f.tenantID, f.ledger.ID, "acme"); err != nil || got.ID != leaf.ID {
		t.Fatalf("own-class account must not count: got %v err %v", got.ID, err)
	}
	f.account(t, s, "assets:provider:acme:custody_eur", domain.AccountAsset, domain.NormalDebit, domain.FundCustomer)
	if err := hold(f.tenantID, f.ledger.ID, "acme"); !errors.Is(err, app.ErrInvalidState) {
		t.Errorf("two custody leaves: err = %v, want invalid state", err)
	}
}

// 12 concurrent dispatches of 100 against 600: exactly 6 reserve, the rest are
// refused, and held never passes the custody. The race of leer→escribir that
// 6.4 described is the database's row lock.
func TestProviderHoldConcurrentDispatchesNeverOverReserve(t *testing.T) {
	s, _ := newTestStore(t)
	f := newExposureFixture(t, s)
	ctx := apiContext(t, "req-provider-race", "api_key:"+uuid.NewString())
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, refused := 0, 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := f.svc.CreateProviderHold(ctx, f.tenantID, f.ledger.ID, "bank_x", usdHold(fmt.Sprintf("race-%d", i), 100))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, app.ErrInsufficientFunds):
				refused++
			default:
				t.Errorf("dispatch %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 6 || refused != 6 {
		t.Fatalf("reserved %d, refused %d; want 6 and 6", ok, refused)
	}
	_, bal, err := s.GetBalances(context.Background(), f.tenantID, f.bank.ID)
	if err != nil || len(bal) != 1 || bal[0].Held != 600 {
		t.Fatalf("held = %+v err %v, want 600", bal, err)
	}
}
