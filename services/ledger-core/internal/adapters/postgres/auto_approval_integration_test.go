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

// TestReconciliationAutoApproval covers 6.20: a statement line dated in a
// soft-closed period is booked in one call when the ledger opted in and the
// request names its reconciliation origin; anything outside the rule still
// waits for two checkers, and the database refuses the rule's approval for a
// request the rule does not cover.
func TestReconciliationAutoApproval(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	now := time.Now().UTC().Truncate(time.Microsecond)
	cut := now.Add(-24 * time.Hour)
	p := newPeriod(t, s, f, "2026-10-a", now.Add(-20*24*time.Hour), cut)
	newPeriod(t, s, f, "2026-10-b", cut, now.Add(10*24*time.Hour))
	transition(t, s, f, p, domain.PeriodSoftClosed)
	valueDate := now.Add(-2 * 24 * time.Hour)
	ctx := apiContext(t, "req-recon", "api_key:recon")

	line := func(key, ref string) app.CreateAdjustmentRequestInput {
		return app.CreateAdjustmentRequestInput{
			LedgerID: f.ledger.ID, IdempotencyKey: key, EffectiveAt: &valueDate, AdjustsPeriodID: &p.ID,
			Description: "late statement line",
			Postings: []app.PostingInput{
				{AccountID: f.cash.ID, Direction: domain.DirectionDebit, Amount: money.Amount{Asset: "USD", Units: 3000}},
				{AccountID: f.wallet.ID, Direction: domain.DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 3000}},
			},
			Origin: &domain.AdjustmentOrigin{SourceID: uuid.New(), ExternalRef: ref},
		}
	}

	// Not opted in: the request waits for checkers like any other.
	r, _, err := svc.CreateAdjustmentRequest(ctx, f.tenantID, line("bx-1", "BX-DEP-30"))
	if err != nil || r.Status != domain.AdjustmentPending || r.AutoApproved() {
		t.Fatalf("before opt-in: status=%s auto=%v err=%v, want pending", r.Status, r.AutoApproved(), err)
	}

	if l, err := s.SetAdjustmentPolicy(context.Background(), f.tenantID, f.ledger.ID, true); err != nil || !l.AutoApproveReconciliation {
		t.Fatalf("opt in: %+v %v", l, err)
	}

	// Opted in: approved by the rule and executed in the same call.
	in := line("bx-2", "BX-DEP-31")
	r, _, err = svc.CreateAdjustmentRequest(ctx, f.tenantID, in)
	if err != nil || r.Status != domain.AdjustmentExecuted || !r.AutoApproved() || r.TransactionID == nil {
		t.Fatalf("auto-approved line: status=%s auto=%v tx=%v err=%v", r.Status, r.AutoApproved(), r.TransactionID, err)
	}
	if len(r.Approvals) != 1 || r.Approvals[0].Approver != domain.RuleApprover {
		t.Errorf("approvals = %+v, want the rule's only", r.Approvals)
	}
	tx, err := s.GetTransaction(context.Background(), f.tenantID, *r.TransactionID)
	if err != nil || !tx.EffectiveAt.Equal(valueDate.Truncate(time.Microsecond)) || tx.AdjustsPeriodID == nil || *tx.AdjustsPeriodID != p.ID {
		t.Fatalf("booked transaction = %+v %v; want dated at the value date, adjusting the period", tx, err)
	}
	// A replay returns the executed request; the same line under another key
	// is a conflict.
	if again, replayed, err := svc.CreateAdjustmentRequest(ctx, f.tenantID, in); err != nil || !replayed || again.ID != r.ID {
		t.Fatalf("replay: id=%s replayed=%v err=%v", again.ID, replayed, err)
	}
	dup := line("bx-3", "BX-DEP-31")
	dup.Origin.SourceID = in.Origin.SourceID
	if _, _, err := svc.CreateAdjustmentRequest(ctx, f.tenantID, dup); err == nil {
		t.Fatal("the same statement line booked twice: want an error")
	}

	// Without an origin, the rule does not apply.
	plain := line("bx-4", "")
	plain.Origin = nil
	if r, _, err := svc.CreateAdjustmentRequest(ctx, f.tenantID, plain); err != nil || r.Status != domain.AdjustmentPending {
		t.Fatalf("no origin: status=%s err=%v, want pending", r.Status, err)
	}

	// Nobody approves under the rule's name.
	pending, _, _ := svc.CreateAdjustmentRequest(ctx, f.tenantID, func() app.CreateAdjustmentRequestInput {
		i := line("bx-5", "BX-DEP-35")
		i.Origin = nil
		return i
	}())
	if _, err := s.ApproveAdjustmentRequest(context.Background(), f.tenantID, pending.ID, domain.RuleApprover,
		pending.RequestHash, now); !errors.Is(err, domain.ErrSelfApproval) {
		t.Fatalf("approve as the rule: err = %v, want ErrSelfApproval", err)
	}
	// Nor can a direct writer: the database checks the rule's conditions.
	err = execSQL(pool, f.tenantID, `
		INSERT INTO adjustment_approvals (request_id, tenant_id, request_hash, maker, approver)
		VALUES ($1, $2, $3, $4, 'system:reconciliation_rule')`,
		pending.ID, f.tenantID, pending.RequestHash, pending.Maker)
	if err == nil {
		t.Fatalf("rule approval of a request without origin: err = %v, want refused", err)
	}

	// Hard close: nothing more is dated in the period, rule or not.
	if _, _, err := s.TransitionPeriod(context.Background(), f.tenantID, p.ID,
		domain.PeriodTransition{To: domain.PeriodHardClosed, Force: true, Reason: "test"}, now); err != nil {
		t.Fatalf("hard close: %v", err)
	}
	if _, _, err := svc.CreateAdjustmentRequest(ctx, f.tenantID, line("bx-6", "BX-DEP-36")); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("line into a hard-closed period: err = %v, want ErrPeriodClosed", err)
	}
}

func TestAutoApproves(t *testing.T) {
	pid := uuid.New()
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	soft := &domain.AccountingPeriod{ID: pid, StartsAt: start, EndsAt: start.AddDate(0, 1, 0), Status: domain.PeriodSoftClosed}
	r := domain.AdjustmentRequest{EffectiveAt: start.Add(time.Hour), AdjustsPeriodID: &pid,
		Origin: &domain.AdjustmentOrigin{SourceID: uuid.New(), ExternalRef: "x"}}
	if !domain.AutoApproves(true, soft, r) {
		t.Fatal("covered request not approved")
	}
	hard := *soft
	hard.Status = domain.PeriodHardClosed
	open := *soft
	open.Status = domain.PeriodOpen
	noOrigin := r
	noOrigin.Origin = nil
	other := uuid.New()
	elsewhere := r
	elsewhere.AdjustsPeriodID = &other
	for name, c := range map[string]struct {
		in bool
		p  *domain.AccountingPeriod
		r  domain.AdjustmentRequest
	}{
		"not opted in": {false, soft, r}, "hard closed": {true, &hard, r}, "open": {true, &open, r},
		"no period": {true, nil, r}, "no origin": {true, soft, noOrigin}, "adjusts another period": {true, soft, elsewhere},
	} {
		if domain.AutoApproves(c.in, c.p, c.r) {
			t.Errorf("%s: approved, want not", name)
		}
	}
}
