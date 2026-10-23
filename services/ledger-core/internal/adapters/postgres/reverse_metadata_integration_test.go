// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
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

// lastTransactionReversed returns the payload of the newest
// ledger.transaction.reversed event of the tenant.
func lastTransactionReversed(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) app.TransactionReversedEvent {
	t.Helper()
	var body []byte
	err := pgxutil.WithSystemTx(context.Background(), pool, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT envelope FROM outbox WHERE tenant_id = $1 AND topic = $2 ORDER BY id DESC LIMIT 1`,
			tenantID, events.TopicTransactionReversed).Scan(&body)
	})
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	var env events.Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	var ev app.TransactionReversedEvent
	if err := json.Unmarshal(env.Data, &ev); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return ev
}

// A chargeback is reversed with the settlement it was deducted in: the
// metadata lands on the reversal and on the event, passes the ledger allowlist,
// and a reused key with other metadata is a conflict.
func TestReverseTransactionCarriesMetadata(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := apiContext(t, "req-reverse-metadata", "api_key:reverse-metadata")

	if _, err := s.SetMetadataPolicy(ctx, f.tenantID, f.ledger.ID, domain.MetadataPolicy{TransactionKeys: []string{"settlement_id"}}); err != nil {
		t.Fatalf("set policy: %v", err)
	}
	dep := postedTx(f, "dep-reverse-metadata", 10000)
	if _, _, err := s.CreateTransaction(ctx, dep); err != nil {
		t.Fatalf("deposit: %v", err)
	}

	now := time.Now().UTC()
	md := map[string]string{"settlement_id": "stl_42"}
	rev, replayed, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "cb-42", "chargeback", "", md, nil, domain.ReversalScope{}, now)
	if err != nil || replayed {
		t.Fatalf("reverse with metadata = (%v, replayed=%v), want recorded", err, replayed)
	}
	if !reflect.DeepEqual(rev.Metadata, md) {
		t.Errorf("reversal metadata = %v, want %v", rev.Metadata, md)
	}
	stored, err := s.GetTransaction(context.Background(), f.tenantID, rev.ID)
	if err != nil || !reflect.DeepEqual(stored.Metadata, md) {
		t.Errorf("stored reversal metadata = %v (%v), want %v", stored.Metadata, err, md)
	}
	if ev := lastTransactionReversed(t, pool, f.tenantID); !reflect.DeepEqual(ev.Metadata, md) {
		t.Errorf("event metadata = %v, want %v", ev.Metadata, md)
	}
	if _, breaks, err := s.VerifyChain(context.Background(), f.tenantID, f.ledger.ID); err != nil || len(breaks) != 0 {
		t.Fatalf("verify chain: %v, breaks %+v", err, breaks)
	}

	// A retry with the same key and metadata replays the stored reversal.
	if again, replayed, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "cb-42", "chargeback", "", md, nil, domain.ReversalScope{}, now); err != nil || !replayed || again.ID != rev.ID {
		t.Fatalf("replay = (%v, replayed=%v), want the stored reversal", err, replayed)
	}
	// The same key with other metadata is a different request.
	other := map[string]string{"settlement_id": "stl_43"}
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "cb-42", "chargeback", "", other, nil, domain.ReversalScope{}, now); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, other metadata = %v, want ErrIdempotencyConflict", err)
	}
	// So is the same key with no metadata at all.
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, dep.ID, "cb-42", "chargeback", "", nil, nil, domain.ReversalScope{}, now); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, no metadata = %v, want ErrIdempotencyConflict", err)
	}

	// A key outside the allowlist is refused before anything is written.
	dep2 := postedTx(f, "dep-reverse-bad", 10000)
	if _, _, err := s.CreateTransaction(ctx, dep2); err != nil {
		t.Fatalf("second deposit: %v", err)
	}
	bad := map[string]string{"channel": "web"}
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, dep2.ID, "cb-bad", "chargeback", "", bad, nil, domain.ReversalScope{}, now); !errors.Is(err, domain.ErrMetadataKeyNotAllowed) {
		t.Fatalf("reverse with a key outside the allowlist = %v, want ErrMetadataKeyNotAllowed", err)
	}
	if got, err := s.GetTransaction(context.Background(), f.tenantID, dep2.ID); err != nil || got.Status != domain.TransactionPosted {
		t.Errorf("original after refused reversal = (%v, %v), want still posted", got.Status, err)
	}
}
