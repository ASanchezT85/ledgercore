// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// 6.23: provider positions per ledger and a consolidated trial balance that
// takes the due accounts of ledger transfers out.
func TestProviderPositionsPerLedgerAndConsolidatedTrialBalance(t *testing.T) {
	s, _ := newTestStore(t)
	f := newTransferFixture(t, s)
	ctx := context.Background()

	// banco_x exists in both ledgers: 3000 owed to us in a, 700 in b.
	for _, p := range []struct {
		f     fixture
		units int64
	}{{f.a, 3000}, {f.b, 700}} {
		prov := mustAccount(t, s, p.f, "assets:provider:banco_x")
		if _, _, err := s.CreateTransaction(ctx, move(p.f, domain.TransactionPosted, prov, p.f.wallet, p.units)); err != nil {
			t.Fatalf("fund provider: %v", err)
		}
	}
	net := func(ledger uuid.UUID) int64 {
		got, err := f.svc.ProviderPositions(ctx, f.a.tenantID, ledger)
		if err != nil {
			t.Fatalf("positions: %v", err)
		}
		if len(got) != 1 || got[0].Provider != "banco_x" || len(got[0].Positions) != 1 {
			t.Fatalf("positions = %+v", got)
		}
		return got[0].Positions[0].Net
	}
	if a, b, all := net(f.a.ledger.ID), net(f.b.ledger.ID), net(uuid.Nil); a != 3000 || b != 700 || all != 3700 {
		t.Errorf("net a=%d b=%d consolidated=%d, want 3000, 700, 3700", a, b, all)
	}
	if _, err := f.svc.ProviderPositions(ctx, f.a.tenantID, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown ledger = %v, want ErrNotFound", err)
	}

	if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("cons-1", 10000, 10000)); err != nil {
		t.Fatalf("transfer: %v", err)
	}
	ids := []uuid.UUID{f.a.ledger.ID, f.b.ledger.ID}
	tb, err := f.svc.ConsolidatedTrialBalance(ctx, f.a.tenantID, ids, nil, nil)
	if err != nil {
		t.Fatalf("consolidated: %v", err)
	}
	if len(tb.Eliminated) != 2 {
		t.Errorf("eliminated = %+v, want the two due accounts", tb.Eliminated)
	}
	for _, r := range tb.Rows {
		if r.AccountID == f.dueFromB.ID || r.AccountID == f.dueToA.ID {
			t.Errorf("due account %s is still in rows", r.AccountName)
		}
	}
	if len(tb.Totals) != 1 || !tb.Totals[0].Balanced {
		t.Errorf("totals = %+v, want one balanced USD total", tb.Totals)
	}
	// Without the other side the due account stays out but the total shows it.
	if _, err := f.svc.ConsolidatedTrialBalance(ctx, f.a.tenantID, ids[:1], nil, nil); !errors.Is(err, app.ErrValidation) {
		t.Errorf("one ledger = %v, want ErrValidation", err)
	}
}
