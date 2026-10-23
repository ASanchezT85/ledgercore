// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
)

// getAs sends an authenticated GET and returns status and body.
func getAs(t *testing.T, handler http.Handler, token, target string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestUnknownQueryParameterIsRejected(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	tok := mint([]string{ident.ScopeLedgerRead}, ident.DefaultAudiences())
	ledger := "ledger_id=00000000-0000-0000-0000-000000000001"

	tests := []struct {
		name   string
		target string
		want   int
		param  string
	}{
		{"metadata filter that does not exist", "/v1/accounts/00000000-0000-0000-0000-000000000002/entries?metadata.order_id=x", 400, "metadata.order_id"},
		{"trial balance ignores nothing", "/v1/trial-balance?" + ledger + "&until=2026-10-31T00:00:00Z", 400, "until"},
		{"endpoint without params", "/v1/ledgers/00000000-0000-0000-0000-000000000001?limit=5", 400, "limit"},
		{"list typo", "/v1/accounts?" + ledger + "&typ=asset", 400, "typ"},
		{"trial balance from and as_of", "/v1/trial-balance?" + ledger + "&from=2026-10-01T00:00:00Z&as_of=2026-10-31T23:59:59Z", 200, ""},
		{"trial balance from alone", "/v1/trial-balance?" + ledger + "&from=2026-10-01T00:00:00Z", 200, ""},
		{"trial balance from after as_of", "/v1/trial-balance?" + ledger + "&from=2026-11-01T00:00:00Z&as_of=2026-10-31T23:59:59Z", 400, "from must not be after as_of"},
		{"statement keeps from/to/paging", "/v1/statements?account_id=00000000-0000-0000-0000-000000000002&from=2026-10-01T00:00:00Z&to=2026-10-31T00:00:00Z&limit=10", 200, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, body := getAs(t, handler, tok, tc.target)
			if code != tc.want {
				t.Fatalf("status = %d, want %d (body=%s)", code, tc.want, body)
			}
			if tc.want == 400 && (!strings.Contains(body, "validation_failed") || !strings.Contains(body, tc.param)) {
				t.Fatalf("body = %s, want validation_failed naming %q", body, tc.param)
			}
		})
	}
}
