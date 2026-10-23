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
	tok := mint([]string{ident.ScopeReconRead}, ident.DefaultAudiences())

	code, body := getAs(t, handler, tok, "/v1/reconciliation/discrepancies?stauts=open")
	if code != http.StatusBadRequest || !strings.Contains(body, "validation_failed") || !strings.Contains(body, "stauts") {
		t.Fatalf("got %d %s, want 400 validation_failed naming stauts", code, body)
	}
	code, body = getAs(t, handler, tok, "/v1/reconciliation/reports?foo=1")
	if code != http.StatusBadRequest || !strings.Contains(body, "foo") {
		t.Fatalf("endpoint without params: got %d %s, want 400 naming foo", code, body)
	}
}
