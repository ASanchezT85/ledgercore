// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/events"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// provider is one provider's accounts, named like ADR-020 §1: custody,
// receivable and payable, found by the provider path segment.
type provider struct {
	name                         string
	custody, receivable, payable domain.Account
}

func newProvider(t *testing.T, s *Store, f fixture, name string) provider {
	t.Helper()
	p := provider{name: name}
	p.custody = extraAccount(t, s, f, "assets:provider:"+name+":custody", domain.AccountAsset, domain.NormalDebit, true)
	p.receivable = extraAccount(t, s, f, "assets:provider:"+name+":receivable", domain.AccountAsset, domain.NormalDebit, true)
	p.payable = extraAccount(t, s, f, "liabilities:provider:"+name+":payable", domain.AccountLiability, domain.NormalCredit, true)
	return p
}

func mustFreezeProvider(t *testing.T, s *Store, f fixture, name string, c domain.FreezeChange) []domain.Account {
	t.Helper()
	got, err := s.FreezeProvider(context.Background(), f.tenantID, f.ledger.ID, name, c, time.Now().UTC())
	if err != nil {
		t.Fatalf("FreezeProvider(%s, %+v): %v", name, c, err)
	}
	return got
}

func statusOf(t *testing.T, s *Store, f fixture, a domain.Account) string {
	t.Helper()
	got, err := s.GetAccount(context.Background(), f.tenantID, a.ID)
	if err != nil {
		t.Fatalf("get %s: %v", a.Path, err)
	}
	return got.Status
}

// Freezing P freezes P's accounts and nobody else's: another provider, an
// expense account of P (loss write-downs stay open) and a name that merely
// starts the same are left alone; so are the holders' wallets, which keep
// paying, receiving and holding. An account named by metadata.provider counts.
func TestFreezeProviderScopeAndWalletsStayActive(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	z := newProvider(t, s, f, "psp_z")
	x := newProvider(t, s, f, "bank_x")
	zz := newProvider(t, s, f, "psp_zz")
	fees := extraAccount(t, s, f, "expenses:provider:psp_z:fees", domain.AccountExpense, domain.NormalDebit, true)
	tagged := domain.Account{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: "assets:settlement:z", Path: "assets:settlement:z",
		Type: domain.AccountAsset, NormalBalance: domain.NormalDebit, Status: domain.AccountActive,
		AllowNegative: true, Metadata: map[string]string{"provider": "PSP_Z"}, CreatedAt: time.Now().UTC(),
	}
	if _, err := s.CreateAccount(context.Background(), tagged); err != nil {
		t.Fatalf("create tagged: %v", err)
	}
	carla := newHolder(t, s, f, "carla")
	dario := newHolder(t, s, f, "dario")

	got := mustFreezeProvider(t, s, f, "psp_z", domain.FreezeChange{Mode: domain.FreezeAll, Reason: "PSP Z insolvency", CaseRef: "CASE-12"})
	if len(got) != 4 {
		t.Errorf("FreezeProvider returned %d accounts, want custody, receivable, payable and the tagged one", len(got))
	}
	for _, a := range got {
		if a.Status != domain.AccountFrozen || a.FreezeReason != "PSP Z insolvency" || a.FreezeCaseRef != "CASE-12" || a.FreezeMode != domain.FreezeAll {
			t.Errorf("%s = %s/%s/%q/%q", a.Path, a.Status, a.FreezeMode, a.FreezeReason, a.FreezeCaseRef)
		}
	}
	for _, a := range []domain.Account{z.custody, z.receivable, z.payable, tagged} {
		if st := statusOf(t, s, f, a); st != domain.AccountFrozen {
			t.Errorf("%s = %s, want frozen", a.Path, st)
		}
	}
	for _, a := range []domain.Account{x.custody, x.payable, zz.custody, fees, carla.parent, carla.usd, dario.usd, f.cash, f.wallet} {
		if st := statusOf(t, s, f, a); st != domain.AccountActive {
			t.Errorf("%s = %s, want active", a.Path, st)
		}
	}

	// Nothing captures or settles through Z; Z's custody refuses both directions.
	if accepts(t, s, move(f, domain.TransactionPosted, f.cash, z.custody, 5)) || accepts(t, s, move(f, domain.TransactionPosted, z.custody, f.cash, 5)) {
		t.Error("a frozen provider's custody must refuse every posting")
	}
	// The wallets stay active: Carla pays Dario, withdraws through another provider, receives.
	if !accepts(t, s, move(f, domain.TransactionPosted, carla.usd, dario.usd, 200)) {
		t.Error("a holder's wallet must keep moving while a provider is frozen")
	}
	if !accepts(t, s, move(f, domain.TransactionPosted, carla.usd, x.custody, 50)) {
		t.Error("a withdrawal paid by another provider must keep working")
	}
	if !accepts(t, s, move(f, domain.TransactionPosted, x.custody, carla.eur, 50)) {
		t.Error("a deposit through another provider must keep working")
	}
	// Z's expense account stays open so the loss can be booked.
	if !accepts(t, s, move(f, domain.TransactionPosted, fees, f.cash, 1)) {
		t.Error("the provider's expense account must stay open")
	}
}

