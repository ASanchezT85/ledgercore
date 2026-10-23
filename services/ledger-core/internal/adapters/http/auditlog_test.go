// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
)

func TestAuditLogRoutes(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	read := mint([]string{ident.ScopeLedgerRead}, ident.DefaultAudiences())

	for _, tc := range []struct {
		name, target string
		want         int
		contains     string
	}{
		{"list", "/v1/audit-log", 200, `"data":[]`},
		{"list with every filter", "/v1/audit-log?from=2026-10-01T00:00:00Z&to=2026-11-01T00:00:00Z&action=account.update&resource_type=account&resource_id=x&limit=10", 200, ""},
		{"bad date", "/v1/audit-log?from=yesterday", 400, "from"},
		{"limit too large", "/v1/audit-log?limit=500", 400, "limit"},
		{"bad cursor", "/v1/audit-log?cursor=%21%21", 400, "cursor"},
		{"unknown filter", "/v1/audit-log?actor=x", 400, "actor"},
		{"verify", "/v1/audit-log/verify", 200, `"ok":true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := getAs(t, handler, read, tc.target)
			if code != tc.want || !strings.Contains(body, tc.contains) {
				t.Fatalf("GET %s = %d %s, want %d containing %q", tc.target, code, body, tc.want, tc.contains)
			}
		})
	}

	// Without the read scope the trail is closed.
	noScope := mint([]string{ident.ScopeLedgerWrite}, ident.DefaultAudiences())
	for _, target := range []string{"/v1/audit-log", "/v1/audit-log/verify"} {
		if code, _ := getAs(t, handler, noScope, target); code != http.StatusForbidden {
			t.Errorf("GET %s without ledger:read = %d, want 403", target, code)
		}
	}
}
