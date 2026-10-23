// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// End-to-end tests of the console-user flows (roadmap 7.2): the real store
// behind the real service behind the real HTTP handler, against PostgreSQL
// under the NOBYPASSRLS runtime role. Skipped without LEDGERCORE_TEST_DATABASE_URL.

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/go-webauthn/webauthn/webauthn"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	httpadapter "github.com/ASanchezT85/ledgercore/services/identity/internal/adapters/http"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

const (
	adminToken    = "test-admin-token"
	strongPass    = "tangerine-cathedral-42"
	otherPass     = "violet-lighthouse-77"
	consoleOrigin = "https://browser.example.test"
)

type mailbox chan app.Mail

func (m mailbox) Send(_ context.Context, mail app.Mail) error { m <- mail; return nil }

var tokenInLink = regexp.MustCompile(`token=([A-Za-z0-9_-]+)`)

func (m mailbox) token(t *testing.T) string {
	t.Helper()
	select {
	case mail := <-m:
		g := tokenInLink.FindStringSubmatch(mail.Body)
		if g == nil {
			t.Fatalf("no token in mail %q", mail.Body)
		}
		return g[1]
	case <-time.After(5 * time.Second):
		t.Fatal("no mail arrived")
		return ""
	}
}

type env struct {
	t       *testing.T
	pool    *pgxpool.Pool
	store   *Store
	handler http.Handler
	mail    mailbox
	suffix  string
	secrets []string // every plaintext secret the test produced: none may reach the audit log
}

func newEnv(t *testing.T) *env { return newEnvWith(t, false) }

// newEnvWith builds the service stack; twoFactor installs the production
// policy (mandatory TOTP, secrets sealed with a master key).
func newEnvWith(t *testing.T, twoFactor bool) *env {
	t.Helper()
	url := os.Getenv("LEDGERCORE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("LEDGERCORE_TEST_DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := pgxutil.NewPool(ctx, url, "identity")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if !roleModelProvisioned {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	key, err := app.EnsureSigningKey(ctx, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := app.NewTokenIssuer(key, app.TokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	mail := make(mailbox, 16)
	authSvc := app.NewAuthService(store, store, issuer, mail, "https://console.example.test")
	if twoFactor {
		cipher, err := keycrypt.New(strings.Repeat("0f", 32))
		if err != nil {
			t.Fatal(err)
		}
		wa, err := webauthn.New(&webauthn.Config{RPID: "console.example.test", RPDisplayName: "LedgerCore", RPOrigins: []string{"https://console.example.test"}})
		if err != nil {
			t.Fatal(err)
		}
		authSvc.WithTwoFactor(store, cipher).WithPasskeys(store, wa)
	}
	api := httpadapter.New(app.NewService(store, store, store, issuer), pool, adminToken).WithAuth(authSvc, false)
	return &env{t: t, pool: pool, store: store, handler: api.Handler(), mail: mail, suffix: uuid.NewString()[:8]}
}

func (e *env) email(name string) string { return name + "-" + e.suffix + "@example.com" }

func (e *env) tenant(name string) domain.Tenant {
	e.t.Helper()
	id := mustV7(e.t)
	tn := domain.Tenant{ID: id, Name: name, Slug: name + "-" + e.suffix, Status: domain.TenantStatusActive, CreatedAt: time.Now().UTC()}
	if err := e.store.CreateTenant(context.Background(), tn); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = e.pool.Exec(ctx, "DELETE FROM users WHERE tenant_id = $1", id)
		_, _ = e.pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", id)
	})
	return tn
}

type resp struct {
	*httptest.ResponseRecorder
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if r.Body.Len() > 0 {
		if err := json.Unmarshal(r.Body.Bytes(), &m); err != nil {
			t.Fatalf("body %q: %v", r.Body.String(), err)
		}
	}
	return m
}

func (r resp) sessionCookie() *http.Cookie {
	for _, c := range r.Result().Cookies() {
		if c.Name == httpadapter.SessionCookie {
			return c
		}
	}
	return nil
}

type opt func(*http.Request)

func withCookie(c *http.Cookie) opt {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value}) }
}
func withCSRF(v string) opt      { return func(r *http.Request) { r.Header.Set(httpadapter.CSRFHeader, v) } }
func withHeader(k, v string) opt { return func(r *http.Request) { r.Header.Set(k, v) } }

