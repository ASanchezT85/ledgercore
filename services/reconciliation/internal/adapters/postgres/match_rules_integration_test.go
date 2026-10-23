// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/adapters/purge"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// TestMatchRulesVersionedAndAggregate covers ADR-010 end to end: rule
// versions, a 1:N batch by metadata, an N:1 split, entries never reused by a
// later run, the immutability trigger and the purge order.
func TestMatchRulesVersionedAndAggregate(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID := uuid.New()
	bank, other := uuid.New(), uuid.New()

	src, err := svc.CreateSource(ctx, tenantID, "rules-"+uuid.NewString(), domain.SourceBank)
	if err != nil {
		t.Fatalf("source: %v", err)
	}

	// Mirror: three captures of settlement S-9 (both legs) and one payout.
	now := time.Now().UTC()
	var mirror []domain.MirrorEntry
	for i, amt := range []int64{1000, 2500, 500} {
		txID := uuid.New()
		ref := "cap-" + uuid.NewString()
		meta := map[string]string{"settlement_id": "S-9"}
		mirror = append(mirror,
			domain.MirrorEntry{ID: uuid.New(), TenantID: tenantID, TransactionID: txID, AccountID: bank,
				Direction: domain.DirectionDebit, Amount: amt, Asset: "USD", Reference: ref, Metadata: meta, PostedAt: now.Add(time.Duration(i) * time.Second)},
			domain.MirrorEntry{ID: uuid.New(), TenantID: tenantID, TransactionID: txID, AccountID: other,
				Direction: domain.DirectionCredit, Amount: amt, Asset: "USD", Reference: ref, Metadata: meta, PostedAt: now.Add(time.Duration(i) * time.Second)})
	}
	payout := domain.MirrorEntry{ID: uuid.New(), TenantID: tenantID, TransactionID: uuid.New(), AccountID: bank,
		Direction: domain.DirectionCredit, Amount: 10000, Asset: "USD", Reference: "po-77", PostedAt: now}
	mirror = append(mirror, payout)
	if err := store.InsertMirrorEntries(ctx, tenantID, mirror); err != nil {
		t.Fatalf("mirror: %v", err)
	}

	importCSV := func(body string) {
		t.Helper()
		imp, err := svc.ImportStatement(ctx, tenantID, src.ID, "s.csv", strings.NewReader(body))
		if err != nil || imp.Status != domain.ImportProcessed {
			t.Fatalf("import: %v %+v", err, imp)
		}
	}

	// Rule validation and versions.
	if _, err := svc.CreateMatchRule(ctx, tenantID, domain.MatchRule{SourceID: src.ID,
		Cardinality: domain.OneToMany, GroupBy: domain.GroupByReference}); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("aggregate rule without account: err = %v, want validation", err)
	}
	v1, err := svc.CreateMatchRule(ctx, tenantID, domain.MatchRule{SourceID: src.ID,
		Cardinality: domain.OneToOne, GroupBy: domain.GroupByReference})
	if err != nil {
		t.Fatalf("v1: %v", err)
	}
	v2, err := svc.CreateMatchRule(ctx, tenantID, domain.MatchRule{SourceID: src.ID,
		Cardinality: domain.OneToMany, GroupBy: domain.GroupByMetadata, MetadataKey: "settlement_id", AccountID: &bank})
	if err != nil {
		t.Fatalf("v2: %v", err)
	}
	if v1.Version != 1 || v2.Version != 2 {
		t.Fatalf("versions = %d, %d; want 1, 2", v1.Version, v2.Version)
	}
	if rules, err := svc.ListMatchRules(ctx, tenantID, src.ID); err != nil || len(rules) != 2 || rules[0].Version != 2 {
		t.Fatalf("list rules = %+v, %v; want [v2 v1]", rules, err)
	}
	if err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE match_rules SET amount_tolerance = 99 WHERE id = $1`, v2.ID)
		return err
	}); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("UPDATE match_rules: err = %v, want the immutability trigger", err)
	}

	// 1:N: one bank credit settles the batch. The latest rule (v2) applies.
	importCSV("external_ref,amount,asset,occurred_at\nS-9,40.00,USD,2026-10-19T10:00:00Z\n")
	run, err := svc.StartRun(ctx, tenantID, src.ID, 0)
	if err != nil {
		t.Fatalf("run 1:N: %v", err)
	}
	if run.RuleVersion != 2 || run.RuleID == nil || *run.RuleID != v2.ID || run.MatchedCount != 1 || run.UnmatchedCount != 0 {
		t.Fatalf("run 1:N = %+v, want v2 with 1 matched row", run)
	}
	var matchVersion, linked int
	if err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT rule_version FROM matches WHERE run_id = $1`, run.ID).Scan(&matchVersion); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM ledger_entries_mirror m JOIN matches x ON x.id = m.match_id
			WHERE x.run_id = $1`, run.ID).Scan(&linked)
	}); err != nil {
		t.Fatalf("read match: %v", err)
	}
	if matchVersion != 2 || linked != 3 {
		t.Fatalf("match rule_version %d with %d entries, want 2 with the 3 bank legs", matchVersion, linked)
	}

	// The settled entries are not candidates any more: the same batch
	// reported again finds nothing to pair.
	importCSV("external_ref,amount,asset,occurred_at\nS-9,40.00,USD,2026-10-19T11:00:00Z\n")
	if run, err = svc.StartRun(ctx, tenantID, src.ID, 2); err != nil || run.MatchedCount != 0 || run.UnmatchedCount != 1 {
		t.Fatalf("re-run on consumed entries = %+v, %v; want 0 matched", run, err)
	}

	// N:1: a payout paid in two wires, pinned to a new version v3.
	if _, err := svc.CreateMatchRule(ctx, tenantID, domain.MatchRule{SourceID: src.ID,
		Cardinality: domain.ManyToOne, GroupBy: domain.GroupByReference, AccountID: &bank}); err != nil {
		t.Fatalf("v3: %v", err)
	}
	importCSV("external_ref,amount,asset,occurred_at\npo-77,60.00,USD,2026-10-19T12:00:00Z\npo-77,40.00,USD,2026-10-19T12:05:00Z\n")
	if run, err = svc.StartRun(ctx, tenantID, src.ID, 3); err != nil || run.MatchedCount != 2 || run.UnmatchedCount != 1 {
		// UnmatchedCount 1: the S-9 row left from the re-run is still unmatched.
		t.Fatalf("run N:1 = %+v, %v; want 2 matched rows", run, err)
	}

	if _, err := svc.StartRun(ctx, tenantID, src.ID, 9); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("unknown rule version: err = %v, want validation", err)
	}

	// A pairing that lost a race is a conflict, never a double match.
	err = store.Within(ctx, tenantID, func(tx app.TxStore) error {
		return tx.InsertMatch(ctx, domain.MatchRecord{ID: uuid.New(), TenantID: tenantID, RunID: run.ID,
			RuleID: run.RuleID, RuleVersion: run.RuleVersion, Cardinality: domain.OneToOne,
			ExternalIDs: []uuid.UUID{}, EntryIDs: []uuid.UUID{payout.ID}, CreatedAt: now})
	})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("re-pairing a matched entry: err = %v, want conflict", err)
	}

	actions := map[string]int{}
	for _, e := range auditTrail(t, pool, tenantID) {
		actions[e.Action]++
	}
	if actions["match_rule.create"] != 3 {
		t.Errorf("audit = %v, want 3 match_rule.create", actions)
	}

	if _, err := purge.Tenant(ctx, pool, tenantID); err != nil {
		t.Fatalf("purge with matches and rules: %v", err)
	}
}
