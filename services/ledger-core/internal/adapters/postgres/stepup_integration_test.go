// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// ADR-030: with a threshold set, a person who has not stepped up cannot post,
// promote or reverse a transaction whose gross amount reaches it, nor change
// the policy; below it, with an elevation, or as a machine, the writes go
// through. The policy change is audited.
func TestStepUpThreshold(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	person := app.WithStepUpPending(ctx)
	key := func(p string) string { return p + "-" + uuid.NewString() }

	// Off by default.
	if _, _, err := s.CreateTransaction(person, postedTx(f, key("off"), 1_000_000)); err != nil {
		t.Fatalf("no threshold: %v", err)
	}
	led, err := svc.SetStepUpPolicy(person, f.tenantID, f.ledger.ID, domain.StepUpThresholds{"USD": 1000})
	if err != nil || led.StepUpThresholds["USD"] != 1000 {
		t.Fatalf("turn on = %v, %v", led.StepUpThresholds, err)
	}
	if got, _ := s.GetLedger(ctx, f.tenantID, f.ledger.ID); got.StepUpThresholds["USD"] != 1000 {
		t.Fatalf("stored thresholds = %v", got.StepUpThresholds)
	}

	if _, _, err := s.CreateTransaction(person, postedTx(f, key("at"), 1000)); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("at the threshold without step-up: %v", err)
	}
	if _, _, err := s.CreateTransaction(person, postedTx(f, key("below"), 999)); err != nil {
		t.Fatalf("below the threshold: %v", err)
	}
	big, _, err := s.CreateTransaction(ctx, postedTx(f, key("machine"), 5000))
	if err != nil {
		t.Fatalf("machine or elevated caller: %v", err)
	}

	// A draft moves nothing yet; posting it is gated.
	draft := postedTx(f, key("draft"), 5000)
	draft.Status, draft.PostedAt = domain.TransactionDraft, nil
	if _, _, err := s.CreateTransaction(person, draft); err != nil {
		t.Fatalf("draft: %v", err)
	}
	if _, err := s.PostTransaction(person, f.tenantID, draft.ID, time.Now().UTC()); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("post without step-up: %v", err)
	}
	if _, err := s.PostTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC()); err != nil {
		t.Fatalf("post with step-up: %v", err)
	}

	if _, _, err := s.ReverseTransaction(person, f.tenantID, big.ID, "", "", "", nil, nil, domain.ReversalScope{}, time.Now().UTC()); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("reverse without step-up: %v", err)
	}

	if _, err := svc.SetStepUpPolicy(person, f.tenantID, f.ledger.ID, domain.StepUpThresholds{}); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("turn off without step-up: %v", err)
	}
	if led, err := svc.SetStepUpPolicy(ctx, f.tenantID, f.ledger.ID, nil); err != nil || len(led.StepUpThresholds) != 0 {
		t.Fatalf("turn off with step-up = %v, %v", led.StepUpThresholds, err)
	}

	var n int
	err = pgxutil.WithSystemTx(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND action = 'ledger.step_up_policy.update'`,
			f.tenantID).Scan(&n)
	})
	if err != nil || n != 2 {
		t.Fatalf("policy audit rows = %d, %v; want 2", n, err)
	}
}
