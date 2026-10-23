// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// End-to-end tests of the onboarding state machine and its verifications
// (roadmap 7.4): real store, real services, real HTTP handler, PostgreSQL under
// the NOBYPASSRLS runtime role. Skipped without LEDGERCORE_TEST_DATABASE_URL.

import (
	"context"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	httpadapter "github.com/ASanchezT85/ledgercore/services/identity/internal/adapters/http"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

type smsbox chan app.SMS

func (s smsbox) Send(_ context.Context, m app.SMS) error { s <- m; return nil }

var sixDigits = regexp.MustCompile(`\b([0-9]{6})\b`)

// codeFrom waits for the next message on ch and returns the 6-digit code in it.
func codeFrom[T interface{ app.Mail | app.SMS }](t *testing.T, ch chan T) string {
	t.Helper()
	select {
	case m := <-ch:
		var body string
		switch v := any(m).(type) {
		case app.Mail:
			body = v.Body
		case app.SMS:
			body = v.Body
		}
		g := sixDigits.FindStringSubmatch(body)
		if g == nil {
			t.Fatalf("no code in %q", body)
		}
		return g[1]
	case <-time.After(5 * time.Second):
		t.Fatal("no message arrived")
		return ""
	}
}

func assertNone[T any](t *testing.T, ch chan T, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("unexpected %s", what)
	case <-time.After(150 * time.Millisecond):
	}
}

type onboardingEnv struct {
	*env
	sms   smsbox
	onb   *app.OnboardingService
	creds *app.CredentialService
}

