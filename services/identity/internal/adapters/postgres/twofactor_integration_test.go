// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// End-to-end tests of the mandatory TOTP second factor (roadmap 7.3): real
// store, real service, real HTTP handler, PostgreSQL under the NOBYPASSRLS role.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// codeAt is what an authenticator shows `steps` 30-second steps from now. The
// real clock is in use, so tests stay inside the +-1 window.
func codeAt(t *testing.T, secretB32 string, steps int64) string {
	t.Helper()
	raw, err := domain.DecodeTOTPSecret(secretB32)
	if err != nil {
		t.Fatal(err)
	}
	return domain.TOTPCode(raw, domain.TOTPCounter(time.Now())+steps)
}

// fromIP makes a request come from its own address, so the per-IP lockout of
// one test never reaches another.
func fromIP(ip string) opt { return func(r *http.Request) { r.RemoteAddr = ip + ":1" } }

func (e *env) enroll(cookie *http.Cookie, csrf string) string {
	e.t.Helper()
	r := e.do("POST", "/v1/auth/2fa/enrollment", nil, withCookie(cookie), withCSRF(csrf))
	if r.Code != http.StatusOK {
		e.t.Fatalf("enrollment: %d %s", r.Code, r.Body.String())
	}
	if r.Header().Get("Cache-Control") != "no-store" {
		e.t.Error("the enrolment response is cacheable")
	}
	secret := r.json(e.t)["secret"].(string)
	e.secrets = append(e.secrets, secret)
	return secret
}

func (e *env) confirm(cookie *http.Cookie, csrf, secret string) []string {
	e.t.Helper()
	r := e.do("POST", "/v1/auth/2fa/enrollment/confirm", map[string]string{"code": codeAt(e.t, secret, 0)}, withCookie(cookie), withCSRF(csrf))
	if r.Code != http.StatusOK {
		e.t.Fatalf("confirm: %d %s", r.Code, r.Body.String())
	}
	var codes []string
	for _, c := range r.json(e.t)["recovery_codes"].([]any) {
		codes = append(codes, c.(string))
	}
	e.secrets = append(e.secrets, codes...)
	return codes
}

