// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// End-to-end tests of the back office (roadmap 7.5): the review queue, the
// decisions with their reasons and audit trail, and who may do any of it. Real
// store, services and HTTP handler against PostgreSQL under the NOBYPASSRLS role.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// operator invites a platform operator with the admin token, has them accept,
// sign in and enrol the mandatory authenticator, and returns their session.
func (e *onboardingEnv) operator() (cookie *http.Cookie, csrf string, userID string) {
	e.t.Helper()
	email := e.email("operator")
	r := e.do("POST", "/v1/platform/operators", map[string]string{"email": email}, withHeader("X-Admin-Token", adminToken))
	if r.Code != http.StatusCreated {
		e.t.Fatalf("invite operator: %d %s", r.Code, r.Body.String())
	}
	userID = r.json(e.t)["id"].(string)
	e.t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), "DELETE FROM users WHERE email = $1", email) })
	tok := e.mail.token(e.t)
	e.secrets = append(e.secrets, tok)
	if r := e.do("POST", "/v1/auth/invitations/accept", map[string]string{"token": tok, "password": strongPass}); r.Code != http.StatusOK {
		e.t.Fatalf("operator accepts: %d %s", r.Code, r.Body.String())
	}
	cookie, csrf = e.login(email, strongPass)
	e.confirm(cookie, csrf, e.enroll(cookie, csrf))
	return cookie, csrf, userID
}

// tenantOwner is a tenant's owner with an active session (authenticator enrolled).
func (e *onboardingEnv) tenantOwner(name string) (cookie *http.Cookie, csrf string) {
	e.t.Helper()
	tn := e.tenant(name)
	cookie, csrf = e.ownerSession(tn, e.email(name+"-owner"))
	e.confirm(cookie, csrf, e.enroll(cookie, csrf))
	return cookie, csrf
}

