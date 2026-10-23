// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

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
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// holder is one customer's subtree: a parent and two funded wallet leaves
// (ADR-020: one wallet per holder, one leaf per asset).
type holder struct {
	parent, usd, eur domain.Account
}

// newHolder creates holders:<name> with two wallets, each funded with 1000 so
// both directions can be tried.
func newHolder(t *testing.T, s *Store, f fixture, name string) holder {
	t.Helper()
	h := holder{parent: extraAccount(t, s, f, "holders:"+name, domain.AccountLiability, domain.NormalCredit, false)}
	h.usd = extraAccount(t, s, f, "holders:"+name+":usd", domain.AccountLiability, domain.NormalCredit, false)
	h.eur = extraAccount(t, s, f, "holders:"+name+":eur", domain.AccountLiability, domain.NormalCredit, false)
	for _, w := range []domain.Account{h.usd, h.eur} {
		if _, _, err := s.CreateTransaction(context.Background(), move(f, domain.TransactionPosted, f.cash, w, 1000)); err != nil {
			t.Fatalf("fund %s: %v", w.Path, err)
		}
	}
	return h
}

func freezeAll(reason string) domain.FreezeChange {
	return domain.FreezeChange{Mode: domain.FreezeAll, Reason: reason}
}

func inflow(f fixture, w domain.Account) domain.Transaction {
	return move(f, domain.TransactionPosted, f.cash, w, 10) // credits the wallet
}

func outflow(f fixture, w domain.Account) domain.Transaction {
	return move(f, domain.TransactionPosted, w, f.cash, 10) // debits the wallet
}

func mustFreeze(t *testing.T, s *Store, f fixture, id uuid.UUID, c domain.FreezeChange) []domain.Account {
	t.Helper()
	got, err := s.FreezeSubtree(context.Background(), f.tenantID, id, c, time.Now().UTC())
	if err != nil {
		t.Fatalf("FreezeSubtree(%+v): %v", c, err)
	}
	return got
}

// accepts reports whether the movement commits; any error other than
// account_inactive fails the test.
func accepts(t *testing.T, s *Store, tx domain.Transaction) bool {
	t.Helper()
	_, _, err := s.CreateTransaction(context.Background(), tx)
	switch {
	case err == nil:
		return true
	case errors.Is(err, domain.ErrAccountInactive):
		return false
	}
	t.Fatalf("unexpected error: %v", err)
	return false
}

// The three modes read the direction of each posting: all refuses both, debits
// refuses the money going out of the wallet and takes the money coming in,
// credits the other way round. Every leaf of the subtree obeys the same mode.
func TestFreezeSubtreeModes(t *testing.T) {
	for _, c := range []struct {
		mode                  domain.FreezeMode
		inAllowed, outAllowed bool
	}{
		{domain.FreezeAll, false, false},
		{domain.FreezeDebits, true, false},
		{domain.FreezeCredits, false, true},
	} {
		t.Run(string(c.mode), func(t *testing.T) {
			s, _ := newTestStore(t)
			f := newFixture(t, s)
			h := newHolder(t, s, f, "beto")
			got := mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Mode: c.mode, Reason: "court order", CaseRef: "CASE-7"})
			if len(got) != 3 {
				t.Fatalf("FreezeSubtree returned %d accounts, want parent + 2 leaves", len(got))
			}
			for _, a := range got {
				if a.Status != domain.AccountFrozen || a.FreezeMode != c.mode || a.FreezeReason != "court order" || a.FreezeCaseRef != "CASE-7" {
					t.Errorf("%s = %s/%s/%q/%q, want frozen/%s/court order/CASE-7", a.Path, a.Status, a.FreezeMode, a.FreezeReason, a.FreezeCaseRef, c.mode)
				}
			}
			for _, w := range []domain.Account{h.usd, h.eur} {
				if got := accepts(t, s, inflow(f, w)); got != c.inAllowed {
					t.Errorf("%s inflow accepted = %v, want %v", w.Path, got, c.inAllowed)
				}
				if got := accepts(t, s, outflow(f, w)); got != c.outAllowed {
					t.Errorf("%s outflow accepted = %v, want %v", w.Path, got, c.outAllowed)
				}
			}
			stored, _ := s.GetAccount(context.Background(), f.tenantID, h.usd.ID)
			if stored.Status != domain.AccountFrozen || stored.FreezeMode != c.mode || stored.FreezeReason != "court order" || stored.FreezeCaseRef != "CASE-7" {
				t.Errorf("stored leaf = %+v", stored)
			}
		})
	}
}

