// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package ident

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
)

func req(remote string, xff ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://api.test/v1/x", nil)
	r.RemoteAddr = remote
	for _, v := range xff {
		r.Header.Add("X-Forwarded-For", v)
	}
	return r
}

func TestClientIP(t *testing.T) {
	trusted, invalid := ParseTrustedProxies("10.0.0.0/8, 172.16.5.9, fd00::/8, ::ffff:192.168.0.0/112, nonsense")
	if len(trusted) != 4 || len(invalid) != 1 || invalid[0] != "nonsense" {
		t.Fatalf("parse: %v, invalid %v", trusted, invalid)
	}
	for name, tc := range map[string]struct {
		r    *http.Request
		set  bool // use the trusted set
		want string
	}{
		"no proxies configured: the peer, header ignored": {req("203.0.113.7:5000", "1.2.3.4"), false, "203.0.113.7"},
		"untrusted peer spoofing the header":              {req("203.0.113.7:5000", "10.0.0.1, 1.2.3.4"), true, "203.0.113.7"},
		"trusted peer: the client it reports":             {req("10.0.0.2:80", "198.51.100.9"), true, "198.51.100.9"},
		"client-written left entries are never read": {
			req("10.0.0.2:80", "6.6.6.6, 198.51.100.9"), true, "198.51.100.9"},
		"chain of trusted proxies is walked":           {req("10.0.0.2:80", "198.51.100.9, 10.1.1.1, 172.16.5.9"), true, "198.51.100.9"},
		"outermost trusted proxy's report is final":    {req("10.0.0.2:80", "6.6.6.6, 10.9.9.9"), true, "6.6.6.6"},
		"header split across lines":                    {req("10.0.0.2:80", "6.6.6.6", "198.51.100.9"), true, "198.51.100.9"},
		"trusted peer without the header":              {req("10.0.0.2:80"), true, "10.0.0.2"},
		"garbage from a trusted proxy keeps the proxy": {req("10.0.0.2:80", "198.51.100.9, not-an-ip"), true, "10.0.0.2"},
		"ipv6 client behind a trusted proxy":           {req("10.0.0.2:80", "2001:db8::1"), true, "2001:db8::1"},
		"ipv6 trusted peer":                            {req("[fd00::5]:443", "203.0.113.50"), true, "203.0.113.50"},
		"ipv6 peer outside the set":                    {req("[2001:db8::9]:443", "1.1.1.1"), true, "2001:db8::9"},
		"ipv4-mapped peer is unmapped":                 {req("[::ffff:10.0.0.3]:80", "198.51.100.1"), true, "198.51.100.1"},
		"mapped trusted prefix matches ipv4":           {req("192.168.4.4:80", "198.51.100.2"), true, "198.51.100.2"},
		"unparseable peer":                             {req("garbage"), true, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var set = trusted
			if !tc.set {
				set = nil
			}
			if got := ClientIP(tc.r, set); got != tc.want {
				t.Fatalf("ClientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

// The middleware hands identity the resolved address, and a forged header from
// an untrusted peer never reaches it.
func TestSignedRequestCarriesTheResolvedClientIP(t *testing.T) {
	for name, tc := range map[string]struct {
		trusted string
		remote  string
		xff     string
		want    string
	}{
		"direct":                      {"", "203.0.113.7:1", "", "203.0.113.7"},
		"forged header, no proxy":     {"", "203.0.113.7:1", "198.51.100.1", "203.0.113.7"},
		"forged header, other peer":   {"10.0.0.0/8", "203.0.113.7:1", "198.51.100.1", "203.0.113.7"},
		"through a trusted proxy":     {"10.0.0.0/8", "10.2.2.2:1", "198.51.100.1", "198.51.100.1"},
		"through an ipv6 proxy range": {"fd00::/8", "[fd00::1]:1", "198.51.100.1", "198.51.100.1"},
	} {
		t.Run(name, func(t *testing.T) {
			f, srv := newFakeIdentity(t)
			mw := RequireAuthConfig(AuthConfig{
				JWKSURL: srv.URL + "/.well-known/jwks.json", ExpectedIssuer: DefaultIssuer,
				InternalToken: testToken, Environment: EnvLive, TrustedProxies: []string{tc.trusted},
			})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusNoContent)
			}))
			r := signedRequest(http.MethodGet, "/v1/ledgers", "", nil)
			r.RemoteAddr = tc.remote
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, r)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body)
			}
			var sent reqsig.VerifyRequest
			if err := json.Unmarshal(f.lastBody, &sent); err != nil {
				t.Fatal(err)
			}
			if sent.ClientIP != tc.want {
				t.Fatalf("client_ip sent to identity = %q, want %q", sent.ClientIP, tc.want)
			}
		})
	}
}

// ip_not_allowed from identity reaches the client unchanged (403), it is not an outage.
func TestIPNotAllowedIsRelayed(t *testing.T) {
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"ip_not_allowed","message":"this credential may not be used from 203.0.113.7"}}`))
	}))
	defer deny.Close()
	h, got := newSigMiddleware(deny.URL, testToken, EnvLive)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedRequest(http.MethodGet, "/v1/ledgers", "", nil))
	if rec.Code != http.StatusForbidden || errCode(t, rec) != "ip_not_allowed" || got.ran {
		t.Fatalf("got %d %s ran=%v", rec.Code, rec.Body, got.ran)
	}
}