// Unfreeze returns the provider's accounts to active, whatever the mode; an
// unknown provider, another ledger and another tenant are not found; a retry
// changes nothing.
func TestFreezeProviderUnfreezeAndNotFound(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	z := newProvider(t, s, f, "psp_z")
	ctx := apiContext(t, "req-prov", "api_key:compliance")
	now := time.Now().UTC()

	mustFreezeProvider(t, s, f, "psp_z", domain.FreezeChange{Mode: domain.FreezeDebits, Reason: "r"})
	if !accepts(t, s, move(f, domain.TransactionPosted, f.cash, z.payable, 5)) {
		t.Error("a debits freeze must accept the credit posting on the payable")
	}
	before := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)
	un := domain.FreezeChange{Unfreeze: true, Reason: "reinstated", CaseRef: "CASE-12"}
	if _, err := s.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "psp_z", un, now); err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated) - before; got != 3 {
		t.Errorf("unfreeze emitted %d events, want 3", got)
	}
	for _, a := range []domain.Account{z.custody, z.receivable, z.payable} {
		stored, _ := s.GetAccount(context.Background(), f.tenantID, a.ID)
		if stored.Status != domain.AccountActive || stored.FreezeMode != "" || stored.FreezeReason != "" {
			t.Errorf("%s = %+v, want active with no freeze state", a.Path, stored)
		}
	}
	if !accepts(t, s, move(f, domain.TransactionPosted, z.custody, f.cash, 5)) {
		t.Error("an unfrozen provider must move again")
	}
	before = countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)
	if _, err := s.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "psp_z", un, now); err != nil {
		t.Fatalf("unfreeze retry: %v", err)
	}
	if countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated) != before {
		t.Error("a retried unfreeze must emit nothing")
	}

	other := newLedgerFixture(t, s, f.tenantID, "other")
	for name, call := range map[string]func() error{
		"unknown provider": func() error { _, err := s.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "nobody", un, now); return err },
		"other ledger": func() error {
			_, err := s.FreezeProvider(ctx, f.tenantID, other.ledger.ID, "psp_z", un, now)
			return err
		},
		"other tenant":   func() error { _, err := s.FreezeProvider(ctx, uuid.New(), f.ledger.ID, "psp_z", un, now); return err },
		"unknown ledger": func() error { _, err := s.FreezeProvider(ctx, f.tenantID, uuid.New(), "psp_z", un, now); return err },
	} {
		if err := call(); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
}