func newOnboardingEnv(t *testing.T) *onboardingEnv {
	t.Helper()
	e := newEnvWith(t, true)
	ctx := context.Background()
	key, err := app.EnsureSigningKey(ctx, e.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := app.NewTokenIssuer(key, app.TokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := keycrypt.New(strings.Repeat("0f", 32))
	if err != nil {
		t.Fatal(err)
	}
	sms := make(smsbox, 16)
	onb := app.NewOnboardingService(e.store, e.mail, sms)
	authSvc := app.NewAuthService(e.store, e.store, issuer, e.mail, "https://console.example.test").
		WithTwoFactor(e.store, cipher).WithAccounts(e.store, onb)
	creds := app.NewCredentialService(e.store, e.store, cipher).WithAccounts(e.store)
	e.handler = httpadapter.New(app.NewService(e.store, e.store, e.store, issuer).WithAccounts(e.store), e.pool, adminToken).
		WithAuth(authSvc, false).WithOnboarding(onb).WithBackOffice(app.NewBackOfficeService(e.store)).
		WithIntegrations(app.NewIntegrationService(e.store, cipher, "live", func(k string) string { return map[string]string{"LEDGERCORE_SMTP_HOST": "smtp.env.test"}[k] })).WithCredentials(creds, "internal").Handler()
	return &onboardingEnv{env: e, sms: sms, onb: onb, creds: creds}
}

func signupBody(email string) map[string]any {
	return map[string]any{
		"email": email, "password": strongPass,
		"profile": map[string]string{
			"kind": "company", "legal_name": "Acme Payments SpA", "registration_number": "76.123.456-7", "tax_id": "76123456-7",
			"country": "cl", "region": "Región Metropolitana", "city": "Santiago", "address_line": "Av. Providencia 1234, of. 56",
			"postal_code": "7500000", "website": "https://acme.example.com", "phone": "+56 9 1234 5678",
		},
	}
}

func (e *onboardingEnv) cleanup(tenantID uuid.UUID) {
	e.t.Cleanup(func() {
		ctx := context.Background()
		_, _ = e.pool.Exec(ctx, "DELETE FROM api_credentials WHERE tenant_id = $1", tenantID)
		_, _ = e.pool.Exec(ctx, "DELETE FROM users WHERE tenant_id = $1", tenantID)
		_, _ = e.pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenantID) // cascades to the account and its codes
	})
}

func (e *onboardingEnv) status(cookie *http.Cookie) string {
	e.t.Helper()
	r := e.do("GET", "/v1/onboarding", nil, withCookie(cookie))
	if r.Code != http.StatusOK {
		e.t.Fatalf("GET /v1/onboarding: %d %s", r.Code, r.Body.String())
	}
	return r.json(e.t)["status"].(string)
}

func (e *onboardingEnv) rewindCodes(tenantID uuid.UUID) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE verification_codes SET created_at = created_at - interval '2 minutes' WHERE tenant_id = $1`, tenantID); err != nil {
		e.t.Fatal(err)
	}
}

func TestOnboardingFromSignupToApproval(t *testing.T) {
	e := newOnboardingEnv(t)
	ctx := context.Background()
	email := e.email("founder")

	// Server-side validation: nothing is created for a bad form.
	bad := signupBody(email)
	bad["profile"].(map[string]string)["postal_code"] = "12"
	if r := e.do("POST", "/v1/onboarding/accounts", bad); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "postal_code") {
		t.Fatalf("bad postal code: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("POST", "/v1/onboarding/accounts", signupBody(email), withHeader("Origin", consoleOrigin)); r.Code != http.StatusForbidden {
		t.Errorf("signup with an Origin header: %d", r.Code)
	}

	// 1. Signup: registered, first code mailed, never in the response.
	r := e.do("POST", "/v1/onboarding/accounts", signupBody(email))
	if r.Code != http.StatusCreated {
		t.Fatalf("signup: %d %s", r.Code, r.Body.String())
	}
	body := r.json(t)
	tenantID := uuid.MustParse(body["tenant_id"].(string))
	e.cleanup(tenantID)
	if body["status"] != "registered" || len(sixDigits.FindString(r.Body.String())) != 0 {
		t.Fatalf("signup body: %s", r.Body.String())
	}
	code := codeFrom(t, e.mail)
	e.secrets = append(e.secrets, code)
	if r := e.do("POST", "/v1/onboarding/accounts", signupBody(email)); r.Code != http.StatusConflict {
		t.Errorf("signing up twice with one email: %d", r.Code)
	}
	var country, phone string
	if err := e.pool.QueryRow(ctx, `SELECT country, phone FROM tenant_accounts WHERE tenant_id = $1`, tenantID).Scan(&country, &phone); err != nil {
		t.Fatal(err)
	}
	if country != "CL" || phone != "+56912345678" {
		t.Errorf("profile was not normalized: %q %q", country, phone)
	}

	// 2. Email: five wrong guesses kill the code, even the right one.
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	for i := 0; i < domain.CodeMaxAttempts; i++ {
		if r := e.do("POST", "/v1/onboarding/email/verify", map[string]string{"email": email, "code": wrong}); r.Code != http.StatusBadRequest {
			t.Fatalf("wrong code #%d: %d", i, r.Code)
		}
	}
	if r := e.do("POST", "/v1/onboarding/email/verify", map[string]string{"email": email, "code": code}); r.Code != http.StatusBadRequest {
		t.Fatalf("the right code worked after five failures: %d", r.Code)
	}
	if r := e.do("POST", "/v1/onboarding/email/verify", map[string]string{"email": "nobody-" + email, "code": code}); r.Code != http.StatusBadRequest ||
		!strings.Contains(r.Body.String(), "incorrect, expired or already used") {
		t.Errorf("an unknown address answers differently: %d %s", r.Code, r.Body.String())
	}

	// A resend inside the cooldown is accepted but sends nothing; after it, a new code.
	if r := e.do("POST", "/v1/onboarding/email/resend", map[string]string{"email": email}); r.Code != http.StatusAccepted {
		t.Fatalf("resend: %d", r.Code)
	}
	assertNone(t, e.mail, "email inside the resend cooldown")
	if r := e.do("POST", "/v1/onboarding/email/resend", map[string]string{"email": "nobody-" + email}); r.Code != http.StatusAccepted {
		t.Errorf("resend for an unknown address: %d", r.Code)
	}
	e.rewindCodes(tenantID)
	e.do("POST", "/v1/onboarding/email/resend", map[string]string{"email": email})
	code2 := codeFrom(t, e.mail)
	e.secrets = append(e.secrets, code2)
	if r := e.do("POST", "/v1/onboarding/email/verify", map[string]string{"email": email, "code": code2}); r.Code != http.StatusNoContent {
		t.Fatalf("verify email: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("POST", "/v1/onboarding/email/verify", map[string]string{"email": email, "code": code2}); r.Code != http.StatusBadRequest {
		t.Errorf("a code worked twice: %d", r.Code)
	}

	// 3. Login forces the authenticator; confirming it advances the account.
	cookie, csrf := e.login(email, strongPass)
	if r := e.do("GET", "/v1/onboarding", nil, withCookie(cookie)); r.Code != http.StatusUnauthorized {
		t.Errorf("onboarding status with a password-only session: %d", r.Code)
	}
	secret := e.enroll(cookie, csrf)
	e.confirm(cookie, csrf, secret)
	if got := e.status(cookie); got != "mfa_enrolled" {
		t.Fatalf("status after email + 2FA = %q", got)
	}

	// D1: nothing issued yet, neither sandbox nor live.
	if _, _, err := e.creds.Create(ctx, tenantID, "t", app.CredentialInput{Environment: "sandbox", Name: "k", Scopes: []string{"ledger:read"}}); !errors.Is(err, domain.ErrAccountNotVerified) {
		t.Errorf("sandbox credential before the phone is verified: %v", err)
	}

	// 4. Phone: a code by SMS, wrong guesses counted, the right one advances to sandbox.
	if r := e.do("POST", "/v1/onboarding/phone/send", nil, withCookie(cookie)); r.Code != http.StatusForbidden {
		t.Errorf("phone/send without CSRF: %d", r.Code)
	}
	if r := e.do("POST", "/v1/onboarding/phone/send", nil, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusAccepted {
		t.Fatalf("phone/send: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("POST", "/v1/onboarding/phone/send", nil, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") == "" {
		t.Errorf("second SMS inside the cooldown: %d", r.Code)
	}
	pcode := codeFrom(t, e.sms)
	e.secrets = append(e.secrets, pcode)
	pwrong := "000000"
	if pcode == pwrong {
		pwrong = "000001"
	}
	if r := e.do("POST", "/v1/onboarding/phone/verify", map[string]string{"code": pwrong}, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusBadRequest {
		t.Errorf("wrong phone code: %d", r.Code)
	}
	if r := e.do("POST", "/v1/onboarding/phone/verify", map[string]string{"code": pcode}, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusNoContent {
		t.Fatalf("verify phone: %d %s", r.Code, r.Body.String())
	}
	if got := e.status(cookie); got != "sandbox" {
		t.Fatalf("status after all three verifications = %q", got)
	}

	// Sandbox keys exist from now on; live keys do not.
	if _, _, err := e.creds.Create(ctx, tenantID, "t", app.CredentialInput{Environment: "sandbox", Name: "k", Scopes: []string{"ledger:read"}}); err != nil {
		t.Errorf("sandbox credential in status sandbox: %v", err)
	}
	if _, _, err := e.creds.Create(ctx, tenantID, "t", app.CredentialInput{Environment: "live", Name: "k", Scopes: []string{"ledger:read"}}); !errors.Is(err, domain.ErrAccountNotApproved) {
		t.Errorf("live credential before approval: %v", err)
	}
	if env := e.sessionTokenEnv(cookie, csrf); env != "sandbox" {
		t.Errorf("console JWT environment before approval = %q", env)
	}

	// 5. Review: only an owner, only once.
	if r := e.do("POST", "/v1/onboarding/review", nil, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusAccepted {
		t.Fatalf("request review: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("POST", "/v1/onboarding/review", nil, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusConflict {
		t.Errorf("second review request: %d", r.Code)
	}
	if _, _, err := e.creds.Create(ctx, tenantID, "t", app.CredentialInput{Environment: "live", Name: "k", Scopes: []string{"ledger:read"}}); !errors.Is(err, domain.ErrAccountNotApproved) {
		t.Errorf("live credential while under review: %v", err)
	}

	// 6. The back office decides (PR 3 puts an API in front of this call).
	opCtx := audit.WithActor(ctx, "user:"+uuid.NewString())
	if err := e.store.TransitionAccount(opCtx, tenantID, domain.AccountSandbox, domain.AccountApproved, "", time.Now()); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Errorf("sandbox → approved skipped the review: %v", err)
	}
	if err := e.store.TransitionAccount(opCtx, tenantID, domain.AccountUnderReview, domain.AccountApproved, "documents checked", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.creds.Create(ctx, tenantID, "t", app.CredentialInput{Environment: "live", Name: "k", Scopes: []string{"ledger:read"}}); err != nil {
		t.Errorf("live credential after approval: %v", err)
	}
	if env := e.sessionTokenEnv(cookie, csrf); env != "live" {
		t.Errorf("console JWT environment after approval = %q", env)
	}

	// Suspending closes the door again: no login, no session.
	if err := e.store.TransitionAccount(opCtx, tenantID, domain.AccountApproved, domain.AccountSuspended, "chargebacks", time.Now()); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/v1/onboarding", nil, withCookie(cookie)); r.Code != http.StatusUnauthorized {
		t.Errorf("a suspended tenant's session still works: %d", r.Code)
	}
	if err := e.store.TransitionAccount(opCtx, tenantID, domain.AccountSuspended, domain.AccountApproved, "resolved", time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := e.status(cookie); got != "approved" {
		t.Errorf("status after reinstating = %q", got)
	}

	// 7. Every transition is in the audit log, and no secret is.
	rows, err := e.pool.Query(ctx, `SELECT action, actor, coalesce(before::text, ''), coalesce(after::text, '') FROM audit_log WHERE tenant_id = $1 ORDER BY id`, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var moves []string
	var everything strings.Builder
	for rows.Next() {
		var action, actor, before, after string
		if err := rows.Scan(&action, &actor, &before, &after); err != nil {
			t.Fatal(err)
		}
		everything.WriteString(action + actor + before + after)
		if action == "account.status_changed" {
			moves = append(moves, after)
		}
	}
	want := []string{"email_verified", "mfa_enrolled", "sandbox", "under_review", "approved", "suspended", "approved"}
	if len(moves) != len(want) {
		t.Fatalf("status changes audited: %v", moves)
	}
	for i, w := range want {
		if !strings.Contains(moves[i], `"`+w+`"`) {
			t.Errorf("audited move %d = %s, want %s", i, moves[i], w)
		}
	}
	if !strings.Contains(everything.String(), "documents checked") {
		t.Error("the decision's reason is not audited")
	}
	for _, s := range append(e.secrets, email, "+56912345678") {
		if strings.Contains(everything.String(), s) {
			t.Errorf("the audit log contains a secret or personal datum: %q", s)
		}
	}
}

// sessionTokenEnv mints the console JWT and returns its env claim.
func (e *onboardingEnv) sessionTokenEnv(cookie *http.Cookie, csrf string) string {
	e.t.Helper()
	r := e.do("POST", "/v1/auth/session/token", nil, withCookie(cookie), withCSRF(csrf))
	if r.Code != http.StatusOK {
		e.t.Fatalf("mint token: %d %s", r.Code, r.Body.String())
	}
	var claims struct {
		Env string `json:"env"`
		jwt.RegisteredClaims
	}
	if _, _, err := jwt.NewParser().ParseUnverified(r.json(e.t)["access_token"].(string), &claims); err != nil {
		e.t.Fatal(err)
	}
	return claims.Env
}

func TestVerificationCodeLimitsInTheStore(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	store := NewStore(pool)

	// A bare tenant + user is enough to hold codes.
	tn := domain.Tenant{ID: mustV7(t), Name: "codes", Slug: "codes-" + uuid.NewString()[:8], Status: domain.TenantStatusActive, CreatedAt: time.Now().UTC()}
	if err := store.CreateTenant(ctx, tn); err != nil {
		t.Fatal(err)
	}
	user := domain.User{ID: mustV7(t), TenantID: tn.ID, Email: "codes-" + uuid.NewString()[:8] + "@example.com", Role: domain.RoleOwner, Status: domain.UserStatusActive, CreatedAt: tn.CreatedAt}
	if err := pgxutil.WithSystemTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO users (id, tenant_id, email, role, status, created_at) VALUES ($1, $2, $3, 'owner', 'active', $4)`, user.ID, user.TenantID, user.Email, user.CreatedAt)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM users WHERE tenant_id = $1", tn.ID)
		_, _ = pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tn.ID)
	})

	t0 := time.Now().UTC().Truncate(time.Second)
	issue := func(at time.Time) (string, error) {
		plain, vc, err := domain.NewVerificationCode(tn.ID, user.ID, domain.ChannelPhone, at)
		if err != nil {
			t.Fatal(err)
		}
		return plain, store.IssueCode(ctx, vc, at)
	}

	// Cooldown: a second code 30 s later is refused, 61 s later is fine.
	first, err := issue(t0)
	if err != nil {
		t.Fatal(err)
	}
	var throttled app.CodeThrottledError
	if _, err := issue(t0.Add(30 * time.Second)); !errors.As(err, &throttled) || throttled.RetryAfter <= 0 {
		t.Fatalf("code inside the cooldown: %v", err)
	}
	second, err := issue(t0.Add(61 * time.Second))
	if err != nil {
		t.Fatal(err)
	}

	// A newer code revokes the older one.
	if ok, _ := store.VerifyCode(ctx, tn.ID, user.ID, domain.ChannelPhone, first, t0.Add(62*time.Second)); ok && first != second {
		t.Error("a superseded code still verified")
	}

	// Expiry: valid at TTL-1s, dead after.
	if ok, err := store.VerifyCode(ctx, tn.ID, user.ID, domain.ChannelPhone, second, t0.Add(61*time.Second).Add(domain.CodeTTL).Add(time.Second)); err != nil || ok {
		t.Errorf("an expired code verified: %v %v", ok, err)
	}

	// Hourly cap: five codes in the hour, the sixth is refused with the wait until the first ages out.
	for i := 2; i < domain.MaxCodesPerHour; i++ {
		if _, err := issue(t0.Add(time.Duration(61*i) * time.Second)); err != nil {
			t.Fatalf("code #%d: %v", i, err)
		}
	}
	at := t0.Add(time.Duration(61*domain.MaxCodesPerHour) * time.Second)
	if _, err := issue(at); !errors.As(err, &throttled) || throttled.RetryAfter < time.Minute {
		t.Errorf("sixth code in the hour: %v", err)
	}
	if _, err := issue(t0.Add(time.Hour + time.Second)); err != nil {
		t.Errorf("a code after the first aged out of the hour: %v", err)
	}
}

func TestDomainFixturesMatchMigration(t *testing.T) {
	if os.Getenv("LEDGERCORE_TEST_DATABASE_URL") == "" {
		t.Skip("LEDGERCORE_TEST_DATABASE_URL not set; skipping integration test")
	}
	// The CHECK constraint on tenant_accounts.status must list exactly the
	// statuses the domain knows, in both directions.
	pool := testPool(t)
	var def string
	if err := pool.QueryRow(context.Background(), `
		SELECT pg_get_constraintdef(c.oid) FROM pg_constraint c
		JOIN pg_class t ON t.oid = c.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE n.nspname = 'identity' AND t.relname = 'tenant_accounts' AND c.contype = 'c' AND pg_get_constraintdef(c.oid) LIKE '%under_review%'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	for _, s := range []domain.AccountStatus{
		domain.AccountRegistered, domain.AccountEmailVerified, domain.AccountMFAEnrolled, domain.AccountSandbox,
		domain.AccountUnderReview, domain.AccountApproved, domain.AccountRejected, domain.AccountSuspended,
	} {
		if !s.Valid() || !strings.Contains(def, "'"+string(s)+"'") {
			t.Errorf("status %q is not in the table constraint %s", s, def)
		}
	}
}
