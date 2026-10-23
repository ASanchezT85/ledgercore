// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// The whole path of a signed request (ADR-023), nothing mocked: the shared
// ident middleware of a downstream service, identity's real HTTP handler and
// the real database. Every refusal and every success the roadmap asks for.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	httpadapter "github.com/ASanchezT85/ledgercore/services/identity/internal/adapters/http"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

type okPing struct{}

func (okPing) Ping(context.Context) error { return nil }

func TestSignedRequestsEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	store := NewStore(pool)

	cipher, err := keycrypt.New("3f8a2c1d9e4b7a6053c2e1f0b9d8a7c6e5f4a3b2c1d0e9f8a7b6c5d4e3f2a1b0")
	if err != nil {
		t.Fatal(err)
	}
	creds := app.NewCredentialService(store, store, cipher)

	const internalToken = "e2e-internal-token"
	identity := httptest.NewServer(httpadapter.New(app.NewService(store, store, store, nil), okPing{}, "admin").
		WithCredentials(creds, internalToken).Handler())
	defer identity.Close()

	// A downstream service, as ledger-core wires it: shared auth + a scope gate.
	downstream := func(deployment string) http.Handler {
		auth := ident.RequireAuthConfig(ident.AuthConfig{
			JWKSURL: identity.URL + "/.well-known/jwks.json", InternalToken: internalToken, Environment: deployment,
		})
		mux := http.NewServeMux()
		mux.Handle("GET /v1/ledgers", ident.RequireScope(ident.ScopeLedgerRead)(http.HandlerFunc(echoClaims)))
		mux.Handle("POST /v1/transactions", ident.RequireScope(ident.ScopeLedgerWrite)(http.HandlerFunc(echoClaims)))
		return auth(mux)
	}
	sandboxService, liveService := downstream("sandbox"), downstream("live")

	tid, _ := uuid.NewV7()
	tenant := domain.Tenant{ID: tid, Name: "E2E", Slug: "e2e-" + uuid.NewString()[:8], Status: domain.TenantStatusActive, CreatedAt: time.Now().UTC()}
	if err := store.CreateTenant(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM api_credentials WHERE tenant_id = $1", tid)
		_, _ = pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tid)
	})

	mk := func(env string, scopes ...string) (domain.APICredential, string) {
		c, s, err := creds.Create(ctx, tid, "admin", app.CredentialInput{Environment: env, Name: "e2e-" + env, Scopes: scopes})
		if err != nil {
			t.Fatal(err)
		}
		return c, s
	}
	readOnly, roSecret := mk("sandbox", "ledger:read")
	readWrite, rwSecret := mk("sandbox", "ledger:read", "ledger:write")
	live, liveSecret := mk("live", "ledger:read")

	t.Run("valid signed GET reaches the handler with the credential's tenant and scopes", func(t *testing.T) {
		rec := serve(sandboxService, sign(readOnly, roSecret, "GET", "/v1/ledgers?limit=5&a=b", "", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		var got struct {
			Tenant, Env string
			Scopes      []string
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if got.Tenant != tid.String() || got.Env != "sandbox" || len(got.Scopes) != 1 {
			t.Errorf("claims = %+v", got)
		}
	})

	t.Run("valid signed POST keeps the body for the handler", func(t *testing.T) {
		rec := serve(sandboxService, sign(readWrite, rwSecret, "POST", "/v1/transactions", `{"amount":"100"}`, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `amount`) {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	})

	t.Run("scopes stay closed: a read-only credential cannot write", func(t *testing.T) {
		rec := serve(sandboxService, sign(readOnly, roSecret, "POST", "/v1/transactions", `{}`, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	})

	t.Run("tampered body", func(t *testing.T) {
		r := sign(readWrite, rwSecret, "POST", "/v1/transactions", `{"amount":"100"}`, nil)
		r.Body = io.NopCloser(strings.NewReader(`{"amount":"1000000"}`))
		expect(t, serve(sandboxService, r), 401, "signature_invalid")
	})

	t.Run("tampered query", func(t *testing.T) {
		r := sign(readOnly, roSecret, "GET", "/v1/ledgers?limit=5", "", nil)
		r.URL.RawQuery = "limit=500"
		expect(t, serve(sandboxService, r), 401, "signature_invalid")
	})

	t.Run("expired timestamp", func(t *testing.T) {
		old := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
		r := sign(readOnly, roSecret, "GET", "/v1/ledgers", "", func(q *reqsig.Request) { q.Timestamp = old })
		expect(t, serve(sandboxService, r), 401, "timestamp_skew")
	})

	t.Run("replayed request", func(t *testing.T) {
		r := sign(readOnly, roSecret, "GET", "/v1/ledgers", "", nil)
		replay := r.Clone(r.Context())
		if rec := serve(sandboxService, r); rec.Code != http.StatusOK {
			t.Fatalf("first use: %d %s", rec.Code, rec.Body)
		}
		expect(t, serve(sandboxService, replay), 401, "nonce_reused")
	})

	t.Run("a key from another environment is refused", func(t *testing.T) {
		expect(t, serve(sandboxService, sign(live, liveSecret, "GET", "/v1/ledgers", "", nil)), 403, "environment_mismatch")
		expect(t, serve(liveService, sign(readOnly, roSecret, "GET", "/v1/ledgers", "", nil)), 403, "environment_mismatch")
		if rec := serve(liveService, sign(live, liveSecret, "GET", "/v1/ledgers", "", nil)); rec.Code != http.StatusOK {
			t.Fatalf("live key on the live service: %d %s", rec.Code, rec.Body)
		}
	})

	t.Run("a wrong secret is invalid", func(t *testing.T) {
		expect(t, serve(sandboxService, sign(readOnly, rwSecret, "GET", "/v1/ledgers", "", nil)), 401, "signature_invalid")
	})

	t.Run("rotation: both pairs work in the overlap, then only the new one", func(t *testing.T) {
		next, nextSecret, err := creds.Rotate(ctx, tid, readOnly.ID, "user:e2e", time.Hour, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []struct {
			c domain.APICredential
			s string
		}{{readOnly, roSecret}, {next, nextSecret}} {
			if rec := serve(sandboxService, sign(p.c, p.s, "GET", "/v1/ledgers", "", nil)); rec.Code != http.StatusOK {
				t.Fatalf("%s in the overlap: %d %s", p.c.APIKey, rec.Code, rec.Body)
			}
		}
		if _, err := pool.Exec(ctx, `UPDATE api_credentials SET expires_at = now() - interval '1 minute' WHERE id = $1`, readOnly.ID); err != nil {
			t.Fatal(err)
		}
		expect(t, serve(sandboxService, sign(readOnly, roSecret, "GET", "/v1/ledgers", "", nil)), 401, "credential_expired")
		if rec := serve(sandboxService, sign(next, nextSecret, "GET", "/v1/ledgers", "", nil)); rec.Code != http.StatusOK {
			t.Fatalf("successor after the overlap: %d", rec.Code)
		}
	})

	t.Run("revoked credential is refused on the very next request", func(t *testing.T) {
		if rec := serve(sandboxService, sign(readWrite, rwSecret, "GET", "/v1/ledgers", "", nil)); rec.Code != http.StatusOK {
			t.Fatalf("before revocation: %d", rec.Code)
		}
		if err := creds.Revoke(ctx, tid, readWrite.ID); err != nil {
			t.Fatal(err)
		}
		expect(t, serve(sandboxService, sign(readWrite, rwSecret, "GET", "/v1/ledgers", "", nil)), 401, "credential_revoked")
	})

	t.Run("a suspended tenant is refused", func(t *testing.T) {
		c, s := mk("sandbox", "ledger:read")
		if _, err := pool.Exec(ctx, `UPDATE tenants SET status = 'suspended' WHERE id = $1`, tid); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = pool.Exec(ctx, `UPDATE tenants SET status = 'active' WHERE id = $1`, tid) }()
		expect(t, serve(sandboxService, sign(c, s, "GET", "/v1/ledgers", "", nil)), 403, "forbidden")
	})

	t.Run("identity down: fail closed", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		url := dead.URL
		dead.Close()
		svc := ident.RequireAuthConfig(ident.AuthConfig{JWKSURL: url + "/.well-known/jwks.json", InternalToken: internalToken})(http.HandlerFunc(echoClaims))
		expect(t, serve(svc, sign(readOnly, roSecret, "GET", "/v1/ledgers", "", nil)), 503, "service_unavailable")
	})
}

func echoClaims(w http.ResponseWriter, r *http.Request) {
	c, _ := ident.ClaimsFromContext(r.Context())
	body, _ := io.ReadAll(r.Body)
	_ = json.NewEncoder(w).Encode(map[string]any{"tenant": c.TenantID, "env": c.Environment, "scopes": c.Scopes, "body": string(body)})
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func expect(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var b struct{ Error struct{ Code string } }
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	if rec.Code != status || b.Error.Code != code {
		t.Fatalf("got %d %q (%s), want %d %q", rec.Code, b.Error.Code, rec.Body, status, code)
	}
}

// sign builds a request the way an SDK does.
func sign(c domain.APICredential, secret, method, target, body string, mutate func(*reqsig.Request)) *http.Request {
	r := httptest.NewRequest(method, "http://api.e2e.test"+target, strings.NewReader(body))
	req := reqsig.Request{
		Method: method, Host: "api.e2e.test", Path: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery, APIKey: c.APIKey,
		Timestamp: strconv.FormatInt(time.Now().Unix(), 10), Nonce: "n" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		BodySHA256: reqsig.BodyHash([]byte(body)),
	}
	if mutate != nil {
		mutate(&req)
	}
	canon, err := reqsig.Canonical(req)
	if err != nil {
		panic(err)
	}
	r.Header.Set(reqsig.HeaderAPIKey, req.APIKey)
	r.Header.Set(reqsig.HeaderTimestamp, req.Timestamp)
	r.Header.Set(reqsig.HeaderNonce, req.Nonce)
	r.Header.Set(reqsig.HeaderSignature, reqsig.Sign(secret, canon))
	return r
}