func TestMandatoryTotpEnrolmentAndLoginOverHTTP(t *testing.T) {
	e := newEnvWith(t, true)
	tn := e.tenant("tfa")
	email := e.email("owner")
	cookie, csrf := e.ownerSession(tn, email)

	// 1. The password alone opens nothing: the session is password_verified.
	r := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": strongPass}, fromIP("198.51.110.1"))
	body := r.json(t)
	if body["state"] != "password_verified" || body["second_factor"] != "enroll" {
		t.Fatalf("login body: %v", body)
	}
	for _, path := range []string{"/v1/auth/session", "/v1/users"} {
		if r := e.do("GET", path, nil, withCookie(cookie)); r.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with an unverified session: %d", path, r.Code)
		}
	}
	if r := e.do("POST", "/v1/auth/session/token", nil, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusUnauthorized {
		t.Errorf("a token was minted for an unverified session: %d", r.Code)
	}

	// 2. Enrolment is idempotent, also under concurrency, and needs the CSRF header.
	if r := e.do("POST", "/v1/auth/2fa/enrollment", nil, withCookie(cookie)); r.Code != http.StatusForbidden {
		t.Errorf("enrolment without CSRF: %d", r.Code)
	}
	var wg sync.WaitGroup
	seen := make([]string, 6)
	for i := range seen {
		wg.Add(1)
		go func() { // the first requests race to create the pending secret
			defer wg.Done()
			seen[i] = e.do("POST", "/v1/auth/2fa/enrollment", nil, withCookie(cookie), withCSRF(csrf)).json(t)["secret"].(string)
		}()
	}
	wg.Wait()
	secret := e.enroll(cookie, csrf)
	for _, s := range seen {
		if s != secret {
			t.Fatalf("a repeated enrolment request returned another secret: %q vs %q", s, secret)
		}
	}
	st := e.do("GET", "/v1/auth/2fa", nil, withCookie(cookie)).json(t)
	if st["state"] != "password_verified" || st["enabled"] != false || st["csrf_token"] != csrf {
		t.Errorf("status before confirming: %v", st)
	}

	// 3. The secret is sealed at rest.
	var stored string
	if err := e.pool.QueryRow(context.Background(), `SELECT secret_enc FROM user_totp WHERE tenant_id = $1`, tn.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "enc:v1:") || strings.Contains(stored, secret) {
		t.Errorf("secret_enc is not sealed: %q", stored)
	}

	// 4. Confirm: a wrong code activates nothing, the right one opens the session.
	if r := e.do("POST", "/v1/auth/2fa/enrollment/confirm", map[string]string{"code": "000000"}, withCookie(cookie), withCSRF(csrf), fromIP("198.51.110.2")); r.Code != http.StatusUnauthorized {
		t.Errorf("wrong confirmation code: %d", r.Code)
	}
	if r := e.do("GET", "/v1/users", nil, withCookie(cookie)); r.Code != http.StatusUnauthorized {
		t.Errorf("active after a wrong code: %d", r.Code)
	}
	codes := e.confirm(cookie, csrf, secret)
	if len(codes) != 10 {
		t.Fatalf("%d recovery codes", len(codes))
	}
	if r := e.do("GET", "/v1/users", nil, withCookie(cookie)); r.Code != http.StatusOK {
		t.Fatalf("session still closed after enrolling: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("GET", "/v1/auth/session", nil, withCookie(cookie)); r.json(t)["user"].(map[string]any)["two_factor_enabled"] != true {
		t.Errorf("session body misses two_factor_enabled: %s", r.Body.String())
	}
	if r := e.do("POST", "/v1/auth/2fa/enrollment", nil, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusConflict {
		t.Errorf("re-enrolling an enrolled user: %d", r.Code)
	}

	// 5. Next login asks for the code. The enrolment spent this step, so the
	// following one (inside the +-1 window) is used; it works once.
	login := func(ip string) (*http.Cookie, string) {
		r := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": strongPass}, fromIP(ip))
		if r.Code != http.StatusOK || r.json(t)["second_factor"] != "verify" {
			t.Fatalf("login: %d %s", r.Code, r.Body.String())
		}
		c := r.sessionCookie()
		e.secrets = append(e.secrets, c.Value)
		return c, r.json(t)["csrf_token"].(string)
	}
	verify := func(c *http.Cookie, csrf string, body map[string]string, ip string) resp {
		return e.do("POST", "/v1/auth/2fa/verify", body, withCookie(c), withCSRF(csrf), fromIP(ip))
	}
	c2, csrf2 := login("198.51.110.3")
	if r := verify(c2, csrf2, map[string]string{"code": "000000"}, "198.51.110.3"); r.Code != http.StatusUnauthorized {
		t.Errorf("wrong code at login: %d", r.Code)
	}
	if r := verify(c2, csrf2, map[string]string{"code": "123456", "recovery_code": "x"}, "198.51.110.3"); r.Code != http.StatusBadRequest {
		t.Errorf("code and recovery_code together: %d", r.Code)
	}
	next := codeAt(t, secret, 1)
	if r := verify(c2, csrf2, map[string]string{"code": next}, "198.51.110.3"); r.Code != http.StatusOK || r.json(t)["state"] != "active" {
		t.Fatalf("right code: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("GET", "/v1/users", nil, withCookie(c2)); r.Code != http.StatusOK {
		t.Errorf("session not active after verifying: %d", r.Code)
	}
	// The same code on another login is refused, as is the enrolment's one.
	c3, csrf3 := login("198.51.110.4")
	for _, spent := range []string{next, codeAt(t, secret, 0)} {
		if r := verify(c3, csrf3, map[string]string{"code": spent}, "198.51.110.4"); r.Code != http.StatusUnauthorized {
			t.Errorf("a spent code was accepted again: %d", r.Code)
		}
	}

	// 6. Recovery codes work once each, in any case/format.
	r = verify(c3, csrf3, map[string]string{"recovery_code": strings.ToLower(strings.ReplaceAll(codes[0], "-", " "))}, "198.51.110.4")
	if r.Code != http.StatusOK || r.json(t)["recovery_codes_remaining"] != float64(9) {
		t.Fatalf("recovery code: %d %s", r.Code, r.Body.String())
	}
	c4, csrf4 := login("198.51.110.5")
	if r := verify(c4, csrf4, map[string]string{"recovery_code": codes[0]}, "198.51.110.5"); r.Code != http.StatusUnauthorized {
		t.Errorf("a recovery code worked twice: %d", r.Code)
	}

	// 7. Regenerating needs a code of the authenticator, from an active session.
	if r := e.do("POST", "/v1/auth/2fa/recovery-codes", map[string]string{"code": codeAt(t, secret, -1)}, withCookie(c4), withCSRF(csrf4)); r.Code != http.StatusUnauthorized {
		t.Errorf("regenerating from an unverified session: %d", r.Code)
	}
	if r := e.do("POST", "/v1/auth/2fa/recovery-codes", map[string]string{"code": "000000"}, withCookie(c3), withCSRF(csrf3), fromIP("198.51.110.4")); r.Code != http.StatusUnauthorized {
		t.Errorf("regenerating with a wrong code: %d", r.Code)
	}
	// (The happy path needs a step newer than every one spent above; it is
	// covered with a controlled clock in the app tests.)
	if r := e.do("POST", "/v1/auth/2fa/recovery-codes", map[string]string{"code": codeAt(t, secret, 0)}, withCookie(c3), withCSRF(csrf3), fromIP("198.51.110.4")); r.Code != http.StatusUnauthorized {
		t.Errorf("regenerating with a spent code: %d", r.Code)
	}

	e.assertAuditHasNoSecrets(tn.ID, "2fa.enrollment_started", "2fa.enrolled", "2fa.verified", "2fa.failed", "2fa.recovery_used", "login.success")
}

func TestTotpFailuresUseTheProgressiveLockout(t *testing.T) {
	e := newEnvWith(t, true)
	tn := e.tenant("tfalock")
	email := e.email("owner")
	cookie, csrf := e.ownerSession(tn, email)
	secret := e.enroll(cookie, csrf)
	e.confirm(cookie, csrf, secret)

	// A pending session opened before the lockout starts.
	r0 := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": strongPass}, fromIP("198.51.111.100"))
	c0, cs0 := r0.sessionCookie(), r0.json(t)["csrf_token"].(string)

	// Each wrong code is counted against the account whatever the session or IP.
	var last resp
	for i := 0; i <= domain.FreeAccountAttempts; i++ {
		r := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": strongPass}, fromIP("198.51.111."+string(rune('1'+i))))
		if r.Code != http.StatusOK {
			t.Fatalf("login %d: %d %s", i, r.Code, r.Body.String())
		}
		c, cs := r.sessionCookie(), r.json(t)["csrf_token"].(string)
		last = e.do("POST", "/v1/auth/2fa/verify", map[string]string{"code": "000000"}, withCookie(c), withCSRF(cs), fromIP("198.51.111."+string(rune('1'+i))))
		if last.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, last.Code)
		}
	}
	// Locked: the right password is not even looked at.
	r := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": strongPass}, fromIP("198.51.111.9"))
	if r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") == "" {
		t.Errorf("login during the lockout: %d retry-after=%q", r.Code, r.Header().Get("Retry-After"))
	}
	// And a verify on a pending session opened earlier is refused too, even with the right code.
	r = e.do("POST", "/v1/auth/2fa/verify", map[string]string{"code": codeAt(t, secret, 1)}, withCookie(c0), withCSRF(cs0), fromIP("198.51.111.9"))
	if r.Code != http.StatusTooManyRequests {
		t.Errorf("verify during the lockout: %d", r.Code)
	}
	e.assertAuditHasNoSecrets(tn.ID, "2fa.failed")
}

