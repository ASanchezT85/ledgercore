// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// End to end against the real database and the real role model (NOBYPASSRLS):
// the credential store, the replay guard under concurrency, RLS on
// api_credentials and the contents of the audit trail (ADR-023).

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

func TestCredentialsEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	store := NewStore(pool)

	cipher, err := keycrypt.New("3f8a2c1d9e4b7a6053c2e1f0b9d8a7c6e5f4a3b2c1d0e9f8a7b6c5d4e3f2a1b0")
	if err != nil {
		t.Fatal(err)
	}
	svc := app.NewCredentialService(store, store, cipher)

	newTenant := func() domain.Tenant {
		id, _ := uuid.NewV7()
		tn := domain.Tenant{ID: id, Name: "Cred tenant", Slug: "cred-" + uuid.NewString()[:8], Status: domain.TenantStatusActive, CreatedAt: time.Now().UTC()}
		if err := store.CreateTenant(ctx, tn); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), "DELETE FROM api_credentials WHERE tenant_id = $1", tn.ID)
			_, _ = pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tn.ID)
		})
		return tn
	}
	tenantA, tenantB := newTenant(), newTenant()

	cred, secret, err := svc.Create(ctx, tenantA.ID, "admin", app.CredentialInput{
		Environment: "sandbox", Name: "backend", Scopes: []string{"ledger:read"},
	})
	if err != nil {
		t.Fatal(err)
	}

	sign := func(c domain.APICredential, secret, nonce, path string) reqsig.VerifyRequest {
		r := reqsig.Request{
			Method: "GET", Host: "api.test", Path: path, APIKey: c.APIKey,
			Timestamp: strconv.FormatInt(time.Now().Unix(), 10), Nonce: nonce, BodySHA256: reqsig.BodyHash(nil),
		}
		canon, err := reqsig.Canonical(r)
		if err != nil {
			t.Fatal(err)
		}
		return reqsig.VerifyRequest{Request: r, Signature: reqsig.Sign(secret, canon), Environment: "sandbox"}
	}
	nonce := func() string { return "n" + strings.ReplaceAll(uuid.NewString(), "-", "") }

	t.Run("valid then replayed", func(t *testing.T) {
		req := sign(cred, secret, nonce(), "/v1/ledgers")
		res, err := svc.Verify(ctx, req)
		if err != nil || res.TenantID != tenantA.ID.String() || res.Environment != "sandbox" {
			t.Fatalf("verify: %+v, %v", res, err)
		}
		if _, err := svc.Verify(ctx, req); err == nil || !strings.Contains(err.Error(), "nonce_reused") {
			t.Fatalf("replay: %v", err)
		}
	})

	t.Run("a nonce used concurrently is accepted exactly once", func(t *testing.T) {
		req := sign(cred, secret, nonce(), "/v1/ledgers")
		var ok atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := svc.Verify(ctx, req); err == nil {
					ok.Add(1)
				}
			}()
		}
		wg.Wait()
		if ok.Load() != 1 {
			t.Fatalf("%d concurrent requests were accepted, want exactly 1", ok.Load())
		}
	})

	t.Run("the same nonce under another credential is independent", func(t *testing.T) {
		other, otherSecret, err := svc.Create(ctx, tenantB.ID, "admin", app.CredentialInput{
			Environment: "sandbox", Name: "other", Scopes: []string{"ledger:read"},
		})
		if err != nil {
			t.Fatal(err)
		}
		n := nonce()
		for _, p := range []struct {
			c domain.APICredential
			s string
		}{{cred, secret}, {other, otherSecret}} {
			if _, err := svc.Verify(ctx, sign(p.c, p.s, n, "/v1/x")); err != nil {
				t.Fatalf("%s: %v", p.c.APIKey, err)
			}
		}
	})

	t.Run("the secret is sealed at rest and absent from the audit trail", func(t *testing.T) {
		var stored string
		if err := pool.QueryRow(ctx, `SELECT secret_enc FROM api_credentials WHERE id = $1`, cred.ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored == secret || !keycrypt.IsEncrypted(stored) {
			t.Fatalf("secret_enc is not sealed: %q", stored)
		}
		var leaked int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND (after::text LIKE '%' || $2 || '%' OR after::text LIKE '%secret_enc%')`,
			tenantA.ID, secret).Scan(&leaked); err != nil {
			t.Fatal(err)
		}
		if leaked != 0 {
			t.Fatal("the audit trail holds the secret or its sealed form")
		}
		var created int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND action = 'api_credential.create'`, tenantA.ID).Scan(&created); err != nil || created != 1 {
			t.Fatalf("api_credential.create audit rows = %d, %v", created, err)
		}
	})

	t.Run("rotation persists the overlap and revocation is immediate", func(t *testing.T) {
		next, nextSecret, err := svc.Rotate(ctx, tenantA.ID, cred.ID, "user:x", time.Hour, 0)
		if err != nil {
			t.Fatal(err)
		}
		prev, err := store.GetCredential(ctx, cred.ID)
		if err != nil || prev.RotatedTo == nil || *prev.RotatedTo != next.ID || time.Until(prev.ExpiresAt) > time.Hour+time.Minute {
			t.Fatalf("old credential: %+v, %v", prev, err)
		}
		if _, err := svc.Verify(ctx, sign(cred, secret, nonce(), "/v1/a")); err != nil {
			t.Fatalf("old credential during overlap: %v", err)
		}
		if err := svc.Revoke(ctx, tenantA.ID, next.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Verify(ctx, sign(next, nextSecret, nonce(), "/v1/a")); err == nil || !strings.Contains(err.Error(), "credential_revoked") {
			t.Fatalf("revoked credential: %v", err)
		}
		list, err := svc.List(ctx, tenantA.ID)
		if err != nil || len(list) != 2 {
			t.Fatalf("list: %d, %v", len(list), err)
		}
	})

	t.Run("RLS: a tenant context cannot see or write another tenant's credentials", func(t *testing.T) {
		var n int
		if err := pgxutil.WithTenantTx(ctx, pool, tenantB.ID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM api_credentials WHERE id = $1`, cred.ID).Scan(&n)
		}); err != nil || n != 0 {
			t.Fatalf("tenant B saw %d of tenant A's credentials (%v)", n, err)
		}
		err := pgxutil.WithTenantTx(ctx, pool, tenantB.ID, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx,
				`INSERT INTO api_credentials (id, tenant_id, environment, name, api_key, secret_enc, scopes, created_by, expires_at)
				 VALUES (gen_random_uuid(), $1, 'sandbox', 'intruder', 'ak_sandbox_INTRUDER000000000000', 'x', '{ledger:read}', 'x', now())`, tenantA.ID)
			return e
		})
		if err == nil {
			t.Fatal("tenant B inserted a credential for tenant A: WITH CHECK is not enforced")
		}
	})

	t.Run("IP allow-list: enforce refuses and audits, observe counts, events are tenant-isolated", func(t *testing.T) {
		ipCred, ipSecret, err := svc.Create(ctx, tenantA.ID, "admin", app.CredentialInput{
			Environment: "sandbox", Name: "ip", Scopes: []string{"ledger:read"},
			AllowedCIDRs: []string{"203.0.113.0/24", "2001:db8::/32"}, IPMode: "enforce",
		})
		if err != nil {
			t.Fatal(err)
		}
		from := func(ip string) reqsig.VerifyRequest {
			r := sign(ipCred, ipSecret, nonce(), "/v1/x")
			r.ClientIP = ip
			return r
		}
		for _, ip := range []string{"203.0.113.9", "2001:db8:1::5"} {
			if _, err := svc.Verify(ctx, from(ip)); err != nil {
				t.Fatalf("%s inside the list: %v", ip, err)
			}
		}
		for i := 0; i < 2; i++ {
			if _, err := svc.Verify(ctx, from("198.51.100.9")); err == nil || !strings.Contains(err.Error(), "ip_not_allowed") {
				t.Fatalf("outside the list: %v", err)
			}
		}
		count := func(q string, args ...any) int {
			var n int
			if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		events, err := svc.ListIPEvents(ctx, tenantA.ID, ipCred.ID)
		if err != nil || len(events) != 1 || events[0].IP != "198.51.100.9" || events[0].Outcome != "rejected" || events[0].Hits != 2 {
			t.Fatalf("events after two rejections: %+v, %v", events, err)
		}
		if n := count(`SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND action = 'api_credential.ip_rejected' AND resource_id = $2 AND after->>'code' = 'ip_not_allowed'`,
			tenantA.ID, ipCred.ID.String()); n != 2 {
			t.Fatalf("ip_rejected audit rows = %d, want 2", n)
		}

		// Switch to observe: the same address passes and is counted apart.
		updated, err := svc.UpdateIPAllowlist(ctx, tenantA.ID, ipCred.ID, nil, "observe")
		if err != nil || updated.IPMode != "observe" || len(updated.AllowedCIDRs) != 2 {
			t.Fatalf("update: %+v, %v", updated, err)
		}
		if _, err := svc.Verify(ctx, from("198.51.100.9")); err != nil {
			t.Fatalf("observe must let it pass: %v", err)
		}
		if events, _ = svc.ListIPEvents(ctx, tenantA.ID, ipCred.ID); len(events) != 2 {
			t.Fatalf("events after observe: %+v", events)
		}
		if n := count(`SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND action = 'api_credential.ip_allowlist.update' AND before->>'ip_mode' = 'enforce' AND after->>'ip_mode' = 'observe'`,
			tenantA.ID); n != 1 {
			t.Fatalf("allow-list update audit rows = %d, want 1", n)
		}

		// RLS: another tenant's context sees no events and cannot write for tenant A.
		if other, err := store.ListIPEvents(ctx, tenantB.ID, ipCred.ID, 10); err != nil || len(other) != 0 {
			t.Fatalf("tenant B read %d of tenant A's events (%v)", len(other), err)
		}
		var seen int
		if err := pgxutil.WithTenantTx(ctx, pool, tenantB.ID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM api_credential_ip_events`).Scan(&seen)
		}); err != nil || seen != 0 {
			t.Fatalf("tenant B context saw %d events (%v)", seen, err)
		}
		err = pgxutil.WithTenantTx(ctx, pool, tenantB.ID, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx,
				`INSERT INTO api_credential_ip_events (credential_id, tenant_id, ip, outcome) VALUES ($1, $2, '6.6.6.6', 'observed')`,
				ipCred.ID, tenantA.ID)
			return e
		})
		if err == nil {
			t.Fatal("tenant B wrote an event for tenant A: WITH CHECK is not enforced")
		}
		if _, err := svc.UpdateIPAllowlist(ctx, tenantB.ID, ipCred.ID, nil, "enforce"); err == nil {
			t.Fatal("tenant B edited tenant A's allow-list")
		}
	})

	t.Run("nonces are swept after their retention", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `UPDATE signature_nonces SET expires_at = now() - interval '1 second' WHERE credential_id = $1`, cred.ID); err != nil {
			t.Fatal(err)
		}
		n, err := svc.PurgeNonces(ctx)
		if err != nil || n < 1 {
			t.Fatalf("purged %d, %v", n, err)
		}
	})
}