// queued signs a company up through the public endpoint and puts it in the
// review queue, as the verification steps would have.
func (e *onboardingEnv) queued(name string) uuid.UUID {
	e.t.Helper()
	body := signupBody(e.email(name))
	body["profile"].(map[string]string)["legal_name"] = name + " SpA"
	r := e.do("POST", "/v1/onboarding/accounts", body)
	if r.Code != http.StatusCreated {
		e.t.Fatalf("signup: %d %s", r.Code, r.Body.String())
	}
	id := uuid.MustParse(r.json(e.t)["tenant_id"].(string))
	e.cleanup(id)
	<-e.mail // the verification email
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE tenant_accounts SET status = 'under_review', submitted_at = now() WHERE tenant_id = $1`, id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func ids(list []any) map[string]bool {
	m := map[string]bool{}
	for _, a := range list {
		m[a.(map[string]any)["tenant_id"].(string)] = true
	}
	return m
}

func TestBackOfficeReviewDesk(t *testing.T) {
	e := newOnboardingEnv(t)
	ctx := context.Background()
	op, opCSRF, opID := e.operator()
	subject := e.queued("subject")
	other := e.queued("other")
	base := "/v1/backoffice/accounts"

	// Who may use the desk: nobody anonymous, no tenant role, however powerful.
	if r := e.do("GET", base, nil); r.Code != http.StatusUnauthorized {
		t.Errorf("queue without a session: %d", r.Code)
	}
	owner, ownerCSRF := e.tenantOwner("bo-tenant")
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"GET", base, nil},
		{"GET", base + "/" + subject.String(), nil},
		{"POST", base + "/" + subject.String() + "/decision", map[string]string{"decision": "approve", "reason": "mine"}},
	} {
		if r := e.do(c.method, c.path, c.body, withCookie(owner), withCSRF(ownerCSRF)); r.Code != http.StatusForbidden {
			t.Errorf("tenant owner %s %s: %d", c.method, c.path, r.Code)
		}
	}
	if st, _ := e.status2(subject); st != "under_review" {
		t.Fatalf("a tenant owner changed an account: %s", st)
	}

	// Staff are never made by a tenant.
	if r := e.do("POST", "/v1/users/invitations", map[string]string{"email": e.email("sneaky"), "role": "platform_operator"}, withCookie(owner), withCSRF(ownerCSRF)); r.Code != http.StatusForbidden {
		t.Errorf("a tenant owner invited platform staff: %d", r.Code)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO users (id, tenant_id, email, role, status) VALUES (gen_random_uuid(), $1, $2, 'platform_operator', 'active')`, subject, e.email("direct")); err == nil {
		t.Error("the database accepted a platform operator outside the platform tenant")
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO users (id, tenant_id, email, role, status) VALUES (gen_random_uuid(), $1, $2, 'owner', 'active')`, domain.PlatformTenantID, e.email("direct2")); err == nil {
		t.Error("the database accepted a tenant role inside the platform tenant")
	}
	// And an operator is not a tenant user: the tenant endpoints refuse them.
	for _, path := range []string{"/v1/users", "/v1/api-credentials"} {
		if r := e.do("GET", path, nil, withCookie(op)); r.Code != http.StatusForbidden {
			t.Errorf("operator GET %s: %d", path, r.Code)
		}
	}
	if r := e.do("POST", "/v1/onboarding/phone/send", nil, withCookie(op), withCSRF(opCSRF)); r.Code != http.StatusForbidden {
		t.Errorf("operator sending a phone code: %d", r.Code)
	}

	// The queue: oldest first, only under_review by default, never the platform tenant.
	r := e.do("GET", base, nil, withCookie(op))
	if r.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", r.Code, r.Body.String())
	}
	got := ids(r.json(t)["data"].([]any))
	if !got[subject.String()] || !got[other.String()] {
		t.Errorf("queue misses the accounts under review: %v", got)
	}
	all := e.do("GET", base+"?status=all&limit=200", nil, withCookie(op))
	for _, a := range all.json(t)["data"].([]any) {
		if a.(map[string]any)["slug"] == "ledgercore-platform" {
			t.Error("the platform tenant appears in the queue")
		}
	}
	if r := e.do("GET", base+"?status=approved", nil, withCookie(op)); ids(r.json(t)["data"].([]any))[subject.String()] {
		t.Error("an account under review shows in the approved list")
	}
	for _, q := range []string{"?status=bogus", "?limit=0x", "?limit=9999", "?cursor=x"} {
		if r := e.do("GET", base+q, nil, withCookie(op)); r.Code != http.StatusBadRequest {
			t.Errorf("queue%s: %d", q, r.Code)
		}
	}

	// Detail: the data the operator decides on, and the audited history.
	r = e.do("GET", base+"/"+subject.String(), nil, withCookie(op))
	d := r.json(t)
	if r.Code != http.StatusOK || d["owner_email"] != e.email("subject") || d["profile"].(map[string]any)["tax_id"] != "76123456-7" {
		t.Fatalf("detail: %d %s", r.Code, r.Body.String())
	}
	if h := d["history"].([]any); len(h) == 0 || h[0].(map[string]any)["action"] != "account.register" {
		t.Errorf("history: %v", d["history"])
	}
	if r := e.do("GET", base+"/"+domain.PlatformTenantID.String(), nil, withCookie(op)); r.Code != http.StatusNotFound {
		t.Errorf("detail of the platform tenant: %d", r.Code)
	}
	if r := e.do("GET", base+"/"+uuid.NewString(), nil, withCookie(op)); r.Code != http.StatusNotFound {
		t.Errorf("detail of an unknown tenant: %d", r.Code)
	}

	// Decisions: a reason every time, the right starting status, CSRF.
	decide := func(id uuid.UUID, body map[string]string, opts ...opt) resp {
		return e.do("POST", base+"/"+id.String()+"/decision", body, append([]opt{withCookie(op), withCSRF(opCSRF)}, opts...)...)
	}
	if r := e.do("POST", base+"/"+subject.String()+"/decision", map[string]string{"decision": "approve", "reason": "ok"}, withCookie(op)); r.Code != http.StatusForbidden {
		t.Errorf("decision without CSRF: %d", r.Code)
	}
	for name, body := range map[string]map[string]string{
		"no reason":      {"decision": "approve"},
		"blank reason":   {"decision": "approve", "reason": "   "},
		"long reason":    {"decision": "approve", "reason": strings.Repeat("x", 1001)},
		"unknown action": {"decision": "delete", "reason": "x"},
	} {
		if r := decide(subject, body); r.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, r.Code)
		}
	}
	if r := decide(subject, map[string]string{"decision": "suspend", "reason": "too early"}); r.Code != http.StatusConflict {
		t.Errorf("suspending an account that is not approved: %d", r.Code)
	}
	if r := decide(domain.PlatformTenantID, map[string]string{"decision": "suspend", "reason": "x"}); r.Code != http.StatusNotFound {
		t.Errorf("deciding on the platform tenant: %d", r.Code)
	}

	if r := decide(other, map[string]string{"decision": "reject", "reason": "documents do not match"}); r.Code != http.StatusOK || r.json(t)["status"] != "rejected" || r.json(t)["decision_reason"] != "documents do not match" {
		t.Fatalf("reject: %d %s", r.Code, r.Body.String())
	}
	r = decide(subject, map[string]string{"decision": "approve", "reason": "checked the registry"})
	if r.Code != http.StatusOK || r.json(t)["status"] != "approved" || r.json(t)["decided_by"] != "user:"+opID {
		t.Fatalf("approve: %d %s", r.Code, r.Body.String())
	}
	if r := decide(subject, map[string]string{"decision": "approve", "reason": "again"}); r.Code != http.StatusConflict {
		t.Errorf("approving twice: %d", r.Code)
	}
	if r := decide(subject, map[string]string{"decision": "reject", "reason": "changed my mind"}); r.Code != http.StatusConflict {
		t.Errorf("rejecting an approved account: %d", r.Code)
	}
	if got := e.do("GET", base, nil, withCookie(op)).json(t)["data"].([]any); ids(got)[subject.String()] || ids(got)[other.String()] {
		t.Error("decided accounts are still in the review queue")
	}

	// Suspension reaches the tenant: nobody of that tenant gets in, then they do again.
	if r := decide(subject, map[string]string{"decision": "suspend", "reason": "chargebacks"}); r.Code != http.StatusOK || r.json(t)["status"] != "suspended" {
		t.Fatalf("suspend: %d %s", r.Code, r.Body.String())
	}
	var tenantStatus string
	if err := e.pool.QueryRow(ctx, `SELECT status FROM tenants WHERE id = $1`, subject).Scan(&tenantStatus); err != nil || tenantStatus != "suspended" {
		t.Errorf("tenant status after suspending: %q %v", tenantStatus, err)
	}
	if r := decide(subject, map[string]string{"decision": "reinstate", "reason": "resolved"}); r.Code != http.StatusOK || r.json(t)["status"] != "approved" {
		t.Fatalf("reinstate: %d %s", r.Code, r.Body.String())
	}
	if err := e.pool.QueryRow(ctx, `SELECT status FROM tenants WHERE id = $1`, subject).Scan(&tenantStatus); err != nil || tenantStatus != "active" {
		t.Errorf("tenant status after reinstating: %q %v", tenantStatus, err)
	}

	// Every decision is in the audit log with the operator as actor and the reason.
	rows, err := e.pool.Query(ctx, `SELECT actor, after::text FROM audit_log WHERE tenant_id = $1 AND action = 'account.status_changed' ORDER BY id`, subject)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var trail []string
	for rows.Next() {
		var actor, after string
		if err := rows.Scan(&actor, &after); err != nil {
			t.Fatal(err)
		}
		trail = append(trail, actor+" "+after)
	}
	want := []string{"checked the registry", "chargebacks", "resolved"}
	if len(trail) != len(want) {
		t.Fatalf("audited decisions: %v", trail)
	}
	for i, reason := range want {
		if !strings.HasPrefix(trail[i], "user:"+opID+" ") || !strings.Contains(trail[i], reason) {
			t.Errorf("audit row %d = %s", i, trail[i])
		}
	}
}

func (e *onboardingEnv) status2(tenantID uuid.UUID) (string, error) {
	var st string
	err := e.pool.QueryRow(context.Background(), `SELECT status FROM tenant_accounts WHERE tenant_id = $1`, tenantID).Scan(&st)
	return st, err
}