// One audit row and one event per account that changed, carrying the provider,
// ledger, mode, reason and case; a retried freeze writes nothing.
func TestFreezeProviderAuditAndEvents(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	newProvider(t, s, f, "psp_z")
	subject := "api_key:compliance"
	ctx := apiContext(t, "req-prov-audit", subject)
	now := time.Now().UTC()
	c := domain.FreezeChange{Mode: domain.FreezeCredits, Reason: "insolvency", CaseRef: "CASE-12"}

	before := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)
	if _, err := s.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "psp_z", c, now); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated) - before; got != 3 {
		t.Errorf("freeze emitted %d events, want 3", got)
	}
	ev := lastAccountUpdated(t, pool, f.tenantID)
	if ev.Status != domain.AccountFrozen || ev.FreezeMode != "credits" || ev.Reason != "insolvency" || ev.CaseRef != "CASE-12" || !ev.UpdatedAt.Equal(now) {
		t.Errorf("event = %+v", ev)
	}
	n := 0
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action != "account.freeze" {
			continue
		}
		n++
		if e.Actor != subject {
			t.Errorf("actor = %s, want %s", e.Actor, subject)
		}
		for field, want := range map[string]any{"status": "frozen", "freeze_mode": "credits", "reason": "insolvency", "case_ref": "CASE-12", "provider": "psp_z", "ledger_id": f.ledger.ID.String()} {
			if got := jsonField(t, e.After, field); got != want {
				t.Errorf("after.%s = %v, want %v", field, got, want)
			}
		}
	}
	if n != 3 {
		t.Errorf("account.freeze rows = %d, want 3", n)
	}
	before = countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)
	if _, err := s.FreezeProvider(ctx, f.tenantID, f.ledger.ID, "psp_z", c, now); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated) != before {
		t.Error("a retried freeze must emit nothing")
	}
}

// Atomicity: with payments racing on every account of P, no account is seen
// frozen while another of P's is still active, and nothing commits on any of
// them once the call has returned.
func TestFreezeProviderIsAtomic(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	z := newProvider(t, s, f, "psp_z")
	accts := []domain.Account{z.custody, z.receivable, z.payable}
	ctx := context.Background()

	// A FOR UPDATE can starve behind an unbroken stream of FOR SHARE payments (a
	// hot account), so new payments pause while the freeze is pending; the ones
	// already in flight still race it.
	var freezing atomic.Bool
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var problems []string
	landed := map[uuid.UUID]int{}
	note := func(msg string) {
		mu.Lock()
		problems = append(problems, msg)
		mu.Unlock()
	}
	for _, a := range append(append([]domain.Account{}, accts...), accts...) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for freezing.Load() {
					time.Sleep(time.Millisecond)
				}
				_, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.cash, a, 1))
				switch {
				case err == nil:
					mu.Lock()
					landed[a.ID]++
					mu.Unlock()
				case !errors.Is(err, domain.ErrAccountInactive):
					note("payment: " + err.Error())
					return
				}
			}
		}()
	}
	for i := range accts {
		first, second := accts[i], accts[(i+1)%len(accts)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				a, _ := s.GetAccount(ctx, f.tenantID, first.ID)
				b, _ := s.GetAccount(ctx, f.tenantID, second.ID)
				if a.Status == domain.AccountFrozen && b.Status != domain.AccountFrozen {
					note(first.Path + " frozen while " + second.Path + " was still " + b.Status)
				}
			}
		}()
	}

	time.Sleep(150 * time.Millisecond)
	freezeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	freezing.Store(true)
	_, err := s.FreezeProvider(freezeCtx, f.tenantID, f.ledger.ID, "psp_z", freezeAll("race"), time.Now().UTC())
	freezing.Store(false)
	if err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("FreezeProvider under load: %v", err)
	}
	mu.Lock()
	after := map[uuid.UUID]int{}
	for _, a := range accts {
		after[a.ID] = landed[a.ID]
	}
	mu.Unlock()
	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	for _, msg := range problems {
		t.Error(msg)
	}
	for id, n := range after {
		if landed[id] != n {
			t.Errorf("%d payments committed on an account of P after the freeze returned", landed[id]-n)
		}
	}
}
