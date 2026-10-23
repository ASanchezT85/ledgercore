// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package ident

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
)

const (
	testToken  = "internal-test-token"
	testKey    = "ak_live_TESTKEYTESTKEYTEST01"
	testSecret = "as_live_TESTSECRETTESTSECRETTESTSECRETTESTSECRETTESTSE"
)

// fakeIdentity answers /internal/v1/signatures/verify the way identity does
// (HMAC, window, one-use nonce, state), minus the database.
type fakeIdentity struct {
	t        *testing.T
	tenant   uuid.UUID
	revoked  bool
	env      string // environment of the credential
	mu       sync.Mutex
	nonces   map[string]bool
	calls    int
	lastBody []byte
	down     bool // answer 500
}

func newFakeIdentity(t *testing.T) (*fakeIdentity, *httptest.Server) {
	f := &fakeIdentity{t: t, tenant: uuid.New(), env: EnvLive, nonces: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeIdentity) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if r.URL.Path != reqsig.VerifyPath || r.Header.Get(reqsig.InternalTokenHeader) != testToken {
		httpx.WriteError(w, r, http.StatusUnauthorized, httpx.CodeUnauthorized, "internal token")
		return
	}
	raw, _ := io.ReadAll(r.Body)
	f.lastBody = raw
	if f.down {
		httpx.WriteError(w, r, http.StatusInternalServerError, httpx.CodeInternal, "boom")
		return
	}
	var req reqsig.VerifyRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		f.t.Errorf("verify body: %v", err)
	}
	fail := func(status int, code string) { httpx.WriteError(w, r, status, code, "m") }
	canon, err := reqsig.Canonical(req.Request)
	if err != nil || req.APIKey != testKey || !reqsig.Valid(testSecret, canon, req.Signature) {
		fail(401, httpx.CodeSignatureInvalid)
		return
	}
	switch {
	case f.revoked:
		fail(401, httpx.CodeCredentialRevoked)
		return
	case req.Environment != "" && req.Environment != f.env:
		fail(403, httpx.CodeEnvironmentMismatch)
		return
	}
	if err := reqsig.CheckTimestamp(req.Timestamp, time.Now()); err != nil {
		fail(401, httpx.CodeTimestampSkew)
		return
	}
	if f.nonces[req.Nonce] {
		fail(401, httpx.CodeNonceReused)
		return
	}
	f.nonces[req.Nonce] = true
	httpx.WriteJSON(w, 200, reqsig.VerifyResponse{
		CredentialID: "cred-1", TenantID: f.tenant.String(), Environment: f.env, Scopes: []string{"ledger:read"},
	})
}

type captured struct {
	claims Claims
	body   string
	ran    bool
}

// signedRequest builds a request signed with testSecret (the way an SDK does).
func signedRequest(method, target, body string, mutate func(*reqsig.Request)) *http.Request {
	r := httptest.NewRequest(method, "http://api.example.test"+target, strings.NewReader(body))
	req := reqsig.Request{
		Method: method, Host: "api.example.test", Path: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery,
		IdempotencyKey: r.Header.Get("Idempotency-Key"), APIKey: testKey,
		Timestamp: strconv.FormatInt(time.Now().Unix(), 10), Nonce: "nonce-" + uuid.NewString(),
		BodySHA256: reqsig.BodyHash([]byte(body)),
	}
	if mutate != nil {
		mutate(&req)
	}
	canon, err := reqsig.Canonical(req)
	if err != nil {
		panic(err)
	}
	r.Header.Set(reqsig.HeaderAPIKey, req.APIKey)
	r.Header.Set(reqsig.HeaderTimestamp, req.Timestamp)
	r.Header.Set(reqsig.HeaderNonce, req.Nonce)
	r.Header.Set(reqsig.HeaderSignature, reqsig.Sign(testSecret, canon))
	return r
}

