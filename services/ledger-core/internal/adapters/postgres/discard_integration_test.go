// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// A draft dated in a period that was hard-closed can never be posted; discard
// is its exit (ADR-009). It releases the pending balance, is audited, emits one
// event, never enters the chain and is terminal.
func TestDiscardReleasesAStuckDraft(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	base, last, _ := twoPeriods(t, s, f)

	draft := datedTx(f, "stuck-draft", base.Add(-90*time.Minute), nil)
	draft.Status, draft.PostedAt = domain.TransactionDraft, nil
	if _, _, err := s.CreateTransaction(ctx, draft); err != nil {
		t.Fatalf("draft: %v", err)
	}
	transition(t, s, f, last, domain.PeriodHardClosed)
	if _, err := s.PostTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC()); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("post stuck draft: err = %v, want ErrPeriodClosed", err)
	}

	got, err := s.DiscardTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("discard: %v", err)
	}
	if got.Status != domain.TransactionDiscarded || got.PostedAt != nil {
		t.Fatalf("discarded = %+v", got)
	}
	for _, a := range []domain.Account{f.cash, f.wallet} {
		_, bals, err := s.GetBalances(ctx, f.tenantID, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range bals {
			if b.PendingDebits != 0 || b.PendingCredits != 0 || b.PostedDebits != 0 || b.PostedCredits != 0 {
				t.Fatalf("%s balance after discard = %+v, want all zero", a.Name, b)
			}
		}
	}
	if d, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); err != nil || len(d) != 0 {
		t.Fatalf("verify after discard: %v %+v", err, d)
	}

	// Idempotent: a second discard changes nothing and emits nothing.
	if again, err := s.DiscardTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC()); err != nil || again.Status != domain.TransactionDiscarded {
		t.Fatalf("second discard: %v %+v", err, again)
	}
	if n := countOutbox(t, pool, f.tenantID, events.TopicTransactionDiscarded); n != 1 {
		t.Fatalf("discarded events = %d, want 1", n)
	}
	discards := 0
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "transaction.discard" && e.ResourceID == draft.ID.String() {
			discards++
		}
	}
	if discards != 1 {
		t.Fatalf("transaction.discard audit rows = %d, want 1", discards)
	}

	// Terminal, and never a fact.
	if _, err := s.PostTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC()); !errors.Is(err, app.ErrInvalidState) {
		t.Fatalf("post discarded: err = %v, want ErrInvalidState", err)
	}
	err = pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
		var hasLink bool
		if err := q.QueryRow(ctx, `SELECT journal_number IS NOT NULL FROM transactions WHERE id = $1`, draft.ID).Scan(&hasLink); err != nil {
			return err
		}
		if hasLink {
			t.Error("a discarded row got a journal_number")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE transactions SET status = 'draft' WHERE id = $1`,
		`UPDATE transactions SET status = 'posted', posted_at = now() WHERE id = $1`,
	} {
		err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
			_, err := q.Exec(ctx, stmt, draft.ID)
			return err
		})
		if err == nil {
			t.Fatalf("%s: the guard let a discarded row move", stmt)
		}
	}
}

func TestDiscardRefusesFacts(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	posted, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.cash, f.wallet, 100))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DiscardTransaction(ctx, f.tenantID, posted.ID, time.Now().UTC()); !errors.Is(err, app.ErrInvalidState) {
		t.Fatalf("discard posted: err = %v, want ErrInvalidState", err)
	}
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, posted.ID, "", "", "", nil, nil, domain.ReversalScope{}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DiscardTransaction(ctx, f.tenantID, posted.ID, time.Now().UTC()); !errors.Is(err, app.ErrInvalidState) {
		t.Fatalf("discard reversed: err = %v, want ErrInvalidState", err)
	}
}
