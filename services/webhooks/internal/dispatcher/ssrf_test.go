// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package dispatcher

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIsBlockedIP(t *testing.T) {
	cases := []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", true},                            // loopback
		{"::1", true},                                  // loopback v6
		{"10.0.0.5", true},                             // RFC1918
		{"172.16.5.4", true},                           // RFC1918
		{"192.168.1.1", true},                          // RFC1918
		{"169.254.1.1", true},                          // link-local
		{"169.254.169.254", true},                      // cloud metadata endpoint
		{"fe80::1", true},                              // link-local v6
		{"fc00::1", true},                              // unique-local v6 (IsPrivate)
		{"224.0.0.1", true},                            // multicast
		{"0.0.0.0", true},                              // unspecified
		{"100.64.0.1", true},                           // CGNAT RFC6598
		{"::ffff:10.0.0.1", true},                      // IPv4-mapped private
		{"::ffff:169.254.169.254", true},               // IPv4-mapped metadata
		{"64:ff9b::a00:1", true},                       // NAT64 wrapping 10.0.0.1
		{"2002:a00:1::1", true},                        // 6to4 wrapping 10.0.0.1
		{"2001:0:4136:e378:8000:63bf:3fff:fdd2", true}, // Teredo
		{"240.0.0.1", true},                            // reserved
		{"198.18.0.1", true},                           // benchmarking
		{"203.0.113.7", true},                          // documentation
		{"::10.0.0.1", true},                           // IPv4-compatible
		{"8.8.8.8", false},                             // public
		{"1.1.1.1", false},                             // public
		{"2606:4700:4700::1111", false},                // public v6
	}
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Fatalf("bad test ip %q", c.ip)
		}
		if got := isBlockedIP(ip); got != c.blocked {
			t.Errorf("isBlockedIP(%s) = %v, want %v", c.ip, got, c.blocked)
		}
	}
}

// The hardened client must refuse to connect to a loopback address even though
// the target is a valid, reachable server. This is the same connect-time IP
// check that stops a redirect or DNS-rebind to an internal address.
func TestSafeClientRejectsLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := newSafeClient(2 * time.Second)
	c := claimed(srv.URL, "lcwh_x") // srv.URL is 127.0.0.1:PORT
	_, err := Send(context.Background(), client, c)
	if err == nil {
		t.Fatal("expected the SSRF guard to block a loopback delivery")
	}
	if !strings.Contains(err.Error(), "blocked address") {
		t.Fatalf("expected SSRF guard error, got %v", err)
	}
}

// Every hop (initial request or redirect target) is dialed through the guarded
// transport, so a Location pointing at an internal address is refused at
// connect time. Redirects and the initial request share this exact mechanism,
// which is also what defeats DNS rebinding (the connect-time IP is vetted, not
// just the URL seen at validation time).
func TestSafeClientRejectsInternalTarget(t *testing.T) {
	client := newSafeClient(2 * time.Second)
	_, err := client.Get("http://169.254.169.254/latest/meta-data/")
	if err == nil {
		t.Fatal("expected metadata endpoint to be blocked")
	}
	if !strings.Contains(err.Error(), "blocked address") {
		t.Fatalf("expected SSRF guard error, got %v", err)
	}
}

func TestSafeControlBlocksMetadata(t *testing.T) {
	if err := safeControl("tcp", "169.254.169.254:80", nil); err == nil {
		t.Fatal("safeControl must block the metadata endpoint")
	}
	if err := safeControl("tcp", "8.8.8.8:443", nil); err != nil {
		t.Fatalf("safeControl must allow a public address, got %v", err)
	}
}

// DNS rebinding: a name that resolves to an internal address is stopped at
// connect time, after resolution. "localhost" stands in for an attacker's
// name whose A record points at 127.0.0.1.
func TestSafeClientRejectsNameResolvingToInternalIP(t *testing.T) {
	client := newSafeClient(2 * time.Second)
	_, err := client.Get("http://localhost:9/")
	if err == nil || !strings.Contains(err.Error(), "blocked address") {
		t.Fatalf("expected SSRF guard error, got %v", err)
	}
}

func TestRedirectPolicy(t *testing.T) {
	client := newSafeClient(2 * time.Second)
	mk := func(u string) *http.Request { r, _ := http.NewRequest(http.MethodPost, u, nil); return r }
	first := mk("https://hooks.example.com/a")
	cases := []struct {
		name string
		to   string
		via  []*http.Request
		ok   bool
	}{
		{"same host path", "https://hooks.example.com/b", []*http.Request{first}, true},
		{"other host", "https://evil.example.net/b", []*http.Request{first}, false},
		{"https to http", "http://hooks.example.com/b", []*http.Request{first}, false},
		{"too many", "https://hooks.example.com/b", []*http.Request{first, first, first}, false},
	}
	for _, c := range cases {
		err := client.CheckRedirect(mk(c.to), c.via)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}
