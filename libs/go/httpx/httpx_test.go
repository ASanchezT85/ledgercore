// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestWriteError(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(context.WithValue(req.Context(), requestIDKey{}, "req-123"))
	WriteError(rec, req, http.StatusUnprocessableEntity, "unbalanced_transaction", "debits and credits must balance per asset")

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q", ct)
	}
	var body struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if body.Error.Code != "unbalanced_transaction" {
		t.Fatalf("code = %q", body.Error.Code)
	}
	if body.Error.Message == "" {
		t.Fatal("message missing")
	}
	if body.Error.RequestID != "req-123" {
		t.Fatalf("request_id = %q, want propagated id", body.Error.RequestID)
	}
}

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusCreated, map[string]string{"id": "abc"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"id":"abc"}` {
		t.Fatalf("body = %q", got)
	}
}

func TestDecodeJSON(t *testing.T) {
	type payload struct {
		Name  string `json:"name"`
		Units int64  `json:"units"`
	}

	tests := []struct {
		name    string
		body    string
		wantErr string // substring; empty means success
	}{
		{"valid", `{"name":"cash","units":100}`, ""},
		{"empty body", ``, "empty"},
		{"malformed", `{"name":`, "malformed JSON"},
		{"unknown field", `{"name":"x","nope":1}`, "unknown field"},
		{"wrong type", `{"name":"x","units":"lots"}`, "invalid type"},
		{"trailing garbage", `{"name":"x"}{"name":"y"}`, "single JSON object"},
		{"not json", `hello`, "malformed JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()
			var dst payload
			err := DecodeJSON(rec, req, &dst)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("DecodeJSON: %v", err)
				}
				if dst.Name != "cash" || dst.Units != 100 {
					t.Fatalf("decoded = %+v", dst)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestDecodeJSONBodyLimit(t *testing.T) {
	big := `{"name":"` + strings.Repeat("a", MaxBodyBytes) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(big))
	rec := httptest.NewRecorder()
	var dst struct {
		Name string `json:"name"`
	}
	err := DecodeJSON(rec, req, &dst)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error = %v, want body-limit error", err)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	orig := Cursor{
		CreatedAt: time.Date(2026, 7, 24, 12, 30, 45, 123456789, time.UTC),
		ID:        uuid.New(),
	}
	wire := orig.Encode()
	got, err := DecodeCursor(wire)
	if err != nil {
		t.Fatalf("DecodeCursor: %v", err)
	}
	if !got.CreatedAt.Equal(orig.CreatedAt) || got.ID != orig.ID {
		t.Fatalf("round trip mismatch: %+v vs %+v", got, orig)
	}
}

func TestDecodeCursorEmptyAndInvalid(t *testing.T) {
	c, err := DecodeCursor("")
	if err != nil || !c.IsZero() {
		t.Fatalf("empty cursor: %+v, %v", c, err)
	}
	for _, bad := range []string{"!!!", "aGVsbG8", "aGVsbG98bm90LWEtdXVpZA"} {
		if _, err := DecodeCursor(bad); err == nil {
			t.Fatalf("DecodeCursor(%q) should fail", bad)
		}
	}
}

func TestRequestIDMiddleware(t *testing.T) {
	var seen string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = RequestIDFromContext(r.Context())
	}))

	// Generated when absent.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if seen == "" || rec.Header().Get(RequestIDHeader) != seen {
		t.Fatalf("request id not generated/echoed: %q vs header %q", seen, rec.Header().Get(RequestIDHeader))
	}

	// Propagated when present.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(RequestIDHeader, "req-123")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if seen != "req-123" {
		t.Fatalf("incoming request id not propagated: %q", seen)
	}
}

func TestRecoverMiddleware(t *testing.T) {
	h := Recover(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "\"code\":\"internal\"") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestInternalErrorsNeverCarryDetail(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), http.StatusInternalServerError, CodeInternal, `pq: relation "accounts" does not exist`)
	if strings.Contains(rec.Body.String(), "accounts") {
		t.Fatalf("detail leaked: %s", rec.Body.String())
	}
	h := Recover(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(`SELECT secret FROM accounts`) }))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(rec.Body.String(), "SELECT") {
		t.Fatalf("panic value leaked: %s", rec.Body.String())
	}
}

func TestSecurityHeaders(t *testing.T) {
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"ok": "1"})
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	for k, want := range map[string]string{
		"X-Content-Type-Options":    "nosniff",
		"X-Frame-Options":           "DENY",
		"Referrer-Policy":           "no-referrer",
		"Cache-Control":             "no-store",
		"Content-Security-Policy":   "default-src 'none'; frame-ancestors 'none'",
		"Strict-Transport-Security": "max-age=63072000; includeSubDomains",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestCORS(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	allowed := "https://ledgercore-console.vercel.app"
	cases := []struct {
		name, origin, method string
		allowed              []string
		wantACAO             string
		wantStatus           int
	}{
		{"listed origin", allowed, http.MethodGet, []string{allowed}, allowed, http.StatusOK},
		{"listed preflight", allowed, http.MethodOptions, []string{allowed}, allowed, http.StatusNoContent},
		{"foreign origin", "https://evil.example", http.MethodGet, []string{allowed}, "", http.StatusOK},
		{"foreign preflight", "https://evil.example", http.MethodOptions, []string{allowed}, "", http.StatusNoContent},
		{"dev mirrors any origin", "http://localhost:3000", http.MethodGet, nil, "http://localhost:3000", http.StatusOK},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, "/v1/ledgers", nil)
		req.Header.Set("Origin", c.origin)
		rec := httptest.NewRecorder()
		corsFor(ok, c.allowed).ServeHTTP(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != c.wantACAO {
			t.Errorf("%s: Allow-Origin = %q, want %q", c.name, got, c.wantACAO)
		}
		if rec.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Errorf("%s: credentials must never be allowed", c.name)
		}
		if rec.Code != c.wantStatus {
			t.Errorf("%s: status = %d, want %d", c.name, rec.Code, c.wantStatus)
		}
	}

	t.Setenv(EnvCORSOrigins, " "+allowed+"/ , https://other.example")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", allowed)
	rec := httptest.NewRecorder()
	CORS(ok).ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != allowed {
		t.Errorf("env list: Allow-Origin = %q, want %q", got, allowed)
	}
}
