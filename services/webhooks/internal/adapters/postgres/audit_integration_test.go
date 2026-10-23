// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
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
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/services/webhooks/internal/adapters/purge"
	"github.com/ASanchezT85/ledgercore/services/webhooks/internal/domain"
)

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

func auditedSub(tenantID uuid.UUID, secret string) domain.Subscription {
	return domain.Subscription{
		ID: uuid.New(), TenantID: tenantID, URL: "https://client.example.com/hooks",
		Secret: secret, EventTypes: []string{"*"}, Active: true, CreatedAt: time.Now().UTC(),
	}
}

func TestSubscriptionChangesAreAudited(t *testing.T) {
	pool := testPool(t)
	repo := NewRepo(pool, nil)
	tenantID := uuid.New()
	subject := "api_key:" + uuid.NewString()
	ctx := ident.ContextWithClaims(context.Background(), ident.Claims{Subject: subject, TenantID: tenantID})

	const oldSecret, newSecret = "lcwh_auditoldsecret000000000000000", "lcwh_auditnewsecret000000000000000"
	sub := auditedSub(tenantID, oldSecret)
	if err := repo.Create(ctx, sub); err != nil {
		t.Fatalf("create: %v", err)
	}
	url := "https://elsewhere.example.com/hooks"
	if _, err := repo.Update(ctx, tenantID, sub.ID, &url, nil, nil); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := repo.RotateSecret(ctx, tenantID, sub.ID, newSecret, time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	counts, err := purge.Tenant(context.Background(), pool, tenantID)
	if err != nil || counts["subscriptions"] != 1 {
		t.Fatalf("purge = (%v, %v), want one subscription deleted", counts, err)
	}
	if _, err := purge.Tenant(context.Background(), pool, tenantID); err != nil {
		t.Fatalf("second purge: %v", err)
	}

	got := auditTrail(t, pool, tenantID)
	want := []struct{ action, actor string }{
		{"subscription.create", subject},
		{"subscription.update", subject},
		{"subscription.rotate_secret", subject},
		{"tenant.purge", audit.ActorSystem}, // once: the redelivery deleted nothing
	}
	if len(got) != len(want) {
		t.Fatalf("got %d audit rows (%+v), want %d", len(got), got, len(want))
	}
	for i, w := range want {
		if got[i].Action != w.action || got[i].Actor != w.actor {
			t.Errorf("row %d = (%s, %s), want (%s, %s)", i, got[i].Action, got[i].Actor, w.action, w.actor)
		}
		for _, raw := range [][]byte{got[i].Before, got[i].After} {
			if s := string(raw); strings.Contains(s, oldSecret) || strings.Contains(s, newSecret) {
				t.Errorf("row %d leaks a signing secret: %s", i, s)
			}
		}
	}
	if b, a := string(got[1].Before), string(got[1].After); !strings.Contains(b, sub.URL) || !strings.Contains(a, url) {
		t.Errorf("subscription.update before=%s after=%s, want the url change", b, a)
	}
}

func TestAuditLogIsAppendOnly(t *testing.T) {
	pool := testPool(t)
	tenantID := uuid.New()
	if err := NewRepo(pool, nil).Create(context.Background(), auditedSub(tenantID, "lcwh_appendonly0000000000000000000")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tamper := []string{
		`UPDATE audit_log SET actor = 'someone-else'`,
		`DELETE FROM audit_log`,
		`TRUNCATE audit_log`,
	}
	try := func(p *pgxpool.Pool, sql string) error {
		return pgxutil.WithTenantTx(context.Background(), p, tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), sql)
			return err
		})
	}
	for _, sql := range tamper {
		if err := try(pool, sql); err == nil {
			t.Errorf("runtime role ran %q", sql)
		}
	}
	if adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL"); adminURL != "" {
		admin, err := pgxutil.NewPool(context.Background(), adminURL, SchemaName)
		if err != nil {
			t.Fatalf("admin pool: %v", err)
		}
		defer admin.Close()
		for _, sql := range tamper {
			if err := try(admin, sql); err == nil || !strings.Contains(err.Error(), "append-only") {
				t.Errorf("superuser %q = %v, want the append-only trigger to refuse it", sql, err)
			}
		}
	}
	if got := auditTrail(t, pool, tenantID); len(got) != 1 {
		t.Fatalf("audit rows changed: %+v", got)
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
	pool, err := pgxutil.NewPool(ctx, readerURL, SchemaName)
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
	tenantID := uuid.New()
	if err := NewRepo(testPool(t), nil).Create(context.Background(), auditedSub(tenantID, "lcwh_readertest00000000000000000000")); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// RLS still applies: rows show up only under the tenant's context.
	var n int
	if err := pgxutil.WithTenantTx(ctx, reader, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM subscriptions`).Scan(&n)
	}); err != nil || n != 1 {
		t.Errorf("reader with tenant context sees (%d, %v) subscriptions, want 1", n, err)
	}
	if err := reader.QueryRow(ctx, `SELECT count(*) FROM subscriptions`).Scan(&n); err != nil || n != 0 {
		t.Errorf("reader without tenant context sees (%d, %v) subscriptions, want 0", n, err)
	}

	for _, q := range []string{
		`SELECT id, tenant_id, url, event_types, active, created_at FROM subscriptions LIMIT 1`,
		`SELECT id, actor, action FROM audit_log LIMIT 1`,
	} {
		if _, err := reader.Exec(ctx, q); err != nil {
			t.Errorf("reader cannot run %q: %v", q, err)
		}
	}
	for _, q := range []string{
		`SELECT secret FROM subscriptions LIMIT 1`,
		`SELECT previous_secret FROM subscriptions LIMIT 1`,
		`SELECT * FROM subscriptions LIMIT 1`,
		// The maintenance functions would hand out endpoint secrets.
		`SELECT * FROM claim_due_deliveries(1, 1)`,
		`SELECT * FROM list_plaintext_secrets()`,
	} {
		if _, err := reader.Exec(ctx, q); !isPermissionDenied(err) {
			t.Errorf("reader ran %q: err = %v, want permission denied", q, err)
		}
	}
	err := pgx.BeginTxFunc(ctx, reader, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE subscriptions SET active = false`)
		return err
	})
	if !isPermissionDenied(err) {
		t.Errorf("reader updated subscriptions: err = %v, want permission denied", err)
	}

	// The runtime role keeps its explicit EXECUTE after PUBLIC lost it.
	if _, err := testPool(t).Exec(ctx, `SELECT purge_expired_previous_secrets()`); err != nil {
		t.Errorf("runtime role lost EXECUTE on its maintenance function: %v", err)
	}
}