func newSigMiddleware(identityURL, token, env string) (http.Handler, *captured) {
	got := &captured{}
	mw := RequireAuthConfig(AuthConfig{
		JWKSURL: identityURL + "/.well-known/jwks.json", ExpectedIssuer: DefaultIssuer,
		InternalToken: token, Environment: env,
		RateLimits: RateLimits{FailBurst: 1000}, // these tests send dozens of bad requests from one address
	})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.ran = true
		got.claims, _ = ClaimsFromContext(r.Context())
		b, _ := io.ReadAll(r.Body)
		got.body = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	return h, got
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct{ Error struct{ Code string } }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Error.Code
}

func TestSignedRequestPassesAndKeepsTheBody(t *testing.T) {
	fi, srv := newFakeIdentity(t)
	h, got := newSigMiddleware(srv.URL, testToken, "live")

	req := signedRequest("POST", "/v1/transactions?b=2&a=1", `{"amount":"100"}`, nil)
	req.Header.Set("Idempotency-Key", "dep-1") // set after signing a request without it: must fail
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || errCode(t, rec) != httpx.CodeSignatureInvalid {
		t.Fatalf("adding a header after signing: %d %s", rec.Code, rec.Body)
	}

	req = signedRequest("POST", "/v1/transactions?b=2&a=1", `{"amount":"100"}`, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("valid signed request: %d %s", rec.Code, rec.Body)
	}
	if got.body != `{"amount":"100"}` {
		t.Errorf("handler saw body %q: the middleware must hand the body back", got.body)
	}
	if got.claims.TenantID != fi.tenant || got.claims.Environment != EnvLive || !got.claims.HasScope("ledger:read") ||
		got.claims.HasScope("ledger:write") || !strings.HasPrefix(got.claims.Subject, "api_credential:") {
		t.Errorf("claims: %+v", got.claims)
	}
	// Identity got the hash of the body, never the body or the secret.
	if bytes.Contains(fi.lastBody, []byte("amount")) || bytes.Contains(fi.lastBody, []byte(testSecret)) {
		t.Errorf("identity received the body or the secret: %s", fi.lastBody)
	}
}

