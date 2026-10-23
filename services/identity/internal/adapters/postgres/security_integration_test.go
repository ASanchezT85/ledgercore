// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// Security monitoring against the real database and role model (roadmap 7.10):
// the audit row of a refusal, the burst alert at exactly the threshold, the
// first-use / new-address alerts, tenant isolation of the alerts and their
// append-only guard.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

func TestSecurityMonitoring(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	store := NewStore(pool)

	newTenantWithCredential := func(label string) (domain.Tenant, domain.APICredential) {
		id, _ := uuid.NewV7()
		tn := domain.Tenant{ID: id, Name: label, Slug: label + "-" + uuid.NewString()[:8], Status: domain.TenantStatusActive, CreatedAt: time.Now().UTC()}
		if err := store.CreateTenant(ctx, tn); err != nil {
			t.Fatal(err)
		}
		cid, _ := uuid.NewV7()
		c := domain.APICredential{
			ID: cid, TenantID: tn.ID, Environment: "sandbox", Name: "backend", APIKey: "ak_sandbox_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20],
			SecretEnc: "enc:x", Scopes: []string{"ledger:read"}, AllowedCIDRs: []string{}, IPMode: domain.IPModeObserve,
			CreatedBy: "test", CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
		}
		if err := store.CreateCredential(ctx, c); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = pgxutil.WithSystemTx(context.Background(), pool, func(tx pgx.Tx) error {
				_, _ = tx.Exec(context.Background(), "DELETE FROM credential_ips WHERE tenant_id = $1", tn.ID)
				_, _ = tx.Exec(context.Background(), "DELETE FROM api_credentials WHERE tenant_id = $1", tn.ID)
				return nil
			})
		})
		return tn, c
	}
	tenantA, credA := newTenantWithCredential("secmon-a")
	tenantB, _ := newTenantWithCredential("secmon-b")

	kinds := func(tenant uuid.UUID) map[string]int {
		alerts, err := store.ListSecurityAlerts(ctx, tenant, 100)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, a := range alerts {
			out[a.Kind]++
		}
		return out
	}

	// First use, then a second address, then the first address again.
	for _, ip := range []string{"203.0.113.10", "203.0.113.11", "203.0.113.10"} {
		if err := store.NoteCredentialIP(ctx, credA, ip); err != nil {
			t.Fatal(err)
		}
	}
	got := kinds(tenantA.ID)
	if got[domain.AlertCredentialFirstUse] != 1 || got[domain.AlertCredentialNewIP] != 1 {
		t.Fatalf("alerts after notes = %v, want one first use and one new address", got)
	}

	// A burst of rejections for the credential raises exactly one alert, at the threshold.
	rej := app.Rejection{Code: "signature_invalid", ClientIP: "198.51.100." + "77", KeyID: credA.APIKey, Credential: &credA}
	for i := 0; i < domain.BurstThreshold+5; i++ {
		if err := store.RecordRejection(ctx, rej); err != nil {
			t.Fatal(err)
		}
	}
	if n := kinds(tenantA.ID)[domain.AlertRejectionBurst]; n != 2 { // one for the address, one for the credential
		t.Fatalf("burst alerts = %d, want 2 (address and credential), each raised once", n)
	}

	// Another tenant sees none of it.
	if got := kinds(tenantB.ID); len(got) != 0 {
		t.Fatalf("tenant B sees alerts of tenant A: %v", got)
	}

	// A refusal that names no credential is audited under the nil tenant and
	// never stores the claimed key.
	unknownIP := "192.0.2." + "200"
	if err := store.RecordRejection(ctx, app.Rejection{Code: "signature_invalid", ClientIP: unknownIP, KeyID: "ak_live_NOSUCHKEYNOSUCHKEY01"}); err != nil {
		t.Fatal(err)
	}
	var rows int
	err := pgxutil.WithSystemTx(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND action = 'signature.rejected'
			AND after->>'ip' = $2 AND before IS NULL AND position('NOSUCHKEY' in after::text) = 0`, uuid.Nil, unknownIP).Scan(&rows)
	})
	if err != nil || rows != 1 {
		t.Fatalf("unknown-key audit rows = %d (%v), want 1 without the claimed key", rows, err)
	}

	// The credential's rejections are in the tenant's audit trail.
	err = pgxutil.WithTenantTx(ctx, pool, tenantA.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action IN ('signature.rejected','api_credential.first_use','api_credential.new_ip')`).Scan(&rows)
	})
	if err != nil || rows != domain.BurstThreshold+5+2 {
		t.Fatalf("tenant audit rows = %d (%v), want %d", rows, err, domain.BurstThreshold+5+2)
	}

	// Alerts are append-only.
	err = pgxutil.WithSystemTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE security_alerts SET severity = 'info'`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("update on security_alerts: %v, want the append-only guard", err)
	}

	// Old counters go.
	if n, err := store.PurgeRejectionCounters(ctx, time.Now().Add(time.Hour)); err != nil || n == 0 {
		t.Fatalf("purge = %d, %v", n, err)
	}
}
