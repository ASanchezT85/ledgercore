// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"net/http"
	"strings"
	"testing"
)

func TestUnknownQueryParameterIsRejected(t *testing.T) {
	h := newTestHandler(&stubService{})
	admin := map[string]string{"X-Admin-Token": testAdminToken}

	rec := do(t, h, http.MethodGet, "/v1/tenants?slug=acme", "", admin)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "validation_failed") || !strings.Contains(rec.Body.String(), "slug") {
		t.Fatalf("got %d %s, want 400 validation_failed naming slug", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodGet, "/.well-known/jwks.json?kid=x", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("jwks with a param: got %d, want 400", rec.Code)
	}
	rec = do(t, h, http.MethodGet, "/v1/tenants?limit=5", "", admin)
	if rec.Code == http.StatusBadRequest {
		t.Fatalf("declared params rejected: %s", rec.Body.String())
	}
}
