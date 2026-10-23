// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// End-to-end test of passkeys (WebAuthn) as a second factor: real store, real
// service, real HTTP handlers, PostgreSQL under the NOBYPASSRLS role.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/testauthn"
)

func TestPasskeyLifecycleOverHTTP(t *testing.T) {
	e := newEnvWith(t, true)
	tn := e.tenant("pk")
	email := e.email("owner")
	cookie, csrf := e.ownerSession(tn, email)
	secret := e.enroll(cookie, csrf)
	e.confirm(cookie, csrf, secret)
	k := testauthn.New(t, "console.example.test", "https://console.example.test")

	// 1. Adding a passkey needs a fresh TOTP code.
	begin := "/v1/auth/passkeys/registration"
	if r := e.do("POST", begin, map[string]string{"code": "000000"}, withCookie(cookie), withCSRF(csrf), fromIP("198.51.111.1")); r.Code != http.StatusUnauthorized {
		t.Fatalf("registration with a wrong code: %d %s", r.Code, r.Body.String())
	}
	r := e.do("POST", begin, map[string]string{"code": codeAt(t, secret, 1)}, withCookie(cookie), withCSRF(csrf))
	if r.Code != http.StatusOK || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("begin registration: %d %s", r.Code, r.Body.String())
	}
	b := r.json(t)
	finish := map[string]any{"challenge_id": b["challenge_id"], "name": "Laptop", "credential": json.RawMessage(k.Register(t, b["options"]))}
	if r := e.do("POST", begin+"/finish", finish, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusCreated {
		t.Fatalf("finish registration: %d %s", r.Code, r.Body.String())
	}
	// The challenge worked once.
	if r := e.do("POST", begin+"/finish", finish, withCookie(cookie), withCSRF(csrf)); r.Code != http.StatusBadRequest {
		t.Errorf("replayed registration: %d", r.Code)
	}
	list := e.do("GET", "/v1/auth/passkeys", nil, withCookie(cookie)).json(t)["data"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "Laptop" {
		t.Fatalf("passkeys: %v", list)
	}
	passkeyID := list[0].(map[string]any)["id"].(string)
	if st := e.do("GET", "/v1/auth/2fa", nil, withCookie(cookie)).json(t); st["passkeys"] != float64(1) {
		t.Errorf("status: %v", st)
	}

	// 2. A new login is closed until the passkey answers.
	lr := e.do("POST", "/v1/auth/login", map[string]string{"email": email, "password": strongPass}, fromIP("198.51.111.2"))
	c2, csrf2 := lr.sessionCookie(), lr.json(t)["csrf_token"].(string)
	if r := e.do("GET", "/v1/users", nil, withCookie(c2)); r.Code != http.StatusUnauthorized {
		t.Fatalf("session open before the second factor: %d", r.Code)
	}
	challenge := func(c *http.Cookie, token string) map[string]any {
		r := e.do("POST", "/v1/auth/passkeys/assertion", nil, withCookie(c), withCSRF(token))
		if r.Code != http.StatusOK {
			t.Fatalf("assertion challenge: %d %s", r.Code, r.Body.String())
		}
		return r.json(t)
	}
	body := func(ch map[string]any, origin string) map[string]any {
		return map[string]any{"passkey": map[string]any{
			"challenge_id": ch["challenge_id"], "credential": json.RawMessage(k.Assert(t, ch["options"], origin)),
		}}
	}
	ch := challenge(c2, csrf2)
	if r := e.do("POST", "/v1/auth/2fa/verify", body(ch, "https://evil.example"), withCookie(c2), withCSRF(csrf2), fromIP("198.51.111.2")); r.Code != http.StatusUnauthorized {
		t.Fatalf("assertion from another origin: %d %s", r.Code, r.Body.String())
	}
	ch = challenge(c2, csrf2)
	if r := e.do("POST", "/v1/auth/2fa/verify", body(ch, k.Origin), withCookie(c2), withCSRF(csrf2), fromIP("198.51.111.2")); r.Code != http.StatusOK {
		t.Fatalf("login with the passkey: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("GET", "/v1/users", nil, withCookie(c2)); r.Code != http.StatusOK {
		t.Fatalf("session closed after the passkey: %d", r.Code)
	}

	// 3. Step-up with the passkey buys an elevated token.
	ch = challenge(c2, csrf2)
	r = e.do("POST", "/v1/auth/2fa/step-up", body(ch, k.Origin), withCookie(c2), withCSRF(csrf2), fromIP("198.51.111.2"))
	if r.Code != http.StatusOK || r.json(t)["access_token"] == "" {
		t.Fatalf("step-up with the passkey: %d %s", r.Code, r.Body.String())
	}
	// Sending a code and a passkey together is refused.
	both := body(ch, k.Origin)
	both["code"] = "123456"
	if r := e.do("POST", "/v1/auth/2fa/step-up", both, withCookie(c2), withCSRF(csrf2)); r.Code != http.StatusBadRequest {
		t.Errorf("code and passkey together: %d", r.Code)
	}

	// 4. Revoked, it is gone and cannot be challenged.
	if r := e.do("DELETE", "/v1/auth/passkeys/"+passkeyID, nil, withCookie(c2), withCSRF(csrf2)); r.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("DELETE", "/v1/auth/passkeys/"+passkeyID, nil, withCookie(c2), withCSRF(csrf2)); r.Code != http.StatusNotFound {
		t.Errorf("revoking twice: %d", r.Code)
	}
	if r := e.do("POST", "/v1/auth/passkeys/assertion", nil, withCookie(c2), withCSRF(csrf2)); r.Code != http.StatusConflict {
		t.Errorf("challenge without passkeys: %d", r.Code)
	}

	// 5. The audit log (hash chained) has the trail and no credential.
	e.assertAuditHasNoSecrets(tn.ID, "2fa.passkey_added", "2fa.verified", "2fa.step_up", "2fa.passkey_revoked")
	var problems int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM verify_audit_chain($1)`, tn.ID).Scan(&problems); err != nil || problems != 0 {
		t.Errorf("audit chain: %d problems, err=%v", problems, err)
	}
}