func TestSignedRequestRejections(t *testing.T) {
	fi, srv := newFakeIdentity(t)
	h, got := newSigMiddleware(srv.URL, testToken, "live")

	tests := map[string]struct {
		req  func() *http.Request
		code string
		want int
	}{
		"tampered body": {func() *http.Request {
			r := signedRequest("POST", "/v1/transactions", `{"amount":"100"}`, nil)
			r.Body = io.NopCloser(strings.NewReader(`{"amount":"999"}`))
			return r
		}, httpx.CodeSignatureInvalid, 401},
		"tampered query": {func() *http.Request {
			r := signedRequest("GET", "/v1/accounts?limit=10", "", nil)
			r.URL.RawQuery = "limit=200"
			return r
		}, httpx.CodeSignatureInvalid, 401},
		"tampered path": {func() *http.Request {
			r := signedRequest("GET", "/v1/accounts", "", nil)
			r.URL.Path = "/v1/ledgers"
			return r
		}, httpx.CodeSignatureInvalid, 401},
		"tampered method": {func() *http.Request {
			r := signedRequest("GET", "/v1/accounts", "", nil)
			r.Method = "DELETE"
			return r
		}, httpx.CodeSignatureInvalid, 401},
		"other host": {func() *http.Request {
			r := signedRequest("GET", "/v1/accounts", "", nil)
			r.Host = "api.attacker.test"
			return r
		}, httpx.CodeSignatureInvalid, 401},
		"stale timestamp": {func() *http.Request {
			return signedRequest("GET", "/v1/accounts", "", func(q *reqsig.Request) {
				q.Timestamp = strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
			})
		}, httpx.CodeTimestampSkew, 401},
		"future timestamp": {func() *http.Request {
			return signedRequest("GET", "/v1/accounts", "", func(q *reqsig.Request) {
				q.Timestamp = strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10)
			})
		}, httpx.CodeTimestampSkew, 401},
		"missing signature": {func() *http.Request {
			r := signedRequest("GET", "/v1/accounts", "", nil)
			r.Header.Del(reqsig.HeaderSignature)
			return r
		}, httpx.CodeSignatureMissing, 401},
		"missing nonce": {func() *http.Request {
			r := signedRequest("GET", "/v1/accounts", "", nil)
			r.Header.Del(reqsig.HeaderNonce)
			return r
		}, httpx.CodeSignatureMissing, 401},
		"only a key id": {func() *http.Request {
			r := httptest.NewRequest("GET", "/v1/accounts", nil)
			r.Header.Set(reqsig.HeaderAPIKey, testKey)
			return r
		}, httpx.CodeSignatureMissing, 401},
		"a bearer token does not rescue a broken signature": {func() *http.Request {
			r := signedRequest("GET", "/v1/accounts", "", nil)
			r.Header.Del(reqsig.HeaderSignature)
			r.Header.Set("Authorization", "Bearer something")
			return r
		}, httpx.CodeSignatureMissing, 401},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got.ran = false
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tc.req())
			if rec.Code != tc.want || errCode(t, rec) != tc.code {
				t.Fatalf("got %d %s, want %d %s", rec.Code, errCode(t, rec), tc.want, tc.code)
			}
			if got.ran {
				t.Fatal("the handler ran for a rejected request")
			}
		})
	}

	t.Run("replay", func(t *testing.T) {
		req := signedRequest("GET", "/v1/accounts", "", nil)
		clone := req.Clone(req.Context())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("first use: %d", rec.Code)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, clone)
		if rec.Code != 401 || errCode(t, rec) != httpx.CodeNonceReused {
			t.Fatalf("replay: %d %s", rec.Code, rec.Body)
		}
	})

	t.Run("revoked credential", func(t *testing.T) {
		fi.revoked = true
		defer func() { fi.revoked = false }()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedRequest("GET", "/v1/accounts", "", nil))
		if rec.Code != 401 || errCode(t, rec) != httpx.CodeCredentialRevoked {
			t.Fatalf("revoked: %d %s", rec.Code, rec.Body)
		}
	})
}

func TestSignedRequestIsSealedToTheDeploymentEnvironment(t *testing.T) {
	fi, srv := newFakeIdentity(t) // the credential is a live one
	for _, tc := range []struct {
		deployment string
		want       int
	}{{"live", 204}, {"sandbox", 403}, {"", 204}} {
		h, _ := newSigMiddleware(srv.URL, testToken, tc.deployment)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedRequest("GET", "/v1/accounts", "", nil))
		if rec.Code != tc.want {
			t.Errorf("live credential on a %q deployment: %d %s", tc.deployment, rec.Code, rec.Body)
		}
		if tc.want == 403 && errCode(t, rec) != httpx.CodeEnvironmentMismatch {
			t.Errorf("code = %s", errCode(t, rec))
		}
	}
	// And the deployment's environment comes from the variable when not configured.
	t.Setenv(EnvAPIEnvironment, "sandbox")
	h, _ := newSigMiddleware(srv.URL, testToken, "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedRequest("GET", "/v1/accounts", "", nil))
	if rec.Code != 403 {
		t.Errorf("env var ignored: %d", rec.Code)
	}
	_ = fi
}

