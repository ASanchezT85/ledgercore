// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// apiContext is the context a request authenticated with an API key reaches
// the store with: the X-Request-Id middleware's id plus the JWT claims.
func apiContext(t *testing.T, requestID, subject string) context.Context {
	t.Helper()
	var ctx context.Context
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(httpx.RequestIDHeader, requestID)
	httpx.RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), req)
	return ident.ContextWithClaims(ctx, ident.Claims{Subject: subject})
}

// jsonField decodes one field of an audited before/after object.
func jsonField(t *testing.T, raw []byte, field string) any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m[field]
}

// auditTrail returns the tenant's audit entries, oldest first.
func auditTrail(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) []audit.Entry {
	t.Helper()
	var out []audit.Entry
	err := pgxutil.WithTenantTx(context.Background(), pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = audit.List(context.Background(), tx, tenantID, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		return err
	})
	if err != nil {
		t.Fatalf("read audit trail: %v", err)
	}
	return out
}

func TestPrivilegedActionsLeaveAuditRows(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	subject := "api_key:" + uuid.NewString()
	ctx := apiContext(t, "req-audit-ledger", subject)

	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "audit-fund", 10_000)); err != nil {
		t.Fatalf("fund: %v", err)
	}
	allow := true
	if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, domain.AccountUpdate{AllowNegative: &allow}, time.Now().UTC()); err != nil {
		t.Fatalf("update account: %v", err)
	}
	// Setting the same value again changes nothing and must not be audited.
	if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, domain.AccountUpdate{AllowNegative: &allow}, time.Now().UTC()); err != nil {
		t.Fatalf("no-op update: %v", err)
	}

	h1 := newHold(f, f.wallet, 100)
	if _, _, err := s.CreateHold(ctx, h1); err != nil {
		t.Fatalf("create hold: %v", err)
	}
	if _, replayed, err := s.CreateHold(ctx, h1); err != nil || !replayed {
		t.Fatalf("replay hold = (%v, %v), want a replay", replayed, err)
	}
	if _, err := s.CaptureHold(ctx, f.tenantID, h1.ID, nil, nil, nil, time.Now().UTC()); err != nil {
		t.Fatalf("capture: %v", err)
	}
	h2 := newHold(f, f.wallet, 50)
	if _, _, err := s.CreateHold(ctx, h2); err != nil {
		t.Fatalf("create hold 2: %v", err)
	}
	if _, err := s.ReleaseHold(ctx, f.tenantID, h2.ID, nil, time.Now().UTC()); err != nil {
		t.Fatalf("release: %v", err)
	}

	op := audit.WithActor(context.Background(), audit.ActorOperator)
	if _, err := s.RebuildBalances(op, f.tenantID, f.ledger.ID, nil, false, nil); err != nil {
		t.Fatalf("dry-run rebuild: %v", err)
	}
	if _, err := s.RebuildBalances(op, f.tenantID, f.ledger.ID, nil, true, nil); err != nil {
		t.Fatalf("rebuild -apply: %v", err)
	}

	type row struct{ action, resource, actor string }
	want := []row{
		{"account.update", f.wallet.ID.String(), subject},
		{"hold.create", h1.ID.String(), subject},
		{"hold.capture", h1.ID.String(), subject},
		{"hold.create", h2.ID.String(), subject},
		{"hold.release", h2.ID.String(), subject},
		{"balances.rebuild", f.ledger.ID.String(), audit.ActorOperator},
	}
	got := auditTrail(t, pool, f.tenantID)
	if len(got) != len(want) {
		for _, e := range got {
			t.Logf("audit: %s %s %s", e.Action, e.ResourceID, e.Actor)
		}
		t.Fatalf("got %d audit rows, want %d", len(got), len(want))
	}
	for i, w := range want {
		e := got[i]
		if e.Action != w.action || e.ResourceID != w.resource || e.Actor != w.actor {
			t.Errorf("row %d = (%s, %s, %s), want (%s, %s, %s)", i, e.Action, e.ResourceID, e.Actor, w.action, w.resource, w.actor)
		}
		wantReq := "req-audit-ledger"
		if w.actor == audit.ActorOperator {
			wantReq = ""
		}
		gotReq := ""
		if e.RequestID != nil {
			gotReq = *e.RequestID
		}
		if gotReq != wantReq {
			t.Errorf("row %d request_id = %q, want %q", i, gotReq, wantReq)
		}
	}
	if b, a := jsonField(t, got[0].Before, "allow_negative"), jsonField(t, got[0].After, "allow_negative"); b != false || a != true {
		t.Errorf("account.update allow_negative %v -> %v, want false -> true", b, a)
	}
	if got[1].Before != nil {
		t.Errorf("hold.create before = %s, want none", got[1].Before)
	}
}

// TestAuditLogIsAppendOnly proves the table rejects UPDATE, DELETE and
// TRUNCATE for the runtime role and, through the trigger, for a superuser too.
func TestAuditLogIsAppendOnly(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	allow := true
	if _, err := s.UpdateAccount(context.Background(), f.tenantID, f.cash.ID, domain.AccountUpdate{AllowNegative: &allow}, time.Now().UTC()); err != nil {
		t.Fatalf("seed audit row: %v", err)
	}
	if len(auditTrail(t, pool, f.tenantID)) != 1 {
		t.Fatal("precondition: expected one audit row")
	}

	tamper := []string{
		`UPDATE audit_log SET actor = 'someone-else' WHERE tenant_id = $1`,
		`DELETE FROM audit_log WHERE tenant_id = $1`,
		`TRUNCATE audit_log`,
	}
	try := func(p *pgxpool.Pool, sql string) error {
		return pgxutil.WithTenantTx(context.Background(), p, f.tenantID, func(tx pgx.Tx) error {
			if strings.HasPrefix(sql, "TRUNCATE") {
				_, err := tx.Exec(context.Background(), sql)
				return err
			}
			_, err := tx.Exec(context.Background(), sql, f.tenantID)
			return err
		})
	}
	for _, sql := range tamper {
		if err := try(pool, sql); err == nil {
			t.Errorf("runtime role ran %q on audit_log", sql)
		}
	}

	adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Log("LEDGERCORE_TEST_ADMIN_URL unset: superuser half skipped")
	} else {
		admin, err := pgxutil.NewPool(context.Background(), adminURL, "ledger")
		if err != nil {
			t.Fatalf("admin pool: %v", err)
		}
		defer admin.Close()
		for _, sql := range tamper {
			err := try(admin, sql)
			if err == nil || !strings.Contains(err.Error(), "append-only") {
				t.Errorf("superuser %q = %v, want the append-only trigger to refuse it", sql, err)
			}
		}
	}

	if got := auditTrail(t, pool, f.tenantID); len(got) != 1 || got[0].Actor != audit.ActorSystem {
		t.Fatalf("audit row changed: %+v", got)
	}
}
