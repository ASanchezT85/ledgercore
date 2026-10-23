// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// depositAt posts the fixture deposit (97% to the wallet) with the given
// effective_at, so the tests do not depend on the clock.
func depositAt(t *testing.T, s *Store, f fixture, key string, amount int64, at time.Time) {
	t.Helper()
	tx := postedTx(f, key, amount)
	tx.EffectiveAt = at
	if _, _, err := s.CreateTransaction(context.Background(), tx); err != nil {
		t.Fatalf("deposit %s: %v", key, err)
	}
}

func coverageAt(t *testing.T, s *Store, f fixture, asOf *time.Time) []domain.CoverageRow {
	t.Helper()
	rows, err := s.Coverage(context.Background(), f.tenantID, f.ledger.ID, asOf)
	if err != nil {
		t.Fatalf("coverage as_of %v: %v", asOf, err)
	}
	return rows
}

func TestCoverageAsOf(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	now := time.Now().UTC()
	depositAt(t, s, f, "asof-1", 10_000, now.Add(-3*time.Hour)) // wallet owed 9700
	depositAt(t, s, f, "asof-2", 1_000, now.Add(-1*time.Hour))  // wallet owed 970 more

	before, between, after := now.Add(-4*time.Hour), now.Add(-2*time.Hour), now
	if rows := coverageAt(t, s, f, &before); len(rows) != 0 {
		t.Errorf("before any deposit = %+v, want no rows", rows)
	}
	if rows := coverageAt(t, s, f, &between); len(rows) != 1 || rows[0] != (domain.CoverageRow{Asset: "USD", Liabilities: 9_700}) {
		t.Errorf("between the deposits = %+v, want 9700 owed", rows)
	}
	live, atNow := coverageAt(t, s, f, nil), coverageAt(t, s, f, &after)
	if len(atNow) != 1 || len(live) != 1 || atNow[0] != (domain.CoverageRow{Asset: "USD", Liabilities: 10_670}) || atNow[0] != live[0] {
		t.Errorf("after both = %+v, live = %+v, want 10670 owed and equal", atNow, live)
	}
}

// Reclassifying an account later must not rewrite a report for an earlier
// date: the fund_class in force at as_of is the one used (6.33).
func TestCoverageAsOfUsesTheFundClassInForce(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	now := time.Now().UTC()
	depositAt(t, s, f, "fc-1", 10_000, now.Add(-3*time.Hour))
	reportDate := now.Add(-1 * time.Hour)

	original := coverageAt(t, s, f, &reportDate)
	if len(original) != 1 || original[0] != (domain.CoverageRow{Asset: "USD", Liabilities: 9_700}) || original[0].Shortfall() != 9_700 {
		t.Fatalf("original report = %+v", original)
	}

	setClass := func(c domain.FundClass) {
		t.Helper()
		if _, err := s.UpdateAccount(apiContext(t, "req-fc-"+string(c), "api_key:"+uuid.NewString()), f.tenantID, f.cash.ID,
			domain.AccountUpdate{FundClass: &c}, time.Now().UTC()); err != nil {
			t.Fatalf("set fund class %s: %v", c, err)
		}
	}
	setClass(domain.FundCustomer) // cash now backs the customers
	setClass(domain.FundOwn)      // ...is taken back
	setClass(domain.FundCustomer) // ...and assigned again

	var changes []time.Time
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "account.update" {
			changes = append(changes, e.OccurredAt)
		}
	}
	if len(changes) != 3 {
		t.Fatalf("audited changes = %d, want 3", len(changes))
	}

	if got := coverageAt(t, s, f, &reportDate); len(got) != 1 || got[0] != original[0] {
		t.Errorf("the past report changed after reclassifying: %+v, was %+v", got, original)
	}
	if today := coverageAt(t, s, f, nil); len(today) != 1 || today[0].Assets != 10_000 {
		t.Errorf("today's report = %+v, want the new class applied", today)
	}
	// Each change counts from its own instant: customer, own, customer.
	for i, wantAssets := range []int64{10_000, 0, 10_000} {
		at := changes[i]
		if got := coverageAt(t, s, f, &at); len(got) != 1 || got[0].Assets != wantAssets {
			t.Errorf("as_of change %d = %+v, want assets %d", i+1, got, wantAssets)
		}
	}
	// The postings are old but the class history is not: just before the first
	// change, cash was still own.
	justBefore := changes[0].Add(-time.Millisecond)
	if got := coverageAt(t, s, f, &justBefore); len(got) != 1 || got[0].Assets != 0 {
		t.Errorf("just before the first change = %+v, want assets 0", got)
	}
}

