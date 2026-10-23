// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// overrideRows returns the tenant's transaction.frozen_override audit rows.
func overrideRows(t *testing.T, s *Store, f fixture) []string {
	t.Helper()
	pool := s.pool
	var out []string
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "transaction.frozen_override" {
			out = append(out, e.ResourceID)
		}
	}
	return out
}

// A payout the bank already paid must be recordable on a frozen wallet, but
// only with the override; everything else (overdraft, closed accounts) holds.
func TestFrozenOverrideRecordsPaymentOnFrozenAccount(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	subject := "api_key:override-actor"
	ctx := apiContext(t, "req-frozen-override", subject)
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil {
		t.Fatalf("fund: %v", err)
	}
	setAccountStatus(t, pool, f, f.wallet, domain.AccountFrozen)

	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 1000)); !errors.Is(err, domain.ErrAccountInactive) {
		t.Fatalf("payment on frozen wallet without override = %v, want ErrAccountInactive", err)
	}

	paid := move(f, domain.TransactionPosted, f.wallet, f.cash, 1000)
	paid.FrozenOverrideReason = "bank already paid payout 42"
	got, replayed, err := s.CreateTransaction(ctx, paid)
	if err != nil || replayed {
		t.Fatalf("payment with override = (%v, replayed=%v), want recorded", err, replayed)
	}
	if w := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); w.PostedNet(f.wallet.NormalBalance) != 9700-1000 {
		t.Errorf("wallet net = %d, want %d", w.PostedNet(f.wallet.NormalBalance), 9700-1000)
	}

	rows := auditTrail(t, pool, f.tenantID)
	last := rows[len(rows)-1]
	if last.Action != "transaction.frozen_override" || last.ResourceID != got.ID.String() || last.Actor != subject {
		t.Fatalf("audit row = (%s, %s, %s), want transaction.frozen_override on %s by %s", last.Action, last.ResourceID, last.Actor, got.ID, subject)
	}
	var after struct {
		FrozenAccounts []string `json:"frozen_accounts"`
		Reason         string   `json:"reason"`
	}
	if err := json.Unmarshal(last.After, &after); err != nil {
		t.Fatalf("decode audit after: %v", err)
	}
	if len(after.FrozenAccounts) != 1 || after.FrozenAccounts[0] != f.wallet.ID.String() || after.Reason != "bank already paid payout 42" {
		t.Errorf("audit after = %+v, want only the wallet and the reason", after)
	}

	// An idempotent replay records nothing more.
	if _, replayed, err := s.CreateTransaction(ctx, paid); err != nil || !replayed {
		t.Fatalf("replay = (%v, replayed=%v), want a replay", err, replayed)
	}
	if n := len(overrideRows(t, s, f)); n != 1 {
		t.Errorf("override audit rows after replay = %d, want 1", n)
	}

	// The override relaxes frozen only: the balance check still applies.
	tooMuch := move(f, domain.TransactionPosted, f.wallet, f.cash, 1_000_000)
	tooMuch.FrozenOverrideReason = "would overdraw"
	if _, _, err := s.CreateTransaction(ctx, tooMuch); !errors.Is(err, domain.ErrOverdraft) {
		t.Errorf("override overdrawing a wallet = %v, want ErrOverdraft", err)
	}

	// No frozen account touched: nothing was relaxed, so no new row.
	active := move(f, domain.TransactionPosted, f.cash, f.fees, 5)
	active.FrozenOverrideReason = "not needed"
	if _, _, err := s.CreateTransaction(ctx, active); err != nil {
		t.Fatalf("override on active accounts: %v", err)
	}
	if n := len(overrideRows(t, s, f)); n != 1 {
		t.Errorf("override audit rows = %d, want 1 (active accounts leave none)", n)
	}
}

func TestFrozenOverrideNeverReachesClosedAccounts(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	setAccountStatus(t, pool, f, f.fees, domain.AccountClosed)

	tx := move(f, domain.TransactionPosted, f.cash, f.fees, 5)
	tx.FrozenOverrideReason = "closed is final"
	if _, _, err := s.CreateTransaction(ctx, tx); !errors.Is(err, domain.ErrAccountInactive) {
		t.Fatalf("override on closed account = %v, want ErrAccountInactive", err)
	}
	if n := len(overrideRows(t, s, f)); n != 0 {
		t.Errorf("override audit rows = %d, want 0", n)
	}
}

// A chargeback the PSP already deducted: reverse onto a frozen wallet.
func TestFrozenOverrideReversesOntoFrozenAccount(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	subject := "api_key:override-reverse"
	ctx := apiContext(t, "req-frozen-reverse", subject)
	dep := postedTx(f, "dep-chargeback", 10000)
	if _, _, err := s.CreateTransaction(ctx, dep); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	setAccountStatus(t, pool, f, f.wallet, domain.AccountFrozen)

	now := time.Now().UTC()
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "", "chargeback", "", nil, nil, domain.ReversalScope{}, now); !errors.Is(err, domain.ErrAccountInactive) {
		t.Fatalf("reverse on frozen wallet without override = %v, want ErrAccountInactive", err)
	}
	rev, replayed, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "", "chargeback", "PSP deducted chargeback 7", nil, nil, domain.ReversalScope{}, now)
	if err != nil || replayed {
		t.Fatalf("reverse with override = (%v, replayed=%v), want recorded", err, replayed)
	}
	if w := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); w.PostedNet(f.wallet.NormalBalance) != 0 {
		t.Errorf("wallet net after chargeback = %d, want 0", w.PostedNet(f.wallet.NormalBalance))
	}

	rows := auditTrail(t, pool, f.tenantID)
	last := rows[len(rows)-1]
	if last.Action != "transaction.frozen_override" || last.ResourceID != rev.ID.String() || last.Actor != subject {
		t.Fatalf("audit row = (%s, %s, %s), want transaction.frozen_override on reversal %s", last.Action, last.ResourceID, last.Actor, rev.ID)
	}
	if got := jsonField(t, last.After, "reverses"); got != dep.ID.String() {
		t.Errorf("audit reverses = %v, want %s", got, dep.ID)
	}

	// The same key with another override reason is a different request.
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "", "chargeback", "another reason", nil, nil, domain.ReversalScope{}, now); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("replay with another override reason = %v, want ErrIdempotencyConflict", err)
	}
}
