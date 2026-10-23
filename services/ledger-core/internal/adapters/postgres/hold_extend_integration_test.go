// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// 6.10: ExtendHold moves expires_at forward in place. The reservation does not
// change (no availability check, no second hold), a repeat is a replay that
// writes nothing, going back is refused, and a settled or expired hold cannot
// be extended.
func TestExtendHold(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	mustWrite(t, s, postedTx(f, "fund-"+uuid.NewString(), 10000))
	exp := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	h, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{
		AccountID: f.wallet.ID, IdempotencyKey: "ext-" + uuid.NewString(),
		Amount: money.Amount{Asset: "USD", Units: 9000}, ExpiresAt: &exp})
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	held := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD").Held

	later := exp.Add(48 * time.Hour)
	got, replayed, err := svc.ExtendHold(ctx, f.tenantID, h.ID, later)
	if err != nil || replayed || !got.ExpiresAt.Equal(later) || got.Status != domain.HoldActive {
		t.Fatalf("extend = (%+v, %v, %v)", got, replayed, err)
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.Held != held {
		t.Errorf("held = %d, want %d: the reservation is the same", b.Held, held)
	}
	if _, replayed, err = svc.ExtendHold(ctx, f.tenantID, h.ID, later); err != nil || !replayed {
		t.Errorf("same expires_at = (%v, %v), want a replay", replayed, err)
	}
	if _, _, err = svc.ExtendHold(ctx, f.tenantID, h.ID, exp.Add(time.Minute)); !errors.Is(err, app.ErrValidation) {
		t.Errorf("going back = %v, want validation", err)
	}
	if n := countOutbox(t, pool, f.tenantID, events.TopicHoldExtended); n != 1 {
		t.Errorf("hold.extended events = %d, want 1 (replay and refusal write none)", n)
	}
	rows := 0
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "hold.extend" && e.ResourceID == h.ID.String() {
			rows++
		}
	}
	if rows != 1 {
		t.Errorf("hold.extend audit rows = %d, want 1", rows)
	}

	// The extended hold still captures; a captured one cannot be extended.
	if _, err := svc.CaptureHold(ctx, f.tenantID, h.ID, app.CaptureHoldInput{}); err != nil {
		t.Fatalf("capture: %v", err)
	}
	if _, _, err = svc.ExtendHold(ctx, f.tenantID, h.ID, later.Add(time.Hour)); !errors.Is(err, app.ErrInvalidState) {
		t.Errorf("extend captured = %v, want invalid state", err)
	}

	// A hold already due is expired by the attempt and cannot be revived.
	due, _, err := s.CreateHold(ctx, holdExpiring(f, "ext-due", 100, time.Now().UTC().Add(-time.Second)))
	if err != nil {
		t.Fatalf("due hold: %v", err)
	}
	if _, _, err = svc.ExtendHold(ctx, f.tenantID, due.ID, time.Now().UTC().Add(time.Hour)); !errors.Is(err, domain.ErrHoldExpired) {
		t.Errorf("extend due = %v, want ErrHoldExpired", err)
	}
	if got := holdStatus(t, s, f.tenantID, due.ID); got != domain.HoldExpired {
		t.Errorf("due hold = %s, want expired", got)
	}
	if _, _, err = svc.ExtendHold(ctx, f.tenantID, due.ID, time.Now().UTC().Add(time.Hour)); !errors.Is(err, domain.ErrHoldExpired) {
		t.Errorf("extend expired = %v, want ErrHoldExpired", err)
	}
	if _, _, err = svc.ExtendHold(ctx, f.tenantID, h.ID, time.Now().UTC().Add(-time.Hour)); !errors.Is(err, app.ErrValidation) {
		t.Errorf("past expires_at = %v, want validation", err)
	}
	if drift, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); err != nil || len(drift) != 0 {
		t.Errorf("verify balances = (%v, %v)", drift, err)
	}
}

// A hold of a staged movement keeps its tag when extended, and the extension is
// not a stage: the movement's status and last_stage_at stay. Once the movement
// closes its holds are released, so a closed movement's hold cannot be extended.
// The custody liquidity hold (6.4) extends the same way and keeps reserving the
// provider's liquidity.
func TestExtendTaggedAndProviderHold(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	mustWrite(t, s, postedTx(f, "fund-"+uuid.NewString(), 100000))
	m := mustOpen(t, s, newMovement(f, "ext-"+uuid.NewString()))
	h, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{
		AccountID: f.wallet.ID, IdempotencyKey: "tag-" + uuid.NewString(),
		Amount: money.Amount{Asset: "USD", Units: 1000}, Movement: ref(m, domain.StageAuthorize)})
	if err != nil {
		t.Fatalf("tagged hold: %v", err)
	}
	before := movementStatus(t, s, f, m)
	got, _, err := svc.ExtendHold(ctx, f.tenantID, h.ID, h.ExpiresAt.Add(time.Hour))
	if err != nil || got.Movement == nil || *got.Movement != *h.Movement {
		t.Fatalf("extend tagged = (%+v, %v)", got, err)
	}
	after := movementStatus(t, s, f, m)
	if after.Status != before.Status || !after.LastStageAt.Equal(before.LastStageAt) {
		t.Errorf("movement moved on extend: %+v -> %+v", before, after)
	}
	if _, err := svc.CloseMovement(ctx, f.tenantID, m.ID, domain.MovementFailed); err != nil {
		t.Fatalf("close movement: %v", err)
	}
	if _, _, err := svc.ExtendHold(ctx, f.tenantID, h.ID, h.ExpiresAt.Add(2*time.Hour)); !errors.Is(err, app.ErrInvalidState) {
		t.Errorf("extend a closed movement's hold = %v, want invalid state", err)
	}

	pf := newExposureFixture(t, s)
	pctx := apiContext(t, "req-ext-provider", "api_key:"+uuid.NewString())
	ph, _, err := pf.svc.CreateProviderHold(pctx, pf.tenantID, pf.ledger.ID, "bank_x", usdHold("ext-p", 400))
	if err != nil {
		t.Fatalf("provider hold: %v", err)
	}
	if _, _, err = pf.svc.ExtendHold(pctx, pf.tenantID, ph.ID, ph.ExpiresAt.Add(time.Hour)); err != nil {
		t.Fatalf("extend provider hold: %v", err)
	}
	if _, _, err = pf.svc.CreateProviderHold(pctx, pf.tenantID, pf.ledger.ID, "bank_x", usdHold("ext-p2", 201)); !errors.Is(err, app.ErrInsufficientFunds) {
		t.Errorf("extended hold must keep reserving 400 of 600: err = %v", err)
	}
}