func TestCoverageSnapshots(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := apiContext(t, "req-snapshot", "api_key:"+uuid.NewString())
	now := time.Now().UTC()
	depositAt(t, s, f, "snap-1", 10_000, now.Add(-3*time.Hour))
	asOf := now.Add(-1 * time.Hour).Truncate(time.Microsecond) // the precision timestamptz keeps

	first, err := s.CreateCoverageSnapshot(ctx, f.tenantID, f.ledger.ID, asOf, now)
	if err != nil {
		t.Fatalf("create snapshot: %v", err)
	}
	got, err := s.GetCoverageSnapshot(context.Background(), f.tenantID, first.ID)
	if err != nil || got.Report != first.Report || string(got.Hash) != string(first.Hash) || !got.AsOf.Equal(asOf) || !strings.HasPrefix(got.TakenBy, "api_key:") {
		t.Fatalf("get = %+v (%v), want what was created", got, err)
	}
	if sum := sha256.Sum256([]byte(got.Report)); string(sum[:]) != string(got.Hash) {
		t.Fatal("stored hash is not sha256 of the stored report")
	}
	rows, err := got.Rows()
	if err != nil || len(rows) != 1 || rows[0] != (domain.CoverageRow{Asset: "USD", Liabilities: 9_700}) {
		t.Fatalf("snapshot rows = %+v (%v)", rows, err)
	}

	// Reclassifying afterwards and taking the same date again gives the same
	// report, hence the same hash: the photo of that date does not move.
	customer := domain.FundCustomer
	if _, err := s.UpdateAccount(ctx, f.tenantID, f.cash.ID, domain.AccountUpdate{FundClass: &customer}, time.Now().UTC()); err != nil {
		t.Fatalf("reclassify: %v", err)
	}
	second, err := s.CreateCoverageSnapshot(ctx, f.tenantID, f.ledger.ID, asOf, time.Now().UTC())
	if err != nil {
		t.Fatalf("second snapshot: %v", err)
	}
	if second.ID == first.ID || string(second.Hash) != string(first.Hash) {
		t.Fatalf("second = %x, first = %x: want a new row with the same hash", second.Hash, first.Hash)
	}

	// A database-level guard: no UPDATE, no DELETE, whoever asks.
	exec := func(sql string) error {
		return pgxutil.WithTenantTx(context.Background(), pool, f.tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), sql)
			return err
		})
	}
	for name, sql := range map[string]string{
		"update report": `UPDATE coverage_snapshots SET report = '{}'`,
		"update hash":   `UPDATE coverage_snapshots SET snapshot_hash = '\x00'`,
		"delete":        `DELETE FROM coverage_snapshots`,
	} {
		if err := exec(sql); err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Errorf("%s: err = %v, want the immutable-row guard", name, err)
		}
	}

	// Newest first; the anchor takes the latest per ledger.
	list, err := s.ListCoverageSnapshots(context.Background(), f.tenantID, f.ledger.ID, app.Page{})
	if err != nil || len(list) != 2 || list[0].ID != second.ID || list[1].ID != first.ID {
		t.Fatalf("list = %+v (%v), want [second, first]", list, err)
	}
	latest, err := s.LatestCoverageSnapshots(context.Background(), f.tenantID)
	if err != nil || len(latest) != 1 || latest[0].ID != second.ID {
		t.Fatalf("latest = %+v (%v), want only the second", latest, err)
	}

	if _, err := s.CreateCoverageSnapshot(ctx, f.tenantID, uuid.New(), asOf, now); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("snapshot of an unknown ledger: err = %v, want not found", err)
	}
	if _, err := s.GetCoverageSnapshot(context.Background(), f.tenantID, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("get unknown snapshot: err = %v, want not found", err)
	}
	if _, err := s.GetCoverageSnapshot(context.Background(), uuid.New(), first.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("get another tenant's snapshot: err = %v, want not found", err)
	}
}
