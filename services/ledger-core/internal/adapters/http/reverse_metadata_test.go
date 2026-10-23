// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
)

// A reversal carries metadata under the same rules as a transaction: shape
// and PII are refused with 422 before the store is reached.
func TestReverseMetadataIsValidated(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	token := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, ident.DefaultAudiences())
	path := "/v1/transactions/" + uuid.NewString() + "/reverse"

	cases := []struct {
		name string
		body string
		want int
	}{
		{"scalar metadata", `{"reason":"chargeback","metadata":{"settlement_id":"stl_42"}}`, http.StatusCreated},
		{"no metadata", `{"reason":"chargeback"}`, http.StatusCreated},
		{"non-scalar value", `{"metadata":{"settlement_id":{"batch":42}}}`, http.StatusUnprocessableEntity},
		{"personal data in a value", `{"metadata":{"contact":"ana@example.com"}}`, http.StatusUnprocessableEntity},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(c.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}
