// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// staleEvents counts the ledger.movement.stale events of one movement.
func staleEvents(t *testing.T, pool *pgxpool.Pool, tenantID, movementID uuid.UUID) int {
	t.Helper()
	var n int
	err := pgxutil.WithSystemTx(context.Background(), pool, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `
			SELECT count(*) FROM outbox
			WHERE tenant_id = $1 AND topic = $2 AND envelope->'data'->>'movement_id' = $3`,
			tenantID, events.TopicMovementStale, movementID.String()).Scan(&n)
	})
	if err != nil {
		t.Fatalf("count stale events: %v", err)
	}
	return n
}

// ADR-019 §8: with stale_movement_after set, the sweeper reports each open
// movement older than it exactly once (stale_at + ledger.movement.stale + a
// system audit row); young, closed and policy-less movements are left alone,
// and the close of a stale movement carries stale_at.
func TestStaleMovementSweeper(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	old := func(key string) domain.Movement {
		m := newMovement(f, key+"-"+uuid.NewString())
		m.OpenedAt = time.Now().UTC().Add(-2 * time.Hour)
		m.LastStageAt = m.OpenedAt
		return mustOpen(t, s, m)
	}
	staleOld, closedOld := old("stale"), old("closed")
	young := mustOpen(t, s, newMovement(f, "young-"+uuid.NewString()))
	mustClose(t, s, f, closedOld, domain.MovementCancelled)

	// Off by default: nothing is reported.
	if _, err := svc.SweepStaleMovements(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n := staleEvents(t, pool, f.tenantID, staleOld.ID); n != 0 {
		t.Fatalf("stale events with the check off = %d, want 0", n)
	}

	led, err := svc.SetMovementPolicy(ctx, f.tenantID, f.ledger.ID, time.Hour)
	if err != nil || led.StaleMovementAfter != time.Hour {
		t.Fatalf("set movement policy = %v, %v", led.StaleMovementAfter, err)
	}
	if got, err := s.GetLedger(ctx, f.tenantID, f.ledger.ID); err != nil || got.StaleMovementAfter != time.Hour {
		t.Fatalf("ledger stale_movement_after = %v, %v; want 1h", got.StaleMovementAfter, err)
	}
	for range 2 {
		if _, err := svc.SweepStaleMovements(ctx); err != nil {
			t.Fatalf("sweep: %v", err)
		}
	}
	for _, c := range []struct {
		m    domain.Movement
		want int
	}{{staleOld, 1}, {closedOld, 0}, {young, 0}} {
		if n := staleEvents(t, pool, f.tenantID, c.m.ID); n != c.want {
			t.Errorf("movement %s: stale events after two sweeps = %d, want %d", c.m.IdempotencyKey, n, c.want)
		}
	}
	got, err := s.GetMovement(ctx, f.tenantID, staleOld.ID)
	if err != nil || got.StaleAt == nil {
		t.Fatalf("stale movement stale_at = %v, %v; want set", got.StaleAt, err)
	}
	var ev app.MovementStaleEvent
	if !lastEvent(t, pool, f.tenantID, events.TopicMovementStale, &ev) ||
		ev.MovementID != staleOld.ID || ev.StaleAfterSeconds != 3600 || ev.Status != string(domain.MovementOpen) {
		t.Errorf("stale event = %+v", ev)
	}
	var actor string
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT actor FROM audit_log WHERE action = 'movement.stale' AND resource_id = $1`,
			staleOld.ID.String()).Scan(&actor)
	}); err != nil || actor != "system" {
		t.Errorf("movement.stale audit actor = %q, %v; want system", actor, err)
	}

	mustClose(t, s, f, staleOld, domain.MovementFailed)
	var closed app.MovementClosedEvent
	if !lastEvent(t, pool, f.tenantID, events.TopicMovementClosed, &closed) || closed.StaleAt == nil {
		t.Errorf("close of a stale movement: stale_at = %v, want set", closed.StaleAt)
	}

	// Turning the check off stops new reports.
	if _, err := svc.SetMovementPolicy(ctx, f.tenantID, f.ledger.ID, 0); err != nil {
		t.Fatalf("turn the check off: %v", err)
	}
	later := old("later")
	if _, err := svc.SweepStaleMovements(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n := staleEvents(t, pool, f.tenantID, later.ID); n != 0 {
		t.Errorf("stale events with the check turned off = %d, want 0", n)
	}
}