// Holds reserve money that a later debit spends: refused under all and debits,
// accepted under credits.
func TestFreezeModesAndHolds(t *testing.T) {
	for mode, want := range map[domain.FreezeMode]bool{domain.FreezeAll: false, domain.FreezeDebits: false, domain.FreezeCredits: true} {
		s, _ := newTestStore(t)
		f := newFixture(t, s)
		h := newHolder(t, s, f, "beto")
		mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Mode: mode, Reason: "r"})
		now := time.Now().UTC()
		_, _, err := s.CreateHold(context.Background(), domain.Hold{
			ID: uuid.New(), TenantID: f.tenantID, AccountID: h.usd.ID, IdempotencyKey: "h-" + string(mode),
			Amount: money.Amount{Asset: "USD", Units: 1}, Status: domain.HoldActive,
			ExpiresAt: now.Add(time.Hour), CreatedAt: now,
		})
		if got := err == nil; got != want {
			t.Errorf("hold under %s freeze: err = %v, want accepted=%v", mode, err, want)
		}
		if err != nil && !errors.Is(err, domain.ErrAccountInactive) {
			t.Errorf("hold under %s freeze: err = %v, want ErrAccountInactive", mode, err)
		}
	}
}

// Freezing and unfreezing leave one audit row and one event per account that
// changed, with mode, reason and case; a retry changes nothing.
func TestFreezeSubtreeAuditAndEvents(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	h := newHolder(t, s, f, "beto")
	subject := "api_key:compliance"
	ctx := apiContext(t, "req-freeze", subject)
	now := time.Now().UTC()

	c := domain.FreezeChange{Mode: domain.FreezeDebits, Reason: "court order", CaseRef: "CASE-7"}
	before := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)
	if _, err := s.FreezeSubtree(ctx, f.tenantID, h.parent.ID, c, now); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated) - before; got != 3 {
		t.Errorf("freeze emitted %d account.updated events, want 3", got)
	}
	ev := lastAccountUpdated(t, pool, f.tenantID)
	if ev.Status != domain.AccountFrozen || ev.PreviousStatus != domain.AccountActive || ev.FreezeMode != "debits" ||
		ev.Reason != "court order" || ev.CaseRef != "CASE-7" || !ev.UpdatedAt.Equal(now) {
		t.Errorf("event = %+v", ev)
	}

	rows := func(action string) (out []string) {
		for _, e := range auditTrail(t, pool, f.tenantID) {
			if e.Action == action {
				out = append(out, e.ResourceID)
				if e.Actor != subject {
					t.Errorf("%s actor = %s, want %s", action, e.Actor, subject)
				}
			}
		}
		return out
	}
	if got := rows("account.freeze"); len(got) != 3 {
		t.Fatalf("account.freeze rows = %v, want one per account", got)
	}
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action != "account.freeze" || e.ResourceID != h.usd.ID.String() {
			continue
		}
		for field, want := range map[string]any{"status": "frozen", "freeze_mode": "debits", "reason": "court order", "case_ref": "CASE-7", "root_account_id": h.parent.ID.String()} {
			if got := jsonField(t, e.After, field); got != want {
				t.Errorf("after.%s = %v, want %v", field, got, want)
			}
		}
		if got := jsonField(t, e.Before, "status"); got != "active" {
			t.Errorf("before.status = %v, want active", got)
		}
	}

	// Retrying the same freeze is a no-op: no rows, no events.
	before = countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)
	if _, err := s.FreezeSubtree(ctx, f.tenantID, h.parent.ID, c, now); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if n := len(rows("account.freeze")); n != 3 || countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated) != before {
		t.Errorf("retry left %d freeze rows and %d new events, want 3 and none", n, countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)-before)
	}

	// Unfreeze: one row and one event per frozen account, reason recorded, state cleared.
	if _, err := s.FreezeSubtree(ctx, f.tenantID, h.parent.ID, domain.FreezeChange{Unfreeze: true, Reason: "cleared by compliance", CaseRef: "CASE-7"}, now); err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if n := len(rows("account.unfreeze")); n != 3 {
		t.Errorf("account.unfreeze rows = %d, want 3", n)
	}
	ev = lastAccountUpdated(t, pool, f.tenantID)
	if ev.Status != domain.AccountActive || ev.PreviousStatus != domain.AccountFrozen || ev.PreviousFreezeMode != "debits" || ev.FreezeMode != "" || ev.Reason != "cleared by compliance" {
		t.Errorf("unfreeze event = %+v", ev)
	}
	stored, _ := s.GetAccount(context.Background(), f.tenantID, h.eur.ID)
	if stored.Status != domain.AccountActive || stored.FreezeMode != "" || stored.FreezeReason != "" || stored.FreezeCaseRef != "" {
		t.Errorf("unfrozen leaf = %+v", stored)
	}
	if !accepts(t, s, outflow(f, h.usd)) || !accepts(t, s, inflow(f, h.eur)) {
		t.Error("an unfrozen holder must move in both directions")
	}
}

