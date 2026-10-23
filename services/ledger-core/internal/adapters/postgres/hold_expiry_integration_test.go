// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// holdExpiring returns a 600/500-style hold on the fixture's wallet that
// expires at expiresAt. The store takes any expires_at; the service is what
// refuses a past one, so tests can create holds that are already due.
func holdExpiring(f fixture, key string, units int64, expiresAt time.Time) domain.Hold {
	return domain.Hold{
		ID: uuid.New(), TenantID: f.tenantID, AccountID: f.wallet.ID,
		IdempotencyKey: key,
		Amount:         money.Amount{Asset: "USD", Units: units},
		Status:         domain.HoldActive,
		ExpiresAt:      expiresAt,
		CreatedAt:      time.Now().UTC().Add(-time.Hour),
	}
}

func holdStatus(t *testing.T, s *Store, tenantID, id uuid.UUID) domain.HoldStatus {
	t.Helper()
	h, err := s.GetHold(context.Background(), tenantID, id)
	if err != nil {
		t.Fatalf("get hold: %v", err)
	}
	return h.Status
}

// TestHoldSweeperExpiresDueHolds: the sweeper moves every active hold past
// expires_at to expired, frees its reservation, emits ledger.hold.expired and
// writes a system audit row, exactly once; holds not yet due are untouched and
// an expired hold can be neither captured nor released.
func TestHoldSweeperExpiresDueHolds(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "dep-exp-1", 10000)); err != nil {
		t.Fatalf("fund wallet: %v", err)
	}
	now := time.Now().UTC()
	due, _, err := s.CreateHold(ctx, holdExpiring(f, "exp-due", 600, now.Add(-time.Second)))
	if err != nil {
		t.Fatalf("create due hold: %v", err)
	}
	live, _, err := s.CreateHold(ctx, holdExpiring(f, "exp-live", 500, now.Add(time.Hour)))
	if err != nil {
		t.Fatalf("create live hold: %v", err)
	}

	n, err := app.NewService(s).SweepExpiredHolds(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n < 1 {
		t.Fatalf("sweep expired %d holds, want at least the due one", n)
	}
	if got := holdStatus(t, s, f.tenantID, due.ID); got != domain.HoldExpired {
		t.Errorf("due hold status = %s, want expired", got)
	}
	if got := holdStatus(t, s, f.tenantID, live.ID); got != domain.HoldActive {
		t.Errorf("live hold status = %s, want active", got)
	}
	wallet := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD")
	if wallet.Held != 500 {
		t.Errorf("held = %d, want 500 (only the live hold)", wallet.Held)
	}
	if got := wallet.Available(f.wallet.NormalBalance); got != 9200 {
		t.Errorf("available = %d, want 9200", got)
	}
	drift, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID)
	if err != nil || len(drift) != 0 {
		t.Errorf("verify balances = (%v, %v), want no drift", drift, err)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicHoldExpired); got != 1 {
		t.Errorf("hold.expired events = %d, want 1", got)
	}

	var expireRows []audit.Entry
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "hold.expire" {
			expireRows = append(expireRows, e)
		}
	}
	if len(expireRows) != 1 || expireRows[0].ResourceID != due.ID.String() || expireRows[0].Actor != audit.ActorSystem {
		t.Fatalf("hold.expire audit rows = %+v, want one by system for %s", expireRows, due.ID)
	}

	// Terminal: capture and release are hold_expired, and nothing moves.
	if _, err := s.CaptureHold(ctx, f.tenantID, due.ID, nil, nil, nil, time.Now().UTC()); !errors.Is(err, domain.ErrHoldExpired) {
		t.Errorf("capture expired hold = %v, want ErrHoldExpired", err)
	}
	if _, err := s.ReleaseHold(ctx, f.tenantID, due.ID, nil, time.Now().UTC()); !errors.Is(err, domain.ErrHoldExpired) {
		t.Errorf("release expired hold = %v, want ErrHoldExpired", err)
	}
	if ok, err := s.ExpireHold(ctx, f.tenantID, due.ID, time.Now().UTC()); ok || err != nil {
		t.Errorf("expire twice = (%v, %v), want (false, nil)", ok, err)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicHoldExpired); got != 1 {
		t.Errorf("hold.expired events after retries = %d, want 1", got)
	}
	if got := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD").Held; got != 500 {
		t.Errorf("held after retries = %d, want 500", got)
	}

	// The sweep's cross-tenant read is due_holds() only: the runtime role
	// without a tenant context still sees no hold.
	if roleModelProvisioned {
		var visible int
		err := pgxutil.WithSystemTx(ctx, pool, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM holds`).Scan(&visible)
		})
		if err != nil || visible != 0 {
			t.Errorf("runtime role sees %d holds without a tenant (err %v), want 0", visible, err)
		}
	}
}

// TestSettlingADueHoldExpiresIt: a capture or release that reaches a hold past
// expires_at before the sweeper does is hold_expired, and it expires the hold
// in its own transaction (funds freed, one event). Capturing it through
// hold_id on a transaction is refused and rolls back whole; the sweeper then
// expires it.
func TestSettlingADueHoldExpiresIt(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "dep-exp-2", 10000)); err != nil {
		t.Fatalf("fund wallet: %v", err)
	}
	past := time.Now().UTC().Add(-time.Minute)
	forCapture, _, err := s.CreateHold(ctx, holdExpiring(f, "exp-capture", 300, past))
	if err != nil {
		t.Fatalf("create hold: %v", err)
	}
	forRelease, _, err := s.CreateHold(ctx, holdExpiring(f, "exp-release", 200, past))
	if err != nil {
		t.Fatalf("create hold: %v", err)
	}
	forTx, _, err := s.CreateHold(ctx, holdExpiring(f, "exp-tx", 100, past))
	if err != nil {
		t.Fatalf("create hold: %v", err)
	}

	if _, err := s.CaptureHold(ctx, f.tenantID, forCapture.ID, nil, nil, nil, time.Now().UTC()); !errors.Is(err, domain.ErrHoldExpired) {
		t.Fatalf("capture due hold = %v, want ErrHoldExpired", err)
	}
	if _, err := s.ReleaseHold(ctx, f.tenantID, forRelease.ID, nil, time.Now().UTC()); !errors.Is(err, domain.ErrHoldExpired) {
		t.Fatalf("release due hold = %v, want ErrHoldExpired", err)
	}
	for _, id := range []uuid.UUID{forCapture.ID, forRelease.ID} {
		if got := holdStatus(t, s, f.tenantID, id); got != domain.HoldExpired {
			t.Errorf("hold %s status = %s, want expired", id, got)
		}
	}

	// hold_id on a payment: refused, nothing written, the hold still active.
	pay := domain.Transaction{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
		IdempotencyKey: "pay-exp-tx", Status: domain.TransactionPosted,
		EffectiveAt: time.Now().UTC(), CreatedAt: time.Now().UTC(), HoldID: &forTx.ID,
		Postings: []domain.Posting{
			{ID: uuid.New(), AccountID: f.wallet.ID, Direction: domain.DirectionDebit,
				Amount: money.Amount{Asset: "USD", Units: 100}},
			{ID: uuid.New(), AccountID: f.cash.ID, Direction: domain.DirectionCredit,
				Amount: money.Amount{Asset: "USD", Units: 100}},
		},
	}
	if _, _, err := s.CreateTransaction(ctx, pay); !errors.Is(err, domain.ErrHoldExpired) {
		t.Fatalf("payment with due hold_id = %v, want ErrHoldExpired", err)
	}
	if _, err := s.GetTransaction(ctx, f.tenantID, pay.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("refused payment exists (err %v)", err)
	}
	if got := holdStatus(t, s, f.tenantID, forTx.ID); got != domain.HoldActive {
		t.Errorf("hold_id hold status = %s, want active until swept", got)
	}
	if ok, err := s.ExpireHold(ctx, f.tenantID, forTx.ID, time.Now().UTC()); !ok || err != nil {
		t.Fatalf("expire = (%v, %v), want (true, nil)", ok, err)
	}

	if got := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD").Held; got != 0 {
		t.Errorf("held = %d, want 0", got)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicHoldExpired); got != 3 {
		t.Errorf("hold.expired events = %d, want 3", got)
	}
	for _, topic := range []string{events.TopicHoldCaptured, events.TopicHoldReleased} {
		if got := countOutbox(t, pool, f.tenantID, topic); got != 0 {
			t.Errorf("%s events = %d, want 0", topic, got)
		}
	}
	drift, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID)
	if err != nil || len(drift) != 0 {
		t.Errorf("verify balances = (%v, %v), want no drift", drift, err)
	}
}
