// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

type stubCreds struct {
	res reqsig.VerifyResponse
	err error
	got reqsig.VerifyRequest
}

func (s *stubCreds) Create(context.Context, uuid.UUID, string, app.CredentialInput) (domain.APICredential, string, error) {
	return domain.APICredential{ID: uuid.New(), Scopes: []string{"ledger:read"}}, "as_live_SECRET", s.err
}
func (s *stubCreds) List(context.Context, uuid.UUID) ([]domain.APICredential, error) {
	return nil, s.err
}
func (s *stubCreds) Rotate(context.Context, uuid.UUID, uuid.UUID, string, time.Duration, int) (domain.APICredential, string, error) {
	return domain.APICredential{}, "", s.err
}
func (s *stubCreds) Revoke(context.Context, uuid.UUID, uuid.UUID) error { return s.err }
func (s *stubCreds) UpdateIPAllowlist(context.Context, uuid.UUID, uuid.UUID, *[]string, string) (domain.APICredential, error) {
	return domain.APICredential{}, s.err
}
func (s *stubCreds) ListIPEvents(context.Context, uuid.UUID, uuid.UUID) ([]domain.IPEvent, error) {
	return nil, s.err
}
func (s *stubCreds) ListSecurityAlerts(context.Context, uuid.UUID) ([]domain.SecurityAlert, error) {
	return nil, s.err
}
func (s *stubCreds) Verify(_ context.Context, in reqsig.VerifyRequest) (reqsig.VerifyResponse, error) {
	s.got = in
	return s.res, s.err
}

const verifyBody = `{"method":"GET","host":"api.test","path":"/v1/ledgers","query":"","idempotency_key":"",` +
	`"api_key":"ak_live_AAAAAAAAAAAAAAAAAAAA","timestamp":"1","nonce":"n","body_sha256":"x","signature":"s","environment":"live"}`

func TestVerifyRouteIsClosedWithoutTheInternalToken(t *testing.T) {
	for name, tc := range map[string]struct {
		configured string
		sent       string
		want       int
	}{
		"not configured":   {"", "anything", http.StatusServiceUnavailable},
		"missing":          {"tok", "", http.StatusUnauthorized},
		"wrong":            {"tok", "nope", http.StatusUnauthorized},
		"correct":          {"tok", "tok", http.StatusOK},
		"admin token only": {"tok", testAdminToken, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			stub := &stubCreds{res: reqsig.VerifyResponse{TenantID: "t", Environment: "live", Scopes: []string{"ledger:read"}}}
			h := New(&stubService{}, okPinger{}, testAdminToken).WithCredentials(stub, tc.configured).Handler()
			hdr := map[string]string{}
			if tc.sent != "" {
				hdr[reqsig.InternalTokenHeader] = tc.sent
			}
			rec := do(t, h, http.MethodPost, reqsig.VerifyPath, verifyBody, hdr)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
			if tc.want != http.StatusOK && stub.got.APIKey != "" {
				t.Error("verification ran without a valid internal token")
			}
		})
	}
}

func TestVerifyRouteRelaysStableErrorCodes(t *testing.T) {
	for _, code := range []struct {
		code   string
		status int
	}{
		{httpx.CodeSignatureInvalid, 401}, {httpx.CodeTimestampSkew, 401}, {httpx.CodeNonceReused, 401},
		{httpx.CodeCredentialRevoked, 401}, {httpx.CodeEnvironmentMismatch, 403}, {httpx.CodeIPNotAllowed, 403},
	} {
		stub := &stubCreds{err: &app.SignatureError{Code: code.code, Status: code.status, Msg: "m"}}
		h := New(&stubService{}, okPinger{}, testAdminToken).WithCredentials(stub, "tok").Handler()
		rec := do(t, h, http.MethodPost, reqsig.VerifyPath, verifyBody, map[string]string{reqsig.InternalTokenHeader: "tok"})
		var body struct{ Error struct{ Code string } }
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != code.status || body.Error.Code != code.code {
			t.Errorf("%s: got %d %s", code.code, rec.Code, body.Error.Code)
		}
	}
	// An unexpected failure is a 500, which the middleware turns into fail-closed 503.
	stub := &stubCreds{err: context.DeadlineExceeded}
	h := New(&stubService{}, okPinger{}, testAdminToken).WithCredentials(stub, "tok").Handler()
	rec := do(t, h, http.MethodPost, reqsig.VerifyPath, verifyBody, map[string]string{reqsig.InternalTokenHeader: "tok"})
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("internal failure status = %d", rec.Code)
	}
}

func TestAdminCreateCredentialShowsTheSecretOnceAndForbidsCaching(t *testing.T) {
	h := New(&stubService{}, okPinger{}, testAdminToken).WithCredentials(&stubCreds{}, "tok").Handler()
	rec := do(t, h, http.MethodPost, "/v1/tenants/"+uuid.NewString()+"/api-credentials",
		`{"environment":"live","name":"x","scopes":["ledger:read"]}`, map[string]string{"X-Admin-Token": testAdminToken})
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), `"api_secret":"as_live_SECRET"`) {
		t.Errorf("secret response: cache=%q body=%s", rec.Header().Get("Cache-Control"), rec.Body)
	}
	// Without the admin token nothing is created.
	rec = do(t, h, http.MethodPost, "/v1/tenants/"+uuid.NewString()+"/api-credentials",
		`{"environment":"live","name":"x","scopes":["ledger:read"]}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no admin token: status = %d", rec.Code)
	}
}

func TestIssueTokenCarriesTheDeprecationNotice(t *testing.T) {
	h := newTestHandler(&stubService{token: app.IssuedToken{AccessToken: "t", TokenType: "Bearer", ExpiresIn: 900}})
	rec := do(t, h, http.MethodPost, "/v1/auth/token", `{"api_key":"lk_sandbox_x"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Deprecation") != "true" || rec.Header().Get("Sunset") != "Mon, 01 Feb 2027 00:00:00 GMT" {
		t.Errorf("deprecation headers: %v", rec.Header())
	}

	t.Setenv("LEDGERCORE_LEGACY_API_KEYS", "deny")
	rec = do(t, h, http.MethodPost, "/v1/auth/token", `{"api_key":"lk_sandbox_x"}`, nil)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), httpx.CodeLegacyCredentialRetired) {
		t.Errorf("retired: %d %s", rec.Code, rec.Body)
	}
}

// Credentials are managed from a console session only: a bearer token from an
// API key (even a ledger:write one) never reaches the routes, so a deposit-only
// key cannot mint, rotate or revoke keys.
func TestAPIKeyBearerCannotManageCredentials(t *testing.T) {
	h := New(&stubService{}, okPinger{}, testAdminToken).WithCredentials(&stubCreds{}, "tok").Handler()
	hdr := map[string]string{"Authorization": "Bearer not-a-session"}
	id := uuid.NewString()
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/api-credentials"}, {http.MethodPost, "/v1/api-credentials"},
		{http.MethodPost, "/v1/api-credentials/" + id + "/rotate"}, {http.MethodDelete, "/v1/api-credentials/" + id},
	} {
		if rec := do(t, h, c.method, c.path, "", hdr); rec.Code == http.StatusOK || rec.Code == http.StatusCreated {
			t.Errorf("%s %s with a bearer token = %d, want a refusal", c.method, c.path, rec.Code)
		}
	}
}
