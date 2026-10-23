// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

// End-to-end tests of the integration-secret desk (roadmap 7.9): who may use
// it, that no response, row or audit entry holds a value in the clear, and that
// rotations land in the platform tenant's audit chain.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

func TestIntegrationSecretDesk(t *testing.T) {
	e := newOnboardingEnv(t)
	ctx := context.Background()
	op, csrf, opID := e.operator()
	owner, ownerCSRF := e.tenantOwner("int-tenant")
	t.Cleanup(func() {
		_, _ = e.pool.Exec(ctx, `DELETE FROM integration_secrets WHERE provider = 'smtp'`)
	})
	_, _ = e.pool.Exec(ctx, `DELETE FROM integration_secrets WHERE provider = 'smtp'`)
	path := "/v1/backoffice/integrations/smtp/live/password"
	const plain = "hunter2-very-secret"

	// Nobody but a platform operator, and writes need the CSRF token.
	if r := e.do("GET", "/v1/backoffice/integrations", nil); r.Code != http.StatusUnauthorized {
		t.Errorf("anonymous list: %d", r.Code)
	}
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		p := path
		if m == "GET" {
			p = "/v1/backoffice/integrations"
		}
		if r := e.do(m, p, map[string]string{"secret": plain}, withCookie(owner), withCSRF(ownerCSRF)); r.Code != http.StatusForbidden {
			t.Errorf("tenant owner %s: %d", m, r.Code)
		}
	}
	if r := e.do("PUT", path, map[string]string{"secret": plain}, withCookie(op)); r.Code != http.StatusForbidden {
		t.Errorf("PUT without CSRF: %d", r.Code)
	}

	// Contract: unknown provider, key or environment, empty value.
	for _, p := range []string{"/v1/backoffice/integrations/nope/live/host", "/v1/backoffice/integrations/smtp/prod/host", "/v1/backoffice/integrations/smtp/live/bogus"} {
		if r := e.do("PUT", p, map[string]string{"secret": "x"}, withCookie(op), withCSRF(csrf)); r.Code != http.StatusBadRequest {
			t.Errorf("PUT %s: %d", p, r.Code)
		}
	}
	if r := e.do("PUT", path, map[string]string{"secret": ""}, withCookie(op), withCSRF(csrf)); r.Code != http.StatusBadRequest {
		t.Errorf("empty secret: %d", r.Code)
	}

	// Set, then rotate: 201 then 200, and the response never carries the value.
	r := e.do("PUT", path, map[string]string{"secret": plain}, withCookie(op), withCSRF(csrf))
	if r.Code != http.StatusCreated || strings.Contains(r.Body.String(), plain) {
		t.Fatalf("set: %d %s", r.Code, r.Body.String())
	}
	if r := e.do("PUT", path, map[string]string{"secret": plain + "-2"}, withCookie(op), withCSRF(csrf)); r.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", r.Code, r.Body.String())
	}

	// Sealed at rest.
	var sealed string
	if err := e.pool.QueryRow(ctx, `SELECT secret_enc FROM integration_secrets WHERE provider = 'smtp' AND environment = 'live' AND name = 'password'`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, "enc:v1:") || strings.Contains(sealed, plain) {
		t.Errorf("stored value is not sealed: %q", sealed)
	}

	// The desk shows state, source and who rotated it, never a value.
	r = e.do("GET", "/v1/backoffice/integrations", nil, withCookie(op))
	if r.Code != http.StatusOK || strings.Contains(r.Body.String(), plain) || strings.Contains(r.Body.String(), "smtp.env.test") {
		t.Fatalf("list: %d %s", r.Code, r.Body.String())
	}
	var smtpLive map[string]any
	for _, a := range r.json(t)["data"].([]any) {
		if m := a.(map[string]any); m["provider"] == "smtp" && m["environment"] == "live" {
			smtpLive = m
		}
	}
	if smtpLive["ready"] != false {
		t.Errorf("smtp is ready with only host (env) and password: %v", smtpLive)
	}
	for _, k := range smtpLive["keys"].([]any) {
		m := k.(map[string]any)
		switch m["name"] {
		case "password":
			if m["source"] != "database" || m["rotated_by"] != "user:"+opID {
				t.Errorf("password key: %v", m)
			}
		case "host":
			if m["source"] != "environment" || m["configured"] != true {
				t.Errorf("host key: %v", m)
			}
		}
	}

	// Rotations are audited under the platform tenant, without the value.
	rows, err := e.pool.Query(ctx, `SELECT actor, action, resource_id, COALESCE(before::text, '') || COALESCE(after::text, '')
		FROM audit_log WHERE tenant_id = $1 AND resource_type = 'integration_secret' ORDER BY chain_seq`, domain.PlatformTenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var actor, action, rid, body string
		if err := rows.Scan(&actor, &action, &rid, &body); err != nil {
			t.Fatal(err)
		}
		if actor != "user:"+opID || rid != "smtp/live/password" || strings.Contains(body, plain) {
			t.Errorf("audit row: %s %s %s", actor, rid, body)
		}
		actions = append(actions, action)
	}
	if got := strings.Join(actions, ","); got != "integration_secret.set,integration_secret.rotate" {
		t.Errorf("audit actions: %s", got)
	}
	var problems int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM verify_audit_chain($1)`, domain.PlatformTenantID).Scan(&problems); err != nil || problems != 0 {
		t.Errorf("platform audit chain: %d problems, %v", problems, err)
	}

	// Delete, once.
	if r := e.do("DELETE", path, nil, withCookie(op), withCSRF(csrf)); r.Code != http.StatusNoContent {
		t.Errorf("delete: %d", r.Code)
	}
	if r := e.do("DELETE", path, nil, withCookie(op), withCSRF(csrf)); r.Code != http.StatusNotFound {
		t.Errorf("second delete: %d", r.Code)
	}
}
