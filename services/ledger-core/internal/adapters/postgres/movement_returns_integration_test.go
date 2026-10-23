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

// Staged movements, step 6 (ADR-019 §5, §6): per-movement figures, the summary
// by type, and a return movement built on a partial linked reversal (6.12).

func figuresOf(t *testing.T, s *Store, f fixture, id uuid.UUID) domain.MovementFigures {
	t.Helper()
	m, err := s.GetMovement(context.Background(), f.tenantID, id)
	if err != nil {
		t.Fatalf("get movement: %v", err)
	}
	for _, x := range m.Figures {
		if x.Asset == "USD" {
			return x
		}
	}
	return domain.MovementFigures{Asset: "USD"}
}

// The remittance of the general flow (100 USD, fee 3, spread 1.20, cost 1.50)
// is refunded in half: a return movement opens with the parent, its first
// write is a partial reversal of the parent's complete transaction, and it
// completes by paying Ana. The parent's margin nets the return; the summary
// counts each movement once, under its own type.
func TestMovementReturnAndFigures(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	mk := func(name string, typ domain.AccountType, nb domain.NormalBalance) domain.Account {
		a := domain.Account{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: name, Path: name,
			Type: typ, NormalBalance: nb, Status: "active", CreatedAt: time.Now().UTC()}
		if _, err := s.CreateAccount(ctx, a); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return a
	}
	ana := mk("holder:ana", domain.AccountLiability, domain.NormalCredit)
	thunes := mk("custody:thunes", domain.AccountAsset, domain.NormalDebit)
	feeAcc := mk("revenue:fee", domain.AccountRevenue, domain.NormalCredit)
	spread := mk("revenue:fx_spread", domain.AccountRevenue, domain.NormalCredit)
	cost := mk("expense:provider_fee", domain.AccountExpense, domain.NormalDebit)
	tr := addTransit(t, s, f, "transit:flows")
	mustWrite(t, s, leg(f, "fund-"+uuid.NewString(), nil, thunes.ID, ana.ID, 20000))

	m := mustOpen(t, s, newMovement(f, "rem-"+uuid.NewString()))
	mustWrite(t, s, leg(f, "rem-cap-"+uuid.NewString(), ref(m, domain.StageCapture), ana.ID, tr.ID, 10300))
	// A return of a movement that has not completed is refused.
	early := newMovement(f, "early-"+uuid.NewString())
	early.ParentMovementID = &m.ID
	if _, _, err := s.OpenMovement(ctx, early); !errors.Is(err, domain.ErrMovementStageInvalid) {
		t.Fatalf("return of an open movement = %v, want ErrMovementStageInvalid", err)
	}
	now := time.Now().UTC()
	p := func(acct uuid.UUID, dir domain.Direction, units int64) domain.Posting {
		return domain.Posting{ID: uuid.New(), AccountID: acct, Direction: dir, Amount: money.Amount{Asset: "USD", Units: units}}
	}
	done := mustWrite(t, s, domain.Transaction{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, IdempotencyKey: "rem-done-" + uuid.NewString(),
		Status: domain.TransactionPosted, EffectiveAt: now, PostedAt: &now, CreatedAt: now,
		Movement: &domain.MovementRef{ID: m.ID, Stage: domain.StageComplete, Close: domain.MovementCompleted},
		Postings: []domain.Posting{
			p(tr.ID, domain.DirectionDebit, 9880), p(thunes.ID, domain.DirectionCredit, 9880),
			p(tr.ID, domain.DirectionDebit, 300), p(feeAcc.ID, domain.DirectionCredit, 300),
			p(tr.ID, domain.DirectionDebit, 120), p(spread.ID, domain.DirectionCredit, 120),
			p(cost.ID, domain.DirectionDebit, 150), p(thunes.ID, domain.DirectionCredit, 150),
		},
	})
	if got := figuresOf(t, s, f, m.ID); got != (domain.MovementFigures{Asset: "USD", Revenue: 420, Cost: 150}) || got.Margin() != 270 {
		t.Fatalf("remittance figures = %+v, want revenue 420, cost 150, transit 0", got)
	}

	// The refund: half of the operation, with its fee, spread and cost.
	rm := newMovement(f, "refund-"+uuid.NewString())
	rm.Type, rm.ParentMovementID = "refund", &m.ID
	rm = mustOpen(t, s, rm)
	if rm.ParentMovementID == nil || *rm.ParentMovementID != m.ID {
		t.Fatalf("return parent = %v, want %s", rm.ParentMovementID, m.ID)
	}
	rev, _, err := s.ReverseTransaction(ctx, f.tenantID, done.ID, "refund-rev-"+uuid.NewString(), "refund", "", nil,
		ref(rm, domain.StageCapture), domain.ReversalScope{Amount: &money.Amount{Asset: "USD", Units: 5225}}, now)
	if err != nil || rev.ReversesID == nil || *rev.ReversesID != done.ID {
		t.Fatalf("partial reversal into the return = (%v, %v)", rev.ReversesID, err)
	}
	if got := figuresOf(t, s, f, rm.ID); got.Transit != 5150 {
		t.Fatalf("return transit after the reversal = %+v, want 5150", got)
	}
	pay := leg(f, "refund-pay-"+uuid.NewString(), &domain.MovementRef{ID: rm.ID, Stage: domain.StageComplete, Close: domain.MovementCompleted},
		tr.ID, ana.ID, 5150)
	mustWrite(t, s, pay)

	if got := figuresOf(t, s, f, rm.ID); got != (domain.MovementFigures{Asset: "USD", Revenue: -210, Cost: -75}) {
		t.Errorf("return figures = %+v, want revenue -210, cost -75, transit 0", got)
	}
	if got := figuresOf(t, s, f, m.ID); got != (domain.MovementFigures{Asset: "USD", Revenue: 210, Cost: 75}) || got.Margin() != 135 {
		t.Errorf("remittance figures with its return = %+v, want margin 135", got)
	}
	// A return is not returned again.
	again := newMovement(f, "again-"+uuid.NewString())
	again.ParentMovementID = &rm.ID
	if _, _, err := s.OpenMovement(ctx, again); !errors.Is(err, domain.ErrReturnParent) {
		t.Errorf("return of a return = %v, want ErrReturnParent", err)
	}
	// The list carries the figures too.
	list, err := s.ListMovements(ctx, f.tenantID, app.MovementFilter{LedgerID: &f.ledger.ID, Type: "refund"}, app.Page{Limit: 10})
	if err != nil || len(list) != 1 || len(list[0].Figures) != 1 || list[0].Figures[0].Margin() != -135 {
		t.Errorf("listed return = %+v (%v)", list, err)
	}

	rows, err := s.SummarizeMovements(ctx, f.tenantID, &f.ledger.ID, nil, nil)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	want := map[string]domain.MovementSummaryRow{
		"remittance": {Type: "remittance", Asset: "USD", Movements: 1, Revenue: 420, Cost: 150},
		"refund":     {Type: "refund", Asset: "USD", Movements: 1, Revenue: -210, Cost: -75},
	}
	if len(rows) != 2 || rows[0] != want[rows[0].Type] || rows[1] != want[rows[1].Type] {
		t.Errorf("summary = %+v, want %+v", rows, want)
	}
	future := time.Now().Add(time.Hour)
	if rows, err := s.SummarizeMovements(ctx, f.tenantID, &f.ledger.ID, &future, nil); err != nil || len(rows) != 0 {
		t.Errorf("summary from the future = %+v (%v), want none", rows, err)
	}
}

