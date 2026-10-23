// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func strictQueryHandler() http.Handler {
	mux := http.NewServeMux()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.Handle("GET /v1/things", ok)
	mux.Handle("GET /v1/things/{id}", ok)
	return StrictQuery(mux, map[string][]string{
		"GET /v1/things": WithPage("status"),
	})
}

func TestStrictQuery(t *testing.T) {
	h := strictQueryHandler()
	tests := []struct {
		name    string
		target  string
		want    int
		wantMsg string
	}{
		{"no params", "/v1/things", http.StatusNoContent, ""},
		{"declared params", "/v1/things?status=open&limit=5&cursor=abc", http.StatusNoContent, ""},
		{"unknown param is named", "/v1/things?status=open&metadata.order_id=x", http.StatusBadRequest, `"metadata.order_id"`},
		{"undeclared route accepts none", "/v1/things/7?limit=5", http.StatusBadRequest, `"limit"`},
		{"unknown is reported even with declared ones", "/v1/things?from=2026-10-01", http.StatusBadRequest, "accepted: cursor, limit, status"},
		{"unroutable path falls through to the mux 404", "/v1/nope?x=1", http.StatusNotFound, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want != http.StatusBadRequest {
				return
			}
			var body errorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if body.Error.Code != CodeValidationFailed || !strings.Contains(body.Error.Message, tc.wantMsg) {
				t.Fatalf("error = %+v, want code %s and message containing %q", body.Error, CodeValidationFailed, tc.wantMsg)
			}
		})
	}
}

func TestStrictQueryKeepsRequestPattern(t *testing.T) {
	// obs.Route reads r.Pattern after the mux ran: StrictQuery must hand the
	// mux the original request, not a copy.
	var seen string
	h := StrictQuery(func() *http.ServeMux {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/things", func(http.ResponseWriter, *http.Request) {})
		return mux
	}(), map[string][]string{})
	r := httptest.NewRequest(http.MethodGet, "/v1/things", nil)
	h.ServeHTTP(httptest.NewRecorder(), r)
	seen = r.Pattern
	if seen != "GET /v1/things" {
		t.Fatalf("r.Pattern = %q, want the matched pattern", seen)
	}
}

func TestWithPageDoesNotAliasCaller(t *testing.T) {
	base := make([]string, 1, 8)
	base[0] = "a"
	_ = WithPage(base...)
	if got := WithPage("a", "b"); len(got) != 4 || got[2] != "limit" || got[3] != "cursor" {
		t.Fatalf("WithPage = %v", got)
	}
}
