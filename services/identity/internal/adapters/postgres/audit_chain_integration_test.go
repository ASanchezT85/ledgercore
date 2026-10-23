// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
)

// TestAuditLogChainsInThisSchema: this service's audit_log is a hash chain
// (migration audit_log_hash_chain, roadmap 6.35, invariant I-2c): rows are
// numbered from 1 per tenant, the verifier finds nothing wrong, and an edit
// made behind the append-only trigger shows up as an entry_hash break.
func TestAuditLogChainsInThisSchema(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	tenantID := uuid.New()
	for i := 0; i < 3; i++ {
		err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
			return audit.Record(ctx, tx, audit.Event{TenantID: tenantID, Action: "test.chain",
				ResourceType: "thing", ResourceID: fmt.Sprint(i), After: map[string]int{"i": i}})
		})
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	verify := func() (head audit.Head, breaks []audit.Break) {
		t.Helper()
		err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) (err error) {
			head, breaks, err = audit.Verify(ctx, tx, tenantID)
			return err
		})
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		return head, breaks
	}
	if head, breaks := verify(); head.ChainSeq != 3 || len(breaks) != 0 {
		t.Fatalf("head %+v breaks %+v, want an intact chain of 3", head, breaks)
	}
	trail := auditTrail(t, pool, tenantID)
	if len(trail) != 3 || trail[0].ChainSeq != 1 || trail[1].PrevHash != trail[0].EntryHash {
		t.Fatalf("trail = %+v, want rows 1..3 linked", trail)
	}

	adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Log("LEDGERCORE_TEST_ADMIN_URL unset: tampering half skipped")
		return
	}
	admin, err := pgxutil.NewPool(ctx, adminURL, schemaName)
	if err != nil {
		t.Fatalf("admin pool: %v", err)
	}
	defer admin.Close()
	err = pgxutil.WithTenantTx(ctx, admin, tenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE audit_log SET actor = 'mallory' WHERE tenant_id = $1 AND chain_seq = 2`, tenantID)
		return err
	})
	if err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if _, breaks := verify(); len(breaks) != 1 || breaks[0].ChainSeq != 2 || breaks[0].Problem != "entry_hash" {
		t.Fatalf("breaks after editing row 2 = %+v, want one entry_hash break at 2", breaks)
	}
}