func TestSignedRequestFailsClosed(t *testing.T) {
	t.Run("identity answers 500", func(t *testing.T) {
		fi, srv := newFakeIdentity(t)
		fi.down = true
		h, got := newSigMiddleware(srv.URL, testToken, "")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedRequest("GET", "/v1/accounts", "", nil))
		if rec.Code != 503 || errCode(t, rec) != httpx.CodeServiceUnavailable || got.ran {
			t.Fatalf("got %d %s ran=%v", rec.Code, rec.Body, got.ran)
		}
	})
	t.Run("identity unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		h, got := newSigMiddleware(url, testToken, "")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedRequest("GET", "/v1/accounts", "", nil))
		if rec.Code != 503 || got.ran {
			t.Fatalf("got %d ran=%v", rec.Code, got.ran)
		}
	})
	t.Run("internal token not configured", func(t *testing.T) {
		t.Setenv(EnvInternalToken, "")
		_, srv := newFakeIdentity(t)
		h, got := newSigMiddleware(srv.URL, "", "")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedRequest("GET", "/v1/accounts", "", nil))
		if rec.Code != 503 || got.ran {
			t.Fatalf("got %d ran=%v", rec.Code, got.ran)
		}
	})
	t.Run("identity rejects the internal token", func(t *testing.T) {
		_, srv := newFakeIdentity(t)
		h, got := newSigMiddleware(srv.URL, "wrong", "")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedRequest("GET", "/v1/accounts", "", nil))
		// identity's 401 is about the INTERNAL token: for the caller that is an
		// outage (503), never a verdict on their credential, and never a pass.
		if got.ran || rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("wrong internal token: %d %s", rec.Code, rec.Body)
		}
	})
	t.Run("oversized body", func(t *testing.T) {
		_, srv := newFakeIdentity(t)
		h, got := newSigMiddleware(srv.URL, testToken, "")
		big := strings.Repeat("x", int(httpx.MaxBodyBytes)+1)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedRequest("POST", "/v1/transactions", big, nil))
		if rec.Code != 400 || got.ran {
			t.Fatalf("got %d ran=%v", rec.Code, got.ran)
		}
	})
}

func TestUnsignedRequestWithoutAnyCredentialIsUnauthorized(t *testing.T) {
	_, srv := newFakeIdentity(t)
	h, _ := newSigMiddleware(srv.URL, testToken, "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/accounts", nil))
	if rec.Code != 401 || errCode(t, rec) != httpx.CodeUnauthorized {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

// ---- Transition of the old API keys -----------------------------------------

func TestLegacyTokensAreAcceptedWithADeprecationNoticeUntilTheSunset(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "OKP", "crv": "Ed25519", "kid": "k1", "x": base64.RawURLEncoding.EncodeToString(pub)}}})
	}))
	defer jwks.Close()

	token := func(sub string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
			"sub": sub, "iss": DefaultIssuer, "aud": DefaultAudiences(), "tenant_id": uuid.NewString(),
			"env": EnvLive, "scopes": []string{"ledger:read"},
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		})
		tok.Header["kid"] = "k1"
		s, err := tok.SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	run := func(now time.Time, sub string) *httptest.ResponseRecorder {
		mw := RequireAuthConfig(AuthConfig{JWKSURL: jwks.URL, ExpectedIssuer: DefaultIssuer, Now: func() time.Time { return now }})
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
		req := httptest.NewRequest("GET", "/v1/accounts", nil)
		req.Header.Set("Authorization", "Bearer "+token(sub))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	before := LegacySunset.Add(-24 * time.Hour)
	rec := run(before, "api_key:abc")
	if rec.Code != 204 || rec.Header().Get("Deprecation") != "true" || rec.Header().Get("Sunset") != LegacySunset.Format(http.TimeFormat) {
		t.Fatalf("before the sunset: %d %v", rec.Code, rec.Header())
	}
	// A console user's token is not an old API key: no notice, never retired.
	rec = run(LegacySunset.Add(24*time.Hour), "user:abc")
	if rec.Code != 204 || rec.Header().Get("Deprecation") != "" {
		t.Fatalf("user token: %d %v", rec.Code, rec.Header())
	}
	rec = run(LegacySunset, "api_key:abc")
	if rec.Code != 401 || errCode(t, rec) != httpx.CodeLegacyCredentialRetired {
		t.Fatalf("on the sunset date: %d %s", rec.Code, rec.Body)
	}
	t.Setenv("LEDGERCORE_LEGACY_API_KEYS", "deny")
	rec = run(before, "api_key:abc")
	if rec.Code != 401 || errCode(t, rec) != httpx.CodeLegacyCredentialRetired {
		t.Fatalf("with LEDGERCORE_LEGACY_API_KEYS=deny: %d %s", rec.Code, rec.Body)
	}
}
