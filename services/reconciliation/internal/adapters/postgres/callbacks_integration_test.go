// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/adapters/purge"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// TestProviderCallbackInbox covers the inbox: a transaction callback becomes a
// statement row the next run matches, redeliveries are counted not
// reprocessed (also when they race), a reused event id with another payload
// is refused, and the stored event cannot be edited.
func TestProviderCallbackInbox(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID := uuid.New()

	src, err := svc.CreateSource(ctx, tenantID, "inbox-"+uuid.NewString(), domain.SourcePSP)
	if err != nil {
		t.Fatalf("source: %v", err)
	}
	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	if err := store.InsertMirrorEntries(ctx, tenantID, []domain.MirrorEntry{{ID: uuid.New(), TenantID: tenantID,
		TransactionID: uuid.New(), AccountID: uuid.New(), Direction: domain.DirectionCredit, Amount: 1050,
		Asset: "USD", Reference: "po-1", PostedAt: at}}); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	cb := func(id, typ, data string) domain.Callback {
		return domain.Callback{SourceID: src.ID, EventID: id, EventType: typ, OccurredAt: at, Data: json.RawMessage(data)}
	}

	first, dup, err := svc.ReceiveCallback(ctx, tenantID, cb("evt_1", "transaction",
		`{"external_ref":"po-1","amount":"1050","asset":"USD","direction":"CREDIT"}`))
	if err != nil || dup || first.Status != domain.CallbackProcessed || first.ExternalID == nil {
		t.Fatalf("first delivery = %+v, dup %v, %v; want processed with a statement row", first, dup, err)
	}

	// The provider retries with keys reordered: a duplicate, counted once.
	again, dup, err := svc.ReceiveCallback(ctx, tenantID, cb("evt_1", "transaction",
		`{"direction":"CREDIT","asset":"USD","amount":"1050","external_ref":"po-1"}`))
	if err != nil || !dup || again.ID != first.ID || again.Duplicates != 1 || again.LastDuplicateAt == nil {
		t.Fatalf("redelivery = %+v, dup %v, %v; want the stored callback with duplicates 1", again, dup, err)
	}

	// Concurrent redeliveries of a new event: one stores it, the rest count.
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, errs[i] = svc.ReceiveCallback(ctx, tenantID, cb("evt_race", "payout.status", `{"state":"paid"}`))
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent delivery: %v", err)
		}
	}
	ignored, err := svc.ListCallbacks(ctx, tenantID, src.ID, "ignored", 10, httpx.Cursor{})
	if err != nil || len(ignored) != 1 || ignored[0].EventID != "evt_race" || ignored[0].Duplicates != 3 {
		t.Fatalf("ignored callbacks = %+v, %v; want evt_race once with 3 duplicates", ignored, err)
	}

	if _, _, err := svc.ReceiveCallback(ctx, tenantID, cb("evt_1", "transaction",
		`{"external_ref":"po-1","amount":"9999","asset":"USD"}`)); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("reused event id with another payload: err = %v, want conflict", err)
	}
	if _, _, err := svc.ReceiveCallback(ctx, tenantID, cb("evt_bad", "transaction",
		`{"external_ref":"po-9","amount":"1.5","asset":"USD"}`)); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("bad transaction data: err = %v, want validation", err)
	}

	// Only one statement row exists for evt_1, and the next run matches it.
	run, err := svc.StartRun(ctx, tenantID, src.ID, 0)
	if err != nil || run.MatchedCount != 1 || run.UnmatchedCount != 0 {
		t.Fatalf("run over the callback row = %+v, %v; want 1 matched", run, err)
	}

	if err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE provider_callbacks SET data = '{}' WHERE id = $1`, first.ID)
		return err
	}); err == nil || !strings.Contains(err.Error(), "only duplicates") {
		t.Fatalf("editing a stored callback: err = %v, want the guard", err)
	}

	if _, err := purge.Tenant(ctx, pool, tenantID); err != nil {
		t.Fatalf("purge with callbacks: %v", err)
	}
}
