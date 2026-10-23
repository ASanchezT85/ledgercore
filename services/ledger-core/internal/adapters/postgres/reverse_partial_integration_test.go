// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// A partial chargeback keeps the reverses link and leaves the original posted;
// the rest closes it; reversing a partial (dispute won) gives the money back
// and the effective state follows (6.12).
func TestPartialReversal(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := apiContext(t, "req-partial-reverse", "api_key:partial-reverse")
	now := time.Now().UTC()
	reverse := func(id uuid.UUID, key string, scope domain.ReversalScope) (domain.Transaction, error) {
		rev, _, err := s.ReverseTransaction(ctx, f.tenantID, id, key, "chargeback", "", nil, nil, scope, now)
		return rev, err
	}
	amount := func(u int64) *money.Amount { return &money.Amount{Asset: "USD", Units: u} }
	effective := func(id uuid.UUID) domain.ReversalState {
		t.Helper()
		got, err := s.GetTransaction(context.Background(), f.tenantID, id)
		if err != nil || got.Reversal == nil {
			t.Fatalf("get %s: %v (reversal %v)", id, err, got.Reversal)
		}
		return *got.Reversal
	}

	dep := postedTx(f, "dep-partial", 10000)
	if _, _, err := s.CreateTransaction(ctx, dep); err != nil {
		t.Fatalf("deposit: %v", err)
	}

	// A partial reversal needs its own key: the default names only the original.
	if _, err := reverse(dep.ID, "", domain.ReversalScope{Amount: amount(4000)}); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("partial without key = %v, want ErrValidation", err)
	}
	r1, err := reverse(dep.ID, "cb-1", domain.ReversalScope{Amount: amount(4000)})
	if err != nil || r1.ReversesID == nil || *r1.ReversesID != dep.ID {
		t.Fatalf("partial reversal = (%+v, %v), want linked to the deposit", r1.ReversesID, err)
	}
	if ev := lastTransactionReversed(t, pool, f.tenantID); !ev.Partial || ev.Amount != "4000" || ev.Asset != "USD" {
		t.Errorf("event = %+v, want partial 4000 USD", ev)
	}
	got, _ := s.GetTransaction(context.Background(), f.tenantID, dep.ID)
	if got.Status != domain.TransactionPosted || got.ReversedByID != nil {
		t.Errorf("original after partial = %s (reversed_by %v), want posted", got.Status, got.ReversedByID)
	}
	if st := effective(dep.ID); st.EffectiveStatus != domain.TransactionPartiallyReversed || st.ReversedUnits != 4000 {
		t.Errorf("effective after partial = %+v", st)
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.PostedCredits-b.PostedDebits != 9700-3880 {
		t.Errorf("wallet after partial = %d, want %d", b.PostedCredits-b.PostedDebits, 9700-3880)
	}

	// More than the rest is refused; a full reversal now would be too.
	if _, err := reverse(dep.ID, "cb-over", domain.ReversalScope{Amount: amount(6001)}); !errors.Is(err, app.ErrInvalidState) {
		t.Errorf("over-reversal = %v, want ErrInvalidState", err)
	}
	if _, err := reverse(dep.ID, "cb-full", domain.ReversalScope{}); !errors.Is(err, app.ErrInvalidState) {
		t.Errorf("full after partial = %v, want ErrInvalidState", err)
	}

	// The rest, charged to another account of the same holder.
	other := domain.Account{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
		Name: "customer:c1:reserve", Path: "customer:c1:reserve", Type: domain.AccountLiability,
		NormalBalance: domain.NormalCredit, Status: "active", CreatedAt: now}
	if _, err := s.CreateAccount(context.Background(), other); err != nil {
		t.Fatalf("create account: %v", err)
	}
	fund := postedTx(f, "fund-reserve", 6000)
	fund.Postings = []domain.Posting{
		{ID: uuid.New(), AccountID: f.cash.ID, Direction: domain.DirectionDebit, Amount: *amount(6000)},
		{ID: uuid.New(), AccountID: other.ID, Direction: domain.DirectionCredit, Amount: *amount(6000)},
	}
	if _, _, err := s.CreateTransaction(ctx, fund); err != nil {
		t.Fatalf("fund reserve: %v", err)
	}
	r2, err := reverse(dep.ID, "cb-2", domain.ReversalScope{Amount: amount(6000),
		AccountOverrides: map[uuid.UUID]uuid.UUID{f.wallet.ID: other.ID}})
	if err != nil {
		t.Fatalf("closing partial: %v", err)
	}
	got, _ = s.GetTransaction(context.Background(), f.tenantID, dep.ID)
	if got.Status != domain.TransactionReversed || got.ReversedByID == nil || *got.ReversedByID != r2.ID {
		t.Errorf("original after the rest = %s (reversed_by %v), want reversed by %s", got.Status, got.ReversedByID, r2.ID)
	}
	if b := balanceFor(t, s, f.tenantID, other.ID, "USD"); b.PostedCredits-b.PostedDebits != 180 {
		t.Errorf("reserve = %d, want 6000-5820", b.PostedCredits-b.PostedDebits)
	}

	// Dispute won on the first chargeback: the original is still stored as
	// reversed, but effectively only 6000 of it is.
	if _, err := reverse(r1.ID, "won-1", domain.ReversalScope{}); err != nil {
		t.Fatalf("reverse the reversal: %v", err)
	}
	if st := effective(dep.ID); st.EffectiveStatus != domain.TransactionPartiallyReversed || st.ReversedUnits != 6000 {
		t.Errorf("effective after dispute won = %+v, want partially_reversed 6000", st)
	}
	// A reversal is only reversed in full.
	if _, err := reverse(r2.ID, "won-2", domain.ReversalScope{Amount: amount(10)}); !errors.Is(err, app.ErrValidation) {
		t.Errorf("partial reversal of a reversal = %v, want ErrValidation", err)
	}
	if _, breaks, err := s.VerifyChain(context.Background(), f.tenantID, f.ledger.ID); err != nil || len(breaks) != 0 {
		t.Fatalf("verify chain: %v, breaks %+v", err, breaks)
	}
}

// A full reversal reversed back (dispute won) leaves the original "reversed"
// in status and "posted" in effect.
func TestReversedReversalEffectiveState(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := apiContext(t, "req-reverse-won", "api_key:reverse-won")
	now := time.Now().UTC()
	dep := postedTx(f, "dep-won", 10000)
	if _, _, err := s.CreateTransaction(ctx, dep); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	rev, _, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "", "chargeback", "", nil, nil, domain.ReversalScope{}, now)
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	got, _ := s.GetTransaction(context.Background(), f.tenantID, dep.ID)
	if got.Reversal == nil || got.Reversal.EffectiveStatus != domain.TransactionReversed {
		t.Fatalf("effective after full reversal = %+v", got.Reversal)
	}
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, rev.ID, "", "dispute won", "", nil, nil, domain.ReversalScope{}, now); err != nil {
		t.Fatalf("reverse the reversal: %v", err)
	}
	got, _ = s.GetTransaction(context.Background(), f.tenantID, dep.ID)
	if got.Status != domain.TransactionReversed || got.Reversal.EffectiveStatus != domain.TransactionPosted || got.Reversal.ReversedUnits != 0 {
		t.Errorf("original after dispute won = %s / %+v, want reversed / effectively posted", got.Status, got.Reversal)
	}
}