// The subtree is exactly the account and what lives under its path: a sibling
// whose name merely starts the same, and closed accounts, are left alone.
func TestFreezeSubtreeScope(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	h := newHolder(t, s, f, "beto")
	sibling := extraAccount(t, s, f, "holders:beto2", domain.AccountLiability, domain.NormalCredit, false)
	closed := extraAccount(t, s, f, "holders:beto:old", domain.AccountLiability, domain.NormalCredit, false)
	closedStatus := domain.AccountClosed
	if _, err := s.UpdateAccount(context.Background(), f.tenantID, closed.ID, domain.AccountUpdate{Status: &closedStatus}, time.Now().UTC()); err != nil {
		t.Fatalf("close: %v", err)
	}

	mustFreeze(t, s, f, h.parent.ID, freezeAll("r"))
	for _, c := range []struct {
		a    domain.Account
		want string
	}{{sibling, domain.AccountActive}, {closed, domain.AccountClosed}, {h.usd, domain.AccountFrozen}} {
		if got, _ := s.GetAccount(context.Background(), f.tenantID, c.a.ID); got.Status != c.want {
			t.Errorf("%s = %s, want %s", c.a.Path, got.Status, c.want)
		}
	}

	// A leaf is its own one-account subtree; an unknown id is not found.
	mustFreeze(t, s, f, sibling.ID, freezeAll("r"))
	if got, _ := s.GetAccount(context.Background(), f.tenantID, sibling.ID); got.Status != domain.AccountFrozen {
		t.Errorf("leaf freeze = %s, want frozen", got.Status)
	}
	if _, err := s.FreezeSubtree(context.Background(), f.tenantID, uuid.New(), freezeAll("r"), time.Now().UTC()); err == nil {
		t.Error("freezing an unknown account must fail")
	}
	if _, err := s.FreezeSubtree(context.Background(), uuid.New(), h.parent.ID, freezeAll("r"), time.Now().UTC()); err == nil {
		t.Error("another tenant must not reach the account")
	}
}

// Changing the mode of a frozen subtree replaces it; PATCH still works on a
// leaf and keeps the freeze fields coherent, and unfreeze reaches a leaf that
// PATCH froze.
func TestFreezeModeChangeAndPatchInterplay(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	h := newHolder(t, s, f, "beto")
	mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Mode: domain.FreezeDebits, Reason: "first"})
	mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Mode: domain.FreezeAll, Reason: "escalated", CaseRef: "CASE-8"})
	if accepts(t, s, inflow(f, h.usd)) {
		t.Error("widening to all must refuse inflows too")
	}
	if got, _ := s.GetAccount(context.Background(), f.tenantID, h.usd.ID); got.FreezeMode != domain.FreezeAll || got.FreezeReason != "escalated" {
		t.Errorf("leaf after widening = %+v", got)
	}

	// PATCH on a leaf: status active clears the freeze; status frozen is mode all with no reason.
	active, frozen := domain.AccountActive, domain.AccountFrozen
	if _, err := s.UpdateAccount(context.Background(), f.tenantID, h.usd.ID, domain.AccountUpdate{Status: &active}, time.Now().UTC()); err != nil {
		t.Fatalf("patch active: %v", err)
	}
	got, _ := s.GetAccount(context.Background(), f.tenantID, h.usd.ID)
	if got.Status != domain.AccountActive || got.FreezeMode != "" || got.FreezeReason != "" || got.FreezeCaseRef != "" {
		t.Errorf("leaf after PATCH active = %+v", got)
	}
	if _, err := s.UpdateAccount(context.Background(), f.tenantID, h.usd.ID, domain.AccountUpdate{Status: &frozen}, time.Now().UTC()); err != nil {
		t.Fatalf("patch frozen: %v", err)
	}
	got, _ = s.GetAccount(context.Background(), f.tenantID, h.usd.ID)
	if got.FreezeMode != domain.FreezeAll || got.FreezeReason != "" {
		t.Errorf("leaf after PATCH frozen = %+v", got)
	}
	mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Unfreeze: true, Reason: "done"})
	if !accepts(t, s, outflow(f, h.usd)) || !accepts(t, s, outflow(f, h.eur)) {
		t.Error("unfreeze must reach a leaf frozen by PATCH")
	}
}

