// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// testPool opens the suite's pool (runtime role under TestMain), skipping when
// no database is configured.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("LEDGERCORE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("LEDGERCORE_TEST_DATABASE_URL not set; skipping integration test")
	}
	pool, err := pgxutil.NewPool(context.Background(), url, schemaName)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if !roleModelProvisioned {
		if err := Migrate(context.Background(), pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	return pool
}

// adminContext is the context an admin API request reaches the store with:
// the request id from the middleware plus the admin actor.
func adminContext(requestID string) context.Context {
	var ctx context.Context
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(httpx.RequestIDHeader, requestID)
	httpx.RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), req)
	return audit.WithActor(ctx, audit.ActorAdmin)
}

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

func newTenant(t *testing.T, expiresAt *time.Time) domain.Tenant {
	t.Helper()
	return domain.Tenant{
		ID: mustV7(t), Name: "Audit Tenant", Slug: "audit-" + uuid.NewString()[:8],
		Status: domain.TenantStatusActive, CreatedAt: time.Now().UTC(), ExpiresAt: expiresAt,
	}
}

func TestAdminActionsLeaveAuditRows(t *testing.T) {
	pool := testPool(t)
	store := NewStore(pool)
	ctx := adminContext("req-audit-identity")

	tenant := newTenant(t, nil)
	if err := store.CreateTenant(ctx, tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	secret, err := domain.NewAPIKeySecret(domain.EnvironmentSandbox)
	if err != nil {
		t.Fatal(err)
	}
	key := domain.APIKey{
		ID: mustV7(t), TenantID: tenant.ID, Environment: domain.EnvironmentSandbox, Name: "audited",
		KeyPrefix: domain.PrefixOf(secret), SecretHash: domain.HashSecret(secret),
		Scopes: []string{"ledger:read"}, CreatedAt: time.Now().UTC(),
	}
	if err := store.CreateAPIKey(ctx, key); err != nil {
		t.Fatalf("create key: %v", err)
	}
	for range 2 { // the second revoke is a no-op and must not be audited
		if err := store.RevokeAPIKey(ctx, key.ID); err != nil {
			t.Fatalf("revoke: %v", err)
		}
	}

	got := auditTrail(t, pool, tenant.ID)
	want := []struct{ action, resource string }{
		{"tenant.create", tenant.ID.String()},
		{"api_key.create", key.ID.String()},
		{"api_key.revoke", key.ID.String()},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d audit rows (%+v), want %d", len(got), got, len(want))
	}
	for i, w := range want {
		e := got[i]
		if e.Action != w.action || e.ResourceID != w.resource || e.Actor != audit.ActorAdmin ||
			e.RequestID == nil || *e.RequestID != "req-audit-identity" {
			t.Errorf("row %d = %+v, want %s on %s by admin in req-audit-identity", i, e, w.action, w.resource)
		}
		// No key material in the trail: neither the secret, nor its prefix,
		// nor anything named like a secret.
		for _, raw := range [][]byte{e.Before, e.After} {
			s := string(raw)
			if strings.Contains(s, secret) || strings.Contains(s, key.KeyPrefix) || strings.Contains(s, "secret") || strings.Contains(s, "hash") {
				t.Errorf("row %d leaks key material: %s", i, s)
			}
		}
	}
}

func TestSandboxSweeperIsAudited(t *testing.T) {
	pool := testPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	past := time.Now().UTC().Add(-48 * time.Hour)
	tenant := newTenant(t, &past)
	if err := store.CreateTenant(ctx, tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	env, err := events.NewEnvelope(events.TopicTenantExpired, tenant.ID, map[string]any{"tenant_id": tenant.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkTenantPurging(ctx, env); err != nil {
		t.Fatalf("mark purging: %v", err)
	}
	if _, err := store.FinalizeTenantPurge(ctx, tenant.ID); err != nil {
		t.Fatalf("finalize purge: %v", err)
	}
	// Both steps are idempotent; repeats change nothing and add no rows.
	if err := store.MarkTenantPurging(ctx, env); err != nil {
		t.Fatalf("mark purging again: %v", err)
	}
	if _, err := store.FinalizeTenantPurge(ctx, tenant.ID); err != nil {
		t.Fatalf("finalize again: %v", err)
	}

	var actions []string
	for _, e := range auditTrail(t, pool, tenant.ID) {
		if e.Actor != audit.ActorSystem && e.Action != "tenant.create" {
			t.Errorf("%s recorded by %q, want system", e.Action, e.Actor)
		}
		actions = append(actions, e.Action)
	}
	if got := strings.Join(actions, ","); got != "tenant.create,tenant.expire,tenant.purge" {
		t.Errorf("audit actions = %s, want tenant.create,tenant.expire,tenant.purge", got)
	}
}

func TestAuditLogIsAppendOnly(t *testing.T) {
	pool := testPool(t)
	tenant := newTenant(t, nil)
	if err := NewStore(pool).CreateTenant(context.Background(), tenant); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tamper := []string{
		`UPDATE audit_log SET actor = 'someone-else' WHERE tenant_id = '` + tenant.ID.String() + `'`,
		`DELETE FROM audit_log WHERE tenant_id = '` + tenant.ID.String() + `'`,
		`TRUNCATE audit_log`,
	}
	for _, sql := range tamper {
		if _, err := pool.Exec(context.Background(), sql); err == nil {
			t.Errorf("runtime role ran %q", sql)
		}
	}
	if adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL"); adminURL != "" {
		admin, err := pgxutil.NewPool(context.Background(), adminURL, schemaName)
		if err != nil {
			t.Fatalf("admin pool: %v", err)
		}
		defer admin.Close()
		for _, sql := range tamper {
			if _, err := admin.Exec(context.Background(), sql); err == nil || !strings.Contains(err.Error(), "append-only") {
				t.Errorf("superuser %q = %v, want the append-only trigger to refuse it", sql, err)
			}
		}
	}
	if got := auditTrail(t, pool, tenant.ID); len(got) != 1 || got[0].Actor != audit.ActorSystem {
		t.Fatalf("audit row changed: %+v", got)
	}
}

// ---- Read-only role (infra/postgres/{init/02-reader-role,migrate/reader-grants}.sql)

const readerPassword = "ledgercore_reader_test"

// readerPool provisions ledgercore_reader exactly as a deployment does — the
// real init script as superuser, the real grants script as the migrator —
// gives it a password and returns a pool connected as it.
func readerPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("LEDGERCORE_TEST_ADMIN_URL not set: the reader role needs the real role model")
	}
	testPool(t) // migrations ran (TestMain)
	ctx := context.Background()
	infra := filepath.Join("..", "..", "..", "..", "..", "infra", "postgres")
	run := func(url, file string) {
		t.Helper()
		sql, err := os.ReadFile(filepath.Join(infra, file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		pool, err := pgxutil.NewPool(ctx, url, "public")
		if err != nil {
			t.Fatalf("pool for %s: %v", file, err)
		}
		defer pool.Close()
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", file, err)
		}
	}
	migratorURL, err := withUser(adminURL, "ledgercore_migrator", migratorPassword)
	if err != nil {
		t.Fatal(err)
	}
	run(adminURL, "init/02-reader-role.sql")
	run(migratorURL, "migrate/reader-grants.sql")

	admin, err := pgxutil.NewPool(ctx, adminURL, "public")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, "ALTER ROLE ledgercore_reader LOGIN PASSWORD "+quoteLiteral(readerPassword)); err != nil {
		t.Fatalf("give the reader a password: %v", err)
	}
	t.Cleanup(func() {
		a, err := pgxutil.NewPool(context.Background(), adminURL, "public")
		if err == nil {
			_, _ = a.Exec(context.Background(), "ALTER ROLE ledgercore_reader NOLOGIN PASSWORD NULL")
			a.Close()
		}
	})
	readerURL, err := withUser(adminURL, "ledgercore_reader", readerPassword)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxutil.NewPool(ctx, readerURL, schemaName)
	if err != nil {
		t.Fatalf("reader pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func isPermissionDenied(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

func TestReaderRoleCannotWriteOrReadSecrets(t *testing.T) {
	reader := readerPool(t)
	ctx := context.Background()

	var super, bypass bool
	if err := reader.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass); err != nil {
		t.Fatal(err)
	}
	if super || bypass {
		t.Fatalf("reader is superuser=%v bypassrls=%v", super, bypass)
	}

	for _, q := range []string{
		`SELECT id, name, slug, status FROM tenants LIMIT 1`,
		`SELECT id, tenant_id, environment, name, key_prefix, scopes, revoked_at FROM api_keys LIMIT 1`,
		`SELECT id, tenant_id, environment, name, api_key, scopes, expires_at, revoked_at FROM api_credentials LIMIT 1`,
		`SELECT kid, public_key_pem, algorithm FROM signing_keys LIMIT 1`,
		`SELECT id, actor, action, before, after FROM audit_log LIMIT 1`,
	} {
		if _, err := reader.Exec(ctx, q); err != nil {
			t.Errorf("reader cannot run %q: %v", q, err)
		}
	}

	for _, q := range []string{
		`SELECT secret_hash FROM api_keys LIMIT 1`,
		`SELECT secret_enc FROM api_credentials LIMIT 1`,
		`SELECT * FROM api_credentials LIMIT 1`,
		`SELECT * FROM api_keys LIMIT 1`,
		`SELECT private_key_pem FROM signing_keys LIMIT 1`,
	} {
		if _, err := reader.Exec(ctx, q); !isPermissionDenied(err) {
			t.Errorf("reader ran %q: err = %v, want permission denied", q, err)
		}
	}

	// Writes fail on privileges, not just on the read-only default: the
	// transaction is explicitly READ WRITE.
	for _, q := range []string{
		`INSERT INTO tenants (id, name, slug) VALUES (gen_random_uuid(), 'x', 'reader-` + uuid.NewString()[:8] + `')`,
		`UPDATE api_keys SET name = 'x'`,
		`DELETE FROM tenants`,
		`INSERT INTO audit_log (tenant_id, actor, action, resource_type, resource_id) VALUES (gen_random_uuid(), 'x', 'x', 'x', 'x')`,
	} {
		err := pgx.BeginTxFunc(ctx, reader, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, q)
			return err
		})
		if !isPermissionDenied(err) {
			t.Errorf("reader ran %q: err = %v, want permission denied", q, err)
		}
	}
}