func TestResetTwoFactorOverHTTP(t *testing.T) {
	e := newEnvWith(t, true)
	tn := e.tenant("tfareset")
	ownerEmail := e.email("owner")
	ocookie, ocsrf := e.ownerSession(tn, ownerEmail)
	osecret := e.enroll(ocookie, ocsrf)
	e.confirm(ocookie, ocsrf, osecret)

	// Invite an operator and an admin; both enrol.
	enrolUser := func(name, role string) (string, *http.Cookie, string, string) {
		email := e.email(name)
		r := e.do("POST", "/v1/users/invitations", map[string]string{"email": email, "role": role}, withCookie(ocookie), withCSRF(ocsrf))
		if r.Code != http.StatusCreated {
			t.Fatalf("invite %s: %d %s", name, r.Code, r.Body.String())
		}
		id := r.json(t)["id"].(string)
		tok := e.mail.token(t)
		e.secrets = append(e.secrets, tok, otherPass)
		if r := e.do("POST", "/v1/auth/invitations/accept", map[string]string{"token": tok, "password": otherPass}); r.Code != http.StatusOK {
			t.Fatalf("accept %s: %d", name, r.Code)
		}
		c, cs := e.login(email, otherPass)
		secret := e.enroll(c, cs)
		e.confirm(c, cs, secret)
		return id, c, cs, email
	}
	opID, opCookie, _, opEmail := enrolUser("op", "operator")
	adminID, adminCookie, adminCSRF, _ := enrolUser("adm", "admin")

	users := e.do("GET", "/v1/users", nil, withCookie(ocookie)).json(t)["data"].([]any)
	enabled := 0
	for _, u := range users {
		if u.(map[string]any)["two_factor_enabled"] == true {
			enabled++
		}
	}
	if enabled != 3 {
		t.Errorf("users list shows %d users with 2FA, want 3", enabled)
	}

	ownerID := e.do("GET", "/v1/auth/session", nil, withCookie(ocookie)).json(t)["user"].(map[string]any)["id"].(string)
	del := func(c *http.Cookie, cs, id string) resp {
		return e.do("DELETE", "/v1/users/"+id+"/2fa", nil, withCookie(c), withCSRF(cs))
	}
	// An admin cannot touch the owner (or themselves); the operator cannot touch anyone.
	if r := del(adminCookie, adminCSRF, ownerID); r.Code != http.StatusForbidden {
		t.Errorf("admin resetting the owner: %d", r.Code)
	}
	if r := del(adminCookie, adminCSRF, adminID); r.Code != http.StatusForbidden {
		t.Errorf("admin resetting themselves: %d", r.Code)
	}
	if r := del(ocookie, ocsrf, ownerID); r.Code != http.StatusForbidden {
		t.Errorf("owner resetting themselves: %d", r.Code)
	}
	if r := e.do("DELETE", "/v1/users/"+opID+"/2fa", nil, withCookie(ocookie)); r.Code != http.StatusForbidden {
		t.Errorf("reset without CSRF: %d", r.Code)
	}
	if r := del(ocookie, ocsrf, "00000000-0000-0000-0000-000000000000"); r.Code != http.StatusNotFound {
		t.Errorf("resetting an unknown user: %d", r.Code)
	}

	// The owner resets the operator: their session dies and they must enrol again.
	if r := del(ocookie, ocsrf, opID); r.Code != http.StatusNoContent {
		t.Fatalf("owner resets the operator: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("GET", "/v1/auth/session", nil, withCookie(opCookie)); r.Code != http.StatusUnauthorized {
		t.Errorf("the reset user's session survived: %d", r.Code)
	}
	r := e.do("POST", "/v1/auth/login", map[string]string{"email": opEmail, "password": otherPass}, fromIP("198.51.112.1"))
	if r.Code != http.StatusOK || r.json(t)["second_factor"] != "enroll" {
		t.Errorf("login after reset: %d %s", r.Code, r.Body.String())
	}
	var rows int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT (SELECT count(*) FROM user_totp WHERE user_id = $1) + (SELECT count(*) FROM user_recovery_codes WHERE user_id = $1)`, opID).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("reset left %d rows behind (%v)", rows, err)
	}

	// The audit row names the owner as the actor, not the reset user.
	var actor, resource string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT actor, resource_id FROM audit_log WHERE tenant_id = $1 AND action = '2fa.reset'`, tn.ID).Scan(&actor, &resource); err != nil {
		t.Fatal(err)
	}
	if actor != "user:"+ownerID || resource != opID {
		t.Errorf("2fa.reset audited as actor=%q resource=%q", actor, resource)
	}
	e.assertAuditHasNoSecrets(tn.ID, "2fa.reset", "2fa.enrolled")
}