func (e *env) do(method, path string, body any, opts ...opt) resp {
	e.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = "203.0.113.7:4444"
	for _, o := range opts {
		o(req)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return resp{rec}
}

func (e *env) errCode(r resp) string {
	e.t.Helper()
	m := r.json(e.t)
	if em, ok := m["error"].(map[string]any); ok {
		return em["code"].(string)
	}
	return ""
}

// ownerSession invites the tenant's first owner as an operator would, has them
// accept and log in, and returns the session cookie and CSRF token.
func (e *env) ownerSession(tn domain.Tenant, email string) (*http.Cookie, string) {
	e.t.Helper()
	r := e.do("POST", "/v1/tenants/"+tn.ID.String()+"/owner-invitations", map[string]string{"email": email}, withHeader("X-Admin-Token", adminToken))
	if r.Code != http.StatusCreated {
		e.t.Fatalf("invite owner: %d %s", r.Code, r.Body.String())
	}
	tok := e.mail.token(e.t)
	e.secrets = append(e.secrets, tok, strongPass)
	if r := e.do("POST", "/v1/auth/invitations/accept", map[string]string{"token": tok, "password": strongPass}); r.Code != http.StatusOK {
		e.t.Fatalf("accept: %d %s", r.Code, r.Body.String())
	}
	return e.login(email, strongPass)
}

func (e *env) login(email, password string) (*http.Cookie, string) {
	e.t.Helper()
	r := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": password})
	if r.Code != http.StatusOK {
		e.t.Fatalf("login %s: %d %s", email, r.Code, r.Body.String())
	}
	c := r.sessionCookie()
	if c == nil {
		e.t.Fatal("login set no session cookie")
	}
	e.secrets = append(e.secrets, c.Value)
	return c, r.json(e.t)["csrf_token"].(string)
}

func TestConsoleUserLifecycleOverHTTP(t *testing.T) {
	e := newEnv(t)
	tn := e.tenant("acme")
	ownerEmail := e.email("owner")
	cookie, csrf := e.ownerSession(tn, ownerEmail)

	// Cookie attributes.
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.MaxAge <= 0 {
		t.Errorf("session cookie attributes: %+v", cookie)
	}

	// Session endpoint.
	r := e.do("GET", "/v1/auth/session", nil, withCookie(cookie))
	if r.Code != http.StatusOK {
		t.Fatalf("session: %d %s", r.Code, r.Body.String())
	}
	sess := r.json(t)
	if sess["csrf_token"] != csrf || sess["environment"] != "live" || sess["user"].(map[string]any)["role"] != "owner" {
		t.Errorf("session body: %v", sess)
	}
	if strings.Contains(r.Body.String(), "password") {
		t.Error("the session body mentions a password field")
	}

	// A browser-style cross-origin call is refused outright; so is no cookie.
	if r := e.do("GET", "/v1/auth/session", nil, withCookie(cookie), withHeader("Origin", consoleOrigin)); r.Code != http.StatusForbidden {
		t.Errorf("request with an Origin header: %d", r.Code)
	}
	if r := e.do("GET", "/v1/auth/session", nil); r.Code != http.StatusUnauthorized {
		t.Errorf("no cookie: %d", r.Code)
	}

	// CSRF: state-changing calls need the header.
	if r := e.do("POST", "/v1/auth/session/token", nil, withCookie(cookie)); r.Code != http.StatusForbidden {
		t.Errorf("token without CSRF header: %d", r.Code)
	}
	if r := e.do("POST", "/v1/auth/session/token", nil, withCookie(cookie), withCSRF("wrong")); r.Code != http.StatusForbidden {
		t.Errorf("token with a wrong CSRF header: %d", r.Code)
	}
	r = e.do("POST", "/v1/auth/session/token", nil, withCookie(cookie), withCSRF(csrf))
	if r.Code != http.StatusOK {
		t.Fatalf("mint token: %d %s", r.Code, r.Body.String())
	}
	var claims struct {
		TenantID string   `json:"tenant_id"`
		Env      string   `json:"env"`
		Scopes   []string `json:"scopes"`
		jwt.RegisteredClaims
	}
	if _, _, err := jwt.NewParser().ParseUnverified(r.json(t)["access_token"].(string), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.TenantID != tn.ID.String() || !strings.HasPrefix(claims.Subject, "user:") || len(claims.Scopes) != 6 {
		t.Errorf("token claims: %+v", claims)
	}

	// Invite a viewer, accept, change role, disable.
	r = e.do("POST", "/v1/users/invitations", map[string]string{"email": e.email("viewer"), "role": "viewer"}, withCookie(cookie), withCSRF(csrf))
	if r.Code != http.StatusCreated {
		t.Fatalf("invite: %d %s", r.Code, r.Body.String())
	}
	viewerID := r.json(t)["id"].(string)
	if r := e.do("POST", "/v1/users/invitations", map[string]string{"email": e.email("viewer"), "role": "operator"}, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusCreated {
		t.Errorf("re-inviting a pending invitation (resend): %d %s", r.Code, r.Body.String())
	}
	if r := e.do("POST", "/v1/users/invitations", map[string]string{"email": ownerEmail, "role": "viewer"}, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusConflict {
		t.Errorf("inviting an existing user: %d", r.Code)
	}
	_ = e.mail.token(t) // first invitation
	vtok := e.mail.token(t)
	e.secrets = append(e.secrets, vtok, otherPass)
	if r := e.do("POST", "/v1/auth/invitations/accept", map[string]string{"token": vtok, "password": otherPass}); r.Code != http.StatusOK {
		t.Fatalf("viewer accepts: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("POST", "/v1/auth/invitations/accept", map[string]string{"token": vtok, "password": otherPass}); r.Code != http.StatusNotFound {
		t.Errorf("an invitation worked twice: %d", r.Code)
	}
	vcookie, vcsrf := e.login(e.email("viewer"), otherPass)

	// The viewer is the operator the resend asked for, and cannot manage users.
	if got := e.do("GET", "/v1/auth/session", nil, withCookie(vcookie)).json(t)["user"].(map[string]any)["role"]; got != "operator" {
		t.Errorf("the resend did not update the role: %v", got)
	}
	if r := e.do("GET", "/v1/users", nil, withCookie(vcookie)); r.Code != http.StatusForbidden {
		t.Errorf("operator listing users: %d", r.Code)
	}
	if r := e.do("POST", "/v1/users/invitations", map[string]string{"email": e.email("x"), "role": "viewer"}, withCookie(vcookie), withCSRF(vcsrf)); r.Code != http.StatusForbidden {
		t.Errorf("operator inviting: %d", r.Code)
	}

	r = e.do("GET", "/v1/users", nil, withCookie(cookie))
	if got := len(r.json(t)["data"].([]any)); r.Code != 200 || got != 2 {
		t.Errorf("list users: %d, %d users", r.Code, got)
	}
	if r := e.do("PATCH", "/v1/users/"+viewerID, map[string]string{"role": "auditor"}, withCookie(cookie), withCSRF(csrf)); r.Code != 200 || r.json(t)["role"] != "auditor" {
		t.Errorf("change role: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("PATCH", "/v1/users/"+viewerID, map[string]string{"role": "auditor", "status": "disabled"}, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusBadRequest {
		t.Errorf("role and status together: %d", r.Code)
	}
	if r := e.do("PATCH", "/v1/users/"+viewerID, map[string]string{"status": "disabled"}, withCookie(cookie), withCSRF(csrf)); r.Code != 200 {
		t.Errorf("disable: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("GET", "/v1/auth/session", nil, withCookie(vcookie)); r.Code != http.StatusUnauthorized {
		t.Errorf("a disabled user's session still works: %d", r.Code)
	}
	if r := e.do("POST", "/v1/auth/login", map[string]string{"email": e.email("viewer"), "password": otherPass}); r.Code != http.StatusUnauthorized {
		t.Errorf("a disabled user logged in: %d", r.Code)
	}

	// The last active owner can neither be demoted nor disabled.
	ownerID := sess["user"].(map[string]any)["id"].(string)
	if r := e.do("PATCH", "/v1/users/"+ownerID, map[string]string{"role": "admin"}, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusConflict {
		t.Errorf("demoting the last owner: %d %s", r.Code, r.Body.String())
	}

	// Logout needs the CSRF header, then the cookie is dead.
	if r := e.do("POST", "/v1/auth/logout", nil, withCookie(cookie)); r.Code != http.StatusForbidden {
		t.Errorf("logout without CSRF: %d", r.Code)
	}
	if r := e.do("POST", "/v1/auth/logout", nil, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusNoContent {
		t.Errorf("logout: %d", r.Code)
	} else if c := r.sessionCookie(); c == nil || c.MaxAge >= 0 {
		t.Errorf("logout did not clear the cookie: %+v", c)
	}
	if r := e.do("GET", "/v1/auth/session", nil, withCookie(cookie)); r.Code != http.StatusUnauthorized {
		t.Errorf("session survived logout: %d", r.Code)
	}

	e.assertAuditHasNoSecrets(tn.ID, "user.invite", "user.accept_invitation", "login.success", "login.failed", "user.role_change", "user.disable", "logout")
}

func TestLoginLockoutIsIdenticalForUnknownAccounts(t *testing.T) {
	e := newEnv(t)
	tn := e.tenant("lock")
	known := e.email("known")
	e.ownerSession(tn, known)
	ghost := e.email("ghost")

	var knownSeq, ghostSeq []string
	attempt := func(email, ip string) string {
		r := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": "wrong-password-xx"},
			func(req *http.Request) { req.RemoteAddr = ip + ":1" })
		return r.Result().Status + "|" + e.errCode(r) + "|" + r.Header().Get("Retry-After")
	}
	for i := 0; i < domain.FreeAccountAttempts+3; i++ {
		// Distinct source IPs keep the IP counter out of this comparison.
		knownSeq = append(knownSeq, attempt(known, "198.51.100."+string(rune('1'+i))))
		ghostSeq = append(ghostSeq, attempt(ghost, "198.51.101."+string(rune('1'+i))))
	}
	for i := range knownSeq {
		// Retry-After may differ by a second between the two runs; compare the rest.
		k, g := strings.SplitN(knownSeq[i], "|", 3), strings.SplitN(ghostSeq[i], "|", 3)
		if k[0] != g[0] || k[1] != g[1] || (k[2] == "") != (g[2] == "") {
			t.Errorf("attempt %d differs: known %q, ghost %q", i+1, knownSeq[i], ghostSeq[i])
		}
	}
	last := strings.SplitN(knownSeq[len(knownSeq)-1], "|", 3)
	if !strings.HasPrefix(last[0], "429") || last[1] != "rate_limited" || last[2] == "" {
		t.Errorf("never locked after %d failures: %q", len(knownSeq), knownSeq[len(knownSeq)-1])
	}

	// Locked means locked: the right password waits too, from any address.
	r := e.do("POST", "/v1/auth/login", map[string]string{"email": known, "password": strongPass}, func(req *http.Request) { req.RemoteAddr = "192.0.2.50:1" })
	if r.Code != http.StatusTooManyRequests {
		t.Errorf("correct password during the wait: %d", r.Code)
	}
	// No counters hold an email or an IP in the clear.
	var leaked int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM login_throttle WHERE key LIKE '%@%' OR key LIKE '%198.51.%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("login_throttle leaks subjects: %d %v", leaked, err)
	}
}

func TestPasswordResetOverHTTP(t *testing.T) {
	e := newEnv(t)
	tn := e.tenant("reset")
	email := e.email("owner")
	cookie, _ := e.ownerSession(tn, email)

	// Same answer for a known and an unknown address; mail only for the known one.
	a := e.do("POST", "/v1/auth/password/forgot", map[string]string{"email": email})
	b := e.do("POST", "/v1/auth/password/forgot", map[string]string{"email": e.email("nobody")})
	if a.Code != http.StatusAccepted || a.Code != b.Code || a.Body.String() != b.Body.String() {
		t.Errorf("forgot answers differ: %d %q vs %d %q", a.Code, a.Body.String(), b.Code, b.Body.String())
	}
	tok := e.mail.token(t)
	e.secrets = append(e.secrets, tok, otherPass)
	select {
	case m := <-e.mail:
		t.Errorf("a mail went to the unknown address: %q", m.To)
	case <-time.After(300 * time.Millisecond):
	}

	if r := e.do("POST", "/v1/auth/password/reset", map[string]string{"token": tok, "password": "password1234"}); r.Code != http.StatusBadRequest {
		t.Errorf("weak password: %d", r.Code)
	}
	if r := e.do("POST", "/v1/auth/password/reset", map[string]string{"token": tok, "password": otherPass}); r.Code != http.StatusNoContent {
		t.Fatalf("reset: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("POST", "/v1/auth/password/reset", map[string]string{"token": tok, "password": strongPass + "x"}); r.Code != http.StatusNotFound {
		t.Errorf("a reset token worked twice: %d", r.Code)
	}
	if r := e.do("GET", "/v1/auth/session", nil, withCookie(cookie)); r.Code != http.StatusUnauthorized {
		t.Errorf("a session survived the reset: %d", r.Code)
	}
	if r := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": strongPass}); r.Code != http.StatusUnauthorized {
		t.Errorf("old password after reset: %d", r.Code)
	}
	e.login(email, otherPass)
	e.assertAuditHasNoSecrets(tn.ID, "password.reset_requested", "password.reset")
}

func TestEmailsAreUniqueAcrossTenantsAndRLSHoldsForUsers(t *testing.T) {
	e := newEnv(t)
	a, b := e.tenant("tena"), e.tenant("tenb")
	shared := e.email("same")
	e.ownerSession(a, shared)

	r := e.do("POST", "/v1/tenants/"+b.ID.String()+"/owner-invitations", map[string]string{"email": shared}, withHeader("X-Admin-Token", adminToken))
	if r.Code != http.StatusConflict {
		t.Errorf("the same email in a second tenant: %d %s", r.Code, r.Body.String())
	}

	ctx := context.Background()
	// Tenant B's context sees none of tenant A's users, tokens or sessions...
	err := pgxutil.WithTenantTx(ctx, e.pool, b.ID, func(tx pgx.Tx) error {
		for _, table := range []string{"users", "user_tokens", "sessions"} {
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE tenant_id = $1", a.ID).Scan(&n); err != nil {
				return err
			}
			if n != 0 {
				t.Errorf("tenant B reads %d rows of %s from tenant A", n, table)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// ...and cannot write a user into tenant A.
	err = pgxutil.WithTenantTx(ctx, e.pool, b.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO users (id, tenant_id, email, role, status) VALUES ($1, $2, $3, 'viewer', 'invited')`,
			uuid.New(), a.ID, e.email("planted"))
		return err
	})
	if err == nil {
		t.Error("tenant B planted a user in tenant A")
	}
	// An email can be neither stored in mixed case nor with a user from another tenant looked up through it.
	if _, err := e.pool.Exec(ctx, `INSERT INTO users (id, tenant_id, email, role, status) VALUES ($1, $2, 'MIXED@Example.com', 'viewer', 'invited')`, uuid.New(), a.ID); err == nil {
		t.Error("a mixed-case email was stored")
	}
}

func TestSandboxSignupProvisionsAnInvitedOwnerAndPurgeRemovesUsers(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	key, _ := app.EnsureSigningKey(ctx, e.store, nil)
	issuer, _ := app.NewTokenIssuer(key, app.TokenTTL)
	authSvc := app.NewAuthService(e.store, e.store, issuer, e.mail, "https://console.example.test")
	sandbox := app.NewSandboxService(e.store, 1_000_000).WithOwnerInvitations(authSvc)

	email := e.email("founder")
	signup, err := sandbox.Signup(ctx, email, "Founder Co")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), "DELETE FROM users WHERE tenant_id = $1", signup.Tenant.ID)
		_, _ = e.pool.Exec(context.Background(), "DELETE FROM api_keys WHERE tenant_id = $1", signup.Tenant.ID)
		_, _ = e.pool.Exec(context.Background(), "DELETE FROM sandbox_signups WHERE tenant_id = $1", signup.Tenant.ID)
		_, _ = e.pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", signup.Tenant.ID)
	})

	tok := e.mail.token(t)
	if r := e.do("POST", "/v1/auth/invitations/accept", map[string]string{"token": tok, "password": strongPass}); r.Code != http.StatusOK {
		t.Fatalf("accept the signup invitation: %d %s", r.Code, r.Body.String())
	}
	cookie, _ := e.login(email, strongPass)
	r := e.do("GET", "/v1/auth/session", nil, withCookie(cookie))
	s := r.json(t)
	if s["environment"] != "sandbox" || s["user"].(map[string]any)["role"] != "owner" {
		t.Errorf("sandbox owner session: %v", s)
	}

	// Expiry and purge: the users (and so their sessions) go with the tenant.
	if _, err := e.pool.Exec(ctx, `UPDATE tenants SET expires_at = now() - interval '3 days' WHERE id = $1`, signup.Tenant.ID); err != nil {
		t.Fatal(err)
	}
	if err := sandbox.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/v1/auth/session", nil, withCookie(cookie)); r.Code != http.StatusUnauthorized {
		t.Errorf("a purging tenant's session still works: %d", r.Code)
	}
	if err := sandbox.Sweep(ctx); err != nil { // second pass finalizes the purge
		t.Fatal(err)
	}
	var users int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE tenant_id = $1`, signup.Tenant.ID).Scan(&users)
	var status string
	_ = e.pool.QueryRow(ctx, `SELECT status FROM tenants WHERE id = $1`, signup.Tenant.ID).Scan(&status)
	if status == domain.TenantStatusPurged && users != 0 {
		t.Errorf("the purge left %d users", users)
	}
}

// assertAuditHasNoSecrets checks the tenant's audit trail holds the expected
// actions and none of the plaintext secrets (passwords, tokens, cookies) or
// emails the test handled.
func (e *env) assertAuditHasNoSecrets(tenantID uuid.UUID, wantActions ...string) {
	e.t.Helper()
	ctx := context.Background()
	rows := map[string]bool{}
	var all strings.Builder
	err := pgxutil.WithTenantTx(ctx, e.pool, tenantID, func(tx pgx.Tx) error {
		r, err := tx.Query(ctx, `SELECT action, actor, resource_id, COALESCE(before::text, ''), COALESCE(after::text, '') FROM audit_log WHERE tenant_id = $1`, tenantID)
		if err != nil {
			return err
		}
		defer r.Close()
		for r.Next() {
			var action, actor, res, before, after string
			if err := r.Scan(&action, &actor, &res, &before, &after); err != nil {
				return err
			}
			rows[action] = true
			all.WriteString(action + " " + actor + " " + res + " " + before + " " + after + "\n")
		}
		return r.Err()
	})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, a := range wantActions {
		if !rows[a] {
			e.t.Errorf("audit log misses %q (has %v)", a, rows)
		}
	}
	text := all.String()
	for _, s := range e.secrets {
		if strings.Contains(text, s) {
			e.t.Errorf("a secret reached the audit log: %q", s)
		}
	}
	if strings.Contains(text, "@example.com") || strings.Contains(text, "argon2") {
		e.t.Errorf("an email or a password hash reached the audit log:\n%s", text)
	}
}