// The reduced replay (ADR-019 step 6 acceptance): many operations of mixed
// outcome share ONE transit account instead of one per order; every terminal
// movement ends with zero transit, the open ones keep theirs, and the summary
// gives the margin the operations booked.
func TestReplayOneTransitAccount(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	tr := addTransit(t, s, f, "transit:shared")
	cost := domain.Account{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: "expense:pfee", Path: "expense:pfee",
		Type: domain.AccountExpense, NormalBalance: domain.NormalDebit, Status: "active", CreatedAt: time.Now().UTC()}
	if _, err := s.CreateAccount(ctx, cost); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := func(acct uuid.UUID, dir domain.Direction, units int64) domain.Posting {
		return domain.Posting{ID: uuid.New(), AccountID: acct, Direction: dir, Amount: money.Amount{Asset: "USD", Units: units}}
	}
	var terminal, open []uuid.UUID
	var openTransit, wantRevenue, wantCost int64
	for i := 0; i < 40; i++ {
		gross, fee, pcost := int64(1000+37*i), int64(10+i), int64(i%4)
		m := mustOpen(t, s, newMovement(f, "replay-"+uuid.NewString()))
		mustWrite(t, s, capture(f, tr, "cap-"+uuid.NewString(), ref(m, domain.StageCapture), gross))
		switch i % 4 {
		case 0, 1: // completed: out to the destination, fee to revenue, cost booked
			postings := []domain.Posting{
				p(tr.ID, domain.DirectionDebit, gross-fee), p(f.wallet.ID, domain.DirectionCredit, gross-fee),
				p(tr.ID, domain.DirectionDebit, fee), p(f.fees.ID, domain.DirectionCredit, fee),
			}
			if pcost > 0 {
				postings = append(postings, p(cost.ID, domain.DirectionDebit, pcost), p(f.cash.ID, domain.DirectionCredit, pcost))
				wantCost += pcost
			}
			mustWrite(t, s, domain.Transaction{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
				IdempotencyKey: "done-" + uuid.NewString(), Status: domain.TransactionPosted, EffectiveAt: now, PostedAt: &now, CreatedAt: now,
				Movement: &domain.MovementRef{ID: m.ID, Stage: domain.StageComplete, Close: domain.MovementCompleted}, Postings: postings})
			wantRevenue += fee
			terminal = append(terminal, m.ID)
		case 2: // failed: the money goes back where it came from
			mustWrite(t, s, leg(f, "fail-"+uuid.NewString(), &domain.MovementRef{ID: m.ID, Stage: domain.StageFail, Close: domain.MovementFailed},
				tr.ID, f.cash.ID, gross))
			terminal = append(terminal, m.ID)
		case 3: // still open: its transit stays
			open = append(open, m.ID)
			openTransit += gross
		}
	}
	for _, id := range terminal {
		if got := figuresOf(t, s, f, id); got.Transit != 0 {
			t.Errorf("terminal movement %s keeps transit %d", id, got.Transit)
		}
	}
	var sum int64
	for _, id := range open {
		sum += figuresOf(t, s, f, id).Transit
	}
	if sum != openTransit || transitOf(t, s, f, tr) != openTransit {
		t.Errorf("open transit = %d by movement, %d on the account, want %d", sum, transitOf(t, s, f, tr), openTransit)
	}
	rows, err := s.SummarizeMovements(ctx, f.tenantID, &f.ledger.ID, nil, nil)
	if err != nil || len(rows) != 1 || rows[0].Movements != 30 || rows[0].Revenue != wantRevenue || rows[0].Cost != wantCost {
		t.Errorf("summary = %+v (%v), want 30 closed movements (20 completed, 10 failed), revenue %d, cost %d", rows, err, wantRevenue, wantCost)
	}
}
