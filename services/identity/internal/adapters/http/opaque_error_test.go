// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An error the mapper does not know (here: one that looks like a driver
// error) must come out as the opaque 500, never with its text (7.10).
func TestUnknownErrorIsOpaque(t *testing.T) {
	rec := httptest.NewRecorder()
	writeServiceError(rec, httptest.NewRequest(http.MethodGet, "/", nil),
		errors.New(`ERROR: relation "accounts" does not exist (SQLSTATE 42P01) SELECT 1`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	for _, leak := range []string{"SQLSTATE", "SELECT", "accounts"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("body leaks %q: %s", leak, rec.Body.String())
		}
	}
}
