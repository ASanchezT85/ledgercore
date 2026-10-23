// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package ident

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
)

func limitedMiddleware(t *testing.T, rl RateLimits) (http.Handler, *fakeIdentity) {
	t.Helper()
	fi, srv := newFakeIdentity(t)
	mw := RequireAuthConfig(AuthConfig{
		JWKSURL: srv.URL + "/.well-known/jwks.json", ExpectedIssuer: DefaultIssuer,
		InternalToken: testToken, Environment: "live", RateLimits: rl,
	})
	return mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })), fi
}

func serve(h http.Handler, r *http.Request, addr string) *httptest.ResponseRecorder {
	r.RemoteAddr = addr
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// After the free failures an address is refused with 429 before identity is
// asked anything, and only that address.
func TestFailuresFromOneAddressAreCutOff(t *testing.T) {
	h, fi := limitedMiddleware(t, RateLimits{FailBurst: 3, FailPerMinute: 1})
	for i := 0; i < 3; i++ {
		bad := signedRequest("GET", "/v1/accounts", "", func(q *reqsig.Request) { q.APIKey = "ak_live_NOSUCHKEYNOSUCHKEY01" })
		if rec := serve(h, bad, "203.0.113.5:4000"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i, rec.Code)
		}
	}
	calls := fi.calls
	rec := serve(h, signedRequest("GET", "/v1/accounts", "", nil), "203.0.113.5:4001") // a valid request, same address
	if rec.Code != http.StatusTooManyRequests || errCode(t, rec) != httpx.CodeRateLimited || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("after the free failures: %d %s retry-after=%q", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}
	if fi.calls != calls {
		t.Fatal("identity was called for a refused address")
	}
	if rec := serve(h, signedRequest("GET", "/v1/accounts", "", nil), "198.51.100.7:4000"); rec.Code != http.StatusNoContent {
		t.Fatalf("another address was dragged down: %d", rec.Code)
	}
}

// An outage of identity is not the caller's failure.
func TestOutageDoesNotSpendTheFailureBucket(t *testing.T) {
	h, fi := limitedMiddleware(t, RateLimits{FailBurst: 2, FailPerMinute: 1})
	fi.down = true
	for i := 0; i < 5; i++ {
		if rec := serve(h, signedRequest("GET", "/v1/accounts", "", nil), "203.0.113.5:4000"); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("request %d = %d, want 503", i, rec.Code)
		}
	}
}

func TestPerAddressAndPerPrincipalLimits(t *testing.T) {
	h, _ := limitedMiddleware(t, RateLimits{IPRate: 0.001, IPBurst: 2, KeyRate: 1000, KeyBurst: 1000})
	for i := 0; i < 2; i++ {
		if rec := serve(h, signedRequest("GET", "/v1/accounts", "", nil), "203.0.113.5:4000"); rec.Code != http.StatusNoContent {
			t.Fatalf("request %d = %d", i, rec.Code)
		}
	}
	if rec := serve(h, signedRequest("GET", "/v1/accounts", "", nil), "203.0.113.5:4000"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request from one address = %d, want 429", rec.Code)
	}

	h, _ = limitedMiddleware(t, RateLimits{KeyRate: 0.001, KeyBurst: 2})
	for i := 0; i < 2; i++ {
		serve(h, signedRequest("GET", "/v1/accounts", "", nil), "203.0.113.5:4000")
	}
	// The same credential from a different address is the same principal.
	if rec := serve(h, signedRequest("GET", "/v1/accounts", "", nil), "198.51.100.7:4000"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request of one credential = %d, want 429", rec.Code)
	}
}

func TestDisabledAuthIsNotLimited(t *testing.T) {
	mw := RequireAuthConfig(AuthConfig{AuthDisabled: true, RateLimits: RateLimits{IPRate: 0.001, IPBurst: 1}})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for i := 0; i < 20; i++ {
		r := httptest.NewRequest("GET", "/v1/x", nil)
		r.Header.Set("X-Tenant-Id", "0b0c46cb-6ad7-4a6e-8a18-1f6e0d4b3d11")
		if rec := serve(h, r, "203.0.113.5:4000"); rec.Code != http.StatusNoContent {
			t.Fatalf("dev mode request %d = %d", i, rec.Code)
		}
	}
}

// A scope denial is an authenticated caller asking for too much, not a
// credential guess: it must not drain the failure bucket.
func TestScopeDenialDoesNotSpendTheFailureBucket(t *testing.T) {
	fi, srv := newFakeIdentity(t)
	mw := RequireAuthConfig(AuthConfig{
		JWKSURL: srv.URL + "/.well-known/jwks.json", ExpectedIssuer: DefaultIssuer,
		InternalToken: testToken, Environment: "live", RateLimits: RateLimits{FailBurst: 2, FailPerMinute: 1},
	})
	_ = fi
	h := mw(RequireScope("ledger:write")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })))
	for i := 0; i < 6; i++ { // the fake credential only has ledger:read
		if rec := serve(h, signedRequest("GET", "/v1/accounts", "", nil), "203.0.113.5:4000"); rec.Code != http.StatusForbidden {
			t.Fatalf("request %d = %d, want 403", i, rec.Code)
		}
	}
}