// The #78 override relaxes a freeze of any mode on the postings it blocks, and
// an audit row is written only for those: a credit into a debits freeze
// relaxed nothing.
func TestFreezeModesWithFrozenOverride(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	h := newHolder(t, s, f, "beto")
	ctx := apiContext(t, "req-override", "api_key:ops")

	mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Mode: domain.FreezeDebits, Reason: "r"})
	payout := outflow(f, h.usd)
	payout.FrozenOverrideReason = "bank already paid payout 42"
	if _, _, err := s.CreateTransaction(ctx, payout); err != nil {
		t.Fatalf("override on a debits freeze: %v", err)
	}
	if got := overrideRows(t, s, f); len(got) != 1 || got[0] != payout.ID.String() {
		t.Errorf("override rows = %v, want the payout only", got)
	}
	deposit := inflow(f, h.usd)
	deposit.FrozenOverrideReason = "not needed, a debits freeze takes credits"
	if _, _, err := s.CreateTransaction(ctx, deposit); err != nil {
		t.Fatalf("deposit with override: %v", err)
	}
	if got := overrideRows(t, s, f); len(got) != 1 {
		t.Errorf("override rows after a credit into a debits freeze = %v, want still one", got)
	}

	mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Mode: domain.FreezeCredits, Reason: "r"})
	chargeback := inflow(f, h.eur)
	chargeback.FrozenOverrideReason = "chargeback the PSP already deducted"
	if _, _, err := s.CreateTransaction(ctx, chargeback); err != nil {
		t.Fatalf("override on a credits freeze: %v", err)
	}
	if got := overrideRows(t, s, f); len(got) != 2 {
		t.Errorf("override rows = %v, want two", got)
	}

	// Reversing a deposit is a debit: a debits freeze refuses it without the
	// override and takes it with.
	mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Unfreeze: true, Reason: "r"})
	dep, _, err := s.CreateTransaction(ctx, inflow(f, h.usd))
	if err != nil {
		t.Fatalf("deposit: %v", err)
	}
	mustFreeze(t, s, f, h.parent.ID, domain.FreezeChange{Mode: domain.FreezeDebits, Reason: "r"})
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "", "chargeback", "", nil, nil, domain.ReversalScope{}, time.Now().UTC()); !errors.Is(err, domain.ErrAccountInactive) {
		t.Errorf("reversal of a deposit under a debits freeze = %v, want ErrAccountInactive", err)
	}
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "", "chargeback", "bank deducted it", nil, nil, domain.ReversalScope{}, time.Now().UTC()); err != nil {
		t.Errorf("reversal with override: %v", err)
	}
}

// Atomicity: while payments hammer both wallets, no reader ever sees one leaf
// frozen and its sibling not, and nothing commits on either leaf once the
// freeze has returned.
func TestFreezeSubtreeIsAtomic(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	h := newHolder(t, s, f, "beto")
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

	for _, w := range []domain.Account{h.usd, h.eur, h.usd, h.eur} {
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
				_, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.cash, w, 1))
				switch {
				case err == nil:
					mu.Lock()
					landed[w.ID]++
					mu.Unlock()
				case !errors.Is(err, domain.ErrAccountInactive):
					note("payment: " + err.Error())
					return
				}
			}
		}()
	}
	for _, order := range [][2]domain.Account{{h.usd, h.eur}, {h.eur, h.usd}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				first, _ := s.GetAccount(ctx, f.tenantID, order[0].ID)
				second, _ := s.GetAccount(ctx, f.tenantID, order[1].ID)
				if first.Status == domain.AccountFrozen && second.Status != domain.AccountFrozen {
					note(order[0].Path + " frozen while " + order[1].Path + " was still " + second.Status)
				}
			}
		}()
	}

	time.Sleep(150 * time.Millisecond)
	freezeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	freezing.Store(true)
	_, err := s.FreezeSubtree(freezeCtx, f.tenantID, h.parent.ID, freezeAll("race"), time.Now().UTC())
	freezing.Store(false)
	if err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("FreezeSubtree under load: %v", err)
	}
	mu.Lock()
	after := map[uuid.UUID]int{h.usd.ID: landed[h.usd.ID], h.eur.ID: landed[h.eur.ID]}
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
			t.Errorf("%d payments committed on a leaf after the freeze returned", landed[id]-n)
		}
	}
	if after[h.usd.ID]+after[h.eur.ID] == 0 {
		t.Error("no payment landed before the freeze: the race did not run")
	}
}
