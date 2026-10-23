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
	tok := mint([]string{ident.ScopeWebhooksRead}, ident.DefaultAudiences())

	code, body := getAs(t, handler, tok, "/v1/webhook-deliveries?state=failed")
	if code != http.StatusBadRequest || !strings.Contains(body, "validation_failed") || !strings.Contains(body, "state") {
		t.Fatalf("got %d %s, want 400 validation_failed naming state", code, body)
	}
	code, body = getAs(t, handler, tok, "/v1/webhook-deliveries?status=failed&limit=5")
	if code != http.StatusOK {
		t.Fatalf("declared params: got %d %s, want 200", code, body)
	}
}

func TestAfterSequenceNeedsSubscriptionAndAnInteger(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	tok := mint([]string{ident.ScopeWebhooksRead}, ident.DefaultAudiences())

	for _, target := range []string{
		"/v1/webhook-deliveries?after_sequence=3",
		"/v1/webhook-deliveries?subscription_id=0190a5d0-0000-7000-8000-000000000001&after_sequence=abc",
		"/v1/webhook-deliveries?subscription_id=0190a5d0-0000-7000-8000-000000000001&after_sequence=-1",
	} {
		if code, body := getAs(t, handler, tok, target); code != http.StatusBadRequest || !strings.Contains(body, "validation_failed") {
			t.Fatalf("%s: got %d %s, want 400 validation_failed", target, code, body)
		}
	}
	code, body := getAs(t, handler, tok, "/v1/webhook-deliveries?subscription_id=0190a5d0-0000-7000-8000-000000000001&after_sequence=3")
	if code != http.StatusOK {
		t.Fatalf("replay query: got %d %s, want 200", code, body)
	}
}
