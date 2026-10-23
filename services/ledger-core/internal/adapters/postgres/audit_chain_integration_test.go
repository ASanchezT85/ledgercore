// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// auditRows writes n audit rows for the fixture's tenant by toggling a flag on
// an account (each real change leaves one account.update row).
func auditRows(t *testing.T, s *Store, f fixture, n int) {
	t.Helper()
	ctx := apiContext(t, "req-chain", "api_key:"+uuid.NewString())
	for i := 0; i < n; i++ {
		allow := i%2 == 0
		if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, domain.AccountUpdate{AllowNegative: &allow}, time.Now().UTC()); err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
	}
}

func verifyAudit(t *testing.T, s *Store, tenantID uuid.UUID) (audit.Head, []audit.Break) {
	t.Helper()
	head, breaks, err := s.VerifyAuditChain(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("verify audit chain: %v", err)
	}
	return head, breaks
}

// TestAuditChainLinksRowsInOrder: every row is numbered 1, 2, 3…, links to the
// previous hash (genesis first) and the stored hash is the SHA-256 of the
// documented canonical form, rebuilt here from docs/audit-log.md.
func TestAuditChainLinksRowsInOrder(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	auditRows(t, s, f, 3)

	entries := auditTrail(t, pool, f.tenantID)
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	prev := strings.Repeat("00", 32)
	for i, e := range entries {
		if e.ChainSeq != int64(i+1) || e.PrevHash != prev {
			t.Fatalf("entry %d: seq %d prev %s, want seq %d prev %s", i, e.ChainSeq, e.PrevHash, i+1, prev)
		}
		prev = e.EntryHash
	}
	if head, breaks := verifyAudit(t, s, f.tenantID); len(breaks) != 0 || head.ChainSeq != 3 || head.EntryHash != prev {
		t.Fatalf("head %+v breaks %+v, want an intact chain headed by %s", head, breaks, prev)
	}

	// Rebuild the first entry's canonical form in Go; free text is hex, JSON is
	// PostgreSQL's jsonb text (read back from the database).
	e := entries[0]
	var before, after string
	err := pgxutil.WithTenantTx(context.Background(), pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT before::text, after::text FROM audit_log WHERE id = $1`, e.ID).Scan(&before, &after)
	})
	if err != nil {
		t.Fatalf("read jsonb text: %v", err)
	}
	hx := func(s string) string { return hex.EncodeToString([]byte(s)) }
	canonical := "ledgercore.audit.v1\n" +
		"tenant=" + e.TenantID.String() + "\n" +
		"chain_seq=1\n" +
		"prev_hash=" + strings.Repeat("00", 32) + "\n" +
		fmt.Sprintf("id=%d\n", e.ID) +
		"occurred_at=" + e.OccurredAt.UTC().Format("2006-01-02T15:04:05.000000Z") + "\n" +
		"actor=" + hx(e.Actor) + "\n" +
		"action=" + hx(e.Action) + "\n" +
		"resource_type=" + hx(e.ResourceType) + "\n" +
		"resource_id=" + hx(e.ResourceID) + "\n" +
		"before=" + hx(before) + "\n" +
		"after=" + hx(after) + "\n" +
		"request_id=" + hx(*e.RequestID) + "\n"
	if sum := sha256.Sum256([]byte(canonical)); hex.EncodeToString(sum[:]) != e.EntryHash {
		t.Fatalf("entry_hash %s, want sha256 of the documented canonical form %x\n%s", e.EntryHash, sum, canonical)
	}
}

// TestAuditChainIsPerTenant: tenants number their own rows from 1.
func TestAuditChainIsPerTenant(t *testing.T) {
	s, pool := newTestStore(t)
	a, b := newFixture(t, s), newFixture(t, s)
	auditRows(t, s, a, 2)
	auditRows(t, s, b, 1)
	if e := auditTrail(t, pool, b.tenantID); len(e) != 1 || e[0].ChainSeq != 1 {
		t.Fatalf("second tenant's trail = %+v, want one entry at chain_seq 1", e)
	}
	if head, _ := verifyAudit(t, s, a.tenantID); head.ChainSeq != 2 {
		t.Fatalf("first tenant's head = %d, want 2", head.ChainSeq)
	}
}

func TestListAuditLogFilters(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	auditRows(t, s, f, 4)
	ctx := context.Background()

	all, err := s.ListAuditLog(ctx, f.tenantID, audit.Filter{})
	if err != nil || len(all) != 4 {
		t.Fatalf("all = %d, %v", len(all), err)
	}
	if got, _ := s.ListAuditLog(ctx, f.tenantID, audit.Filter{Action: "account.update", ResourceID: f.wallet.ID.String()}); len(got) != 4 {
		t.Fatalf("by action+resource = %d, want 4", len(got))
	}
	if got, _ := s.ListAuditLog(ctx, f.tenantID, audit.Filter{Action: "hold.create"}); len(got) != 0 {
		t.Fatalf("by another action = %d, want 0", len(got))
	}
	if got, _ := s.ListAuditLog(ctx, f.tenantID, audit.Filter{ResourceType: "nothing"}); len(got) != 0 {
		t.Fatalf("by another resource type = %d, want 0", len(got))
	}
	if got, _ := s.ListAuditLog(ctx, f.tenantID, audit.Filter{To: all[0].OccurredAt.Add(-time.Hour)}); len(got) != 0 {
		t.Fatalf("before the first entry = %d, want 0", len(got))
	}
	if got, _ := s.ListAuditLog(ctx, f.tenantID, audit.Filter{From: all[0].OccurredAt.Add(-time.Hour), To: time.Now().Add(time.Hour)}); len(got) != 4 {
		t.Fatalf("date window = %d, want 4", len(got))
	}
	page, _ := s.ListAuditLog(ctx, f.tenantID, audit.Filter{AfterSeq: 1, Limit: 2})
	if len(page) != 2 || page[0].ChainSeq != 2 || page[1].ChainSeq != 3 {
		t.Fatalf("keyset page = %+v, want chain_seq 2 and 3", page)
	}
}

// TestAuditChainDetectsTampering edits the trail behind the append-only
// trigger, as only a superuser can, and checks that the verifier names each
// break — and that a suffix rewritten consistently is still caught by an anchor.
func TestAuditChainDetectsTampering(t *testing.T) {
	adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("LEDGERCORE_TEST_ADMIN_URL is not set; tampering needs a superuser to bypass the guards")
	}
	s, _ := newTestStore(t)
	ctx := context.Background()
	tamper := tamperer(t, ctx, adminURL)
	first := func(tenantID uuid.UUID) (int64, string) {
		t.Helper()
		_, breaks := verifyAudit(t, s, tenantID)
		if len(breaks) == 0 {
			return 0, ""
		}
		return breaks[0].ChainSeq, breaks[0].Problem
	}

	// 1. An edited row breaks its own hash; re-hashing it moves the break to
	//    the next link.
	f := newFixture(t, s)
	auditRows(t, s, f, 4)
	anchor, _ := verifyAudit(t, s, f.tenantID)
	tamper(`UPDATE audit_log SET actor = 'mallory' WHERE tenant_id = $1 AND chain_seq = 2`, f.tenantID)
	if n, p := first(f.tenantID); n != 2 || p != "entry_hash" {
		t.Fatalf("after editing row 2 the first break is %d/%q, want 2/entry_hash", n, p)
	}
	rehash := `UPDATE audit_log SET entry_hash = sha256(convert_to(audit_entry_canonical(audit_log, chain_seq, prev_hash), 'UTF8')) WHERE tenant_id = $1 AND chain_seq = $2`
	tamper(rehash, f.tenantID, 2)
	if n, p := first(f.tenantID); n != 3 || p != "prev_hash" {
		t.Fatalf("after re-hashing row 2 the first break is %d/%q, want 3/prev_hash", n, p)
	}

	// 2. Rewriting the whole suffix makes the chain consistent again...
	for seq := 3; seq <= 4; seq++ {
		tamper(`UPDATE audit_log SET prev_hash = (SELECT entry_hash FROM audit_log WHERE tenant_id = $1 AND chain_seq = $2) WHERE tenant_id = $1 AND chain_seq = $3`, f.tenantID, seq-1, seq)
		tamper(rehash, f.tenantID, seq)
	}
	if n, p := first(f.tenantID); n != 0 {
		t.Fatalf("after rewriting the suffix the verifier still breaks at %d/%q", n, p)
	}
	// ...but the head published before the edit no longer matches.
	err := pgxutil.WithTenantTx(ctx, s.pool, f.tenantID, func(tx pgx.Tx) error {
		stored, found, err := audit.EntryHashAt(ctx, tx, f.tenantID, anchor.ChainSeq)
		if err != nil || !found {
			t.Fatalf("hash at the anchor: %q %v %v", stored, found, err)
		}
		if stored == anchor.EntryHash {
			t.Fatal("the rewritten chain still matches the anchor")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. A deleted row leaves a gap and a broken link after it.
	g := newFixture(t, s)
	auditRows(t, s, g, 4)
	tamper(`DELETE FROM audit_log WHERE tenant_id = $1 AND chain_seq = 2`, g.tenantID)
	if n, p := first(g.tenantID); n != 3 || p != "seq_gap" {
		t.Fatalf("after deleting row 2 the first break is %d/%q, want 3/seq_gap", n, p)
	}
}

// TestAnchorHeadsCarryAuditHead: the audit head is what anchor-heads publishes.
func TestAnchorHeadsCarryAuditHead(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	auditRows(t, s, f, 2)
	recs, err := s.AuditHeads(context.Background(), f.tenantID, time.Now().UTC())
	head, _ := verifyAudit(t, s, f.tenantID)
	if err != nil || len(recs) != 1 || recs[0].ChainSeq != 2 || recs[0].EntryHash != head.EntryHash ||
		recs[0].Format != audit.AnchorFormat || recs[0].Service != "ledger-core" {
		t.Fatalf("audit heads = %+v, %v; want one ledger-core record at seq 2 with hash %s", recs, err, head.EntryHash)
	}
}
