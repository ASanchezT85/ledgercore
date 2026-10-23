// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// 6.7: a parent account's statement and entries cover its subtree, and
// transactions, statements and entries filter by account and exact metadata.
func TestHistoryByParentAccountAndMetadata(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s) // wallet is customer:c1:wallet
	ctx := context.Background()

	holder := domain.Account{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
		Name: "customer:c1", Path: "customer:c1", Type: domain.AccountLiability,
		NormalBalance: domain.NormalCredit, Status: "active", CreatedAt: time.Now().UTC(),
	}
	if _, err := s.CreateAccount(ctx, holder); err != nil {
		t.Fatalf("create holder: %v", err)
	}

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i, spec := range []struct {
		key, order string
		amount     int64
	}{{"h-1", "A", 10000}, {"h-2", "B", 5000}, {"h-3", "", 2000}} {
		tx := txAt(f, spec.key, spec.amount, base.Add(time.Duration(i)*time.Hour))
		tx.CreatedAt = tx.CreatedAt.Add(time.Duration(i) * time.Millisecond)
		if spec.order != "" {
			tx.Metadata = map[string]string{"order": spec.order}
		}
		if _, _, err := s.CreateTransaction(ctx, tx); err != nil {
			t.Fatalf("create %s: %v", spec.key, err)
		}
	}
	from, to := base.Add(-time.Hour), base.Add(24*time.Hour)
	order := func(v string) *app.MetadataMatch { return &app.MetadataMatch{Key: "order", Value: v} }

	// Parent statement = wallet statement (97% of each deposit).
	st, err := s.Statement(ctx, f.tenantID, holder.ID, from, to, nil, app.Page{Limit: 100})
	if err != nil {
		t.Fatalf("parent statement: %v", err)
	}
	if len(st.Entries) != 3 || len(st.Closing) != 1 || st.Closing[0].Units != 9700+4850+1940 {
		t.Fatalf("parent statement = %d entries, closing %+v, want 3 / 16490", len(st.Entries), st.Closing)
	}
	for _, e := range st.Entries {
		if e.AccountID != f.wallet.ID || e.AccountPath != f.wallet.Path {
			t.Errorf("entry hit %s (%s), want the wallet leaf", e.AccountPath, e.AccountID)
		}
	}

	// Metadata narrows opening, entries and closing: the balance of one order.
	st, err = s.Statement(ctx, f.tenantID, holder.ID, from, to, order("A"), app.Page{Limit: 100})
	if err != nil {
		t.Fatalf("statement by order: %v", err)
	}
	if len(st.Entries) != 1 || st.Closing[0].Units != 9700 {
		t.Fatalf("order A statement = %d entries, closing %+v, want 1 / 9700", len(st.Entries), st.Closing)
	}

	// Entries of the parent, with and without the filter.
	for _, c := range []struct {
		meta *app.MetadataMatch
		want int
	}{{nil, 3}, {order("B"), 1}, {order("Z"), 0}} {
		got, err := s.ListEntries(ctx, f.tenantID, holder.ID, "", c.meta, app.Page{Limit: 100})
		if err != nil || len(got) != c.want {
			t.Fatalf("entries meta=%v = %d, %v; want %d", c.meta, len(got), err, c.want)
		}
	}

	// Transactions by account (parent and leaf alike) and by metadata.
	byAcct := func(id uuid.UUID, m *app.MetadataMatch, p app.Page) []domain.Transaction {
		t.Helper()
		got, err := s.ListTransactions(ctx, f.tenantID, app.TransactionFilter{AccountID: &id, Metadata: m}, p)
		if err != nil {
			t.Fatalf("list by account: %v", err)
		}
		return got
	}
	if n := len(byAcct(holder.ID, nil, app.Page{Limit: 100})); n != 3 {
		t.Errorf("by parent = %d, want 3", n)
	}
	if n := len(byAcct(f.wallet.ID, nil, app.Page{Limit: 100})); n != 3 {
		t.Errorf("by leaf = %d, want 3", n)
	}
	if got := byAcct(holder.ID, order("B"), app.Page{Limit: 100}); len(got) != 1 || got[0].Metadata["order"] != "B" {
		t.Errorf("by parent+order B = %+v", got)
	}
	if n := len(byAcct(f.fees.ID, order("A"), app.Page{Limit: 100})); n != 1 {
		t.Errorf("fees+order A = %d, want 1", n)
	}
	only, err := s.ListTransactions(ctx, f.tenantID, app.TransactionFilter{Metadata: order("A")}, app.Page{Limit: 100})
	if err != nil || len(only) != 1 {
		t.Fatalf("metadata only = %d, %v; want 1", len(only), err)
	}

	// Keyset pagination stays consistent under the account filter.
	p1 := byAcct(holder.ID, nil, app.Page{Limit: 2})
	if len(p1) != 2 {
		t.Fatalf("page 1 = %d, want 2", len(p1))
	}
	p2 := byAcct(holder.ID, nil, app.Page{Limit: 2, Cursor: httpx.Cursor{CreatedAt: p1[1].CreatedAt, ID: p1[1].ID}})
	if len(p2) != 1 || p2[0].ID == p1[0].ID || p2[0].ID == p1[1].ID {
		t.Errorf("page 2 = %+v, want the one remaining transaction", p2)
	}

	// Another tenant cannot see the account, so it cannot filter by it.
	_, err = s.ListTransactions(ctx, uuid.New(), app.TransactionFilter{AccountID: &holder.ID}, app.Page{Limit: 10})
	if !errors.Is(err, app.ErrNotFound) {
		t.Errorf("foreign tenant filter err = %v, want ErrNotFound", err)
	}
}
