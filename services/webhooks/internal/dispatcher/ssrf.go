// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package dispatcher

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/ASanchezT85/ledgercore/services/webhooks/internal/domain"
)

// SSRF hardening for the delivery worker.
//
// Webhook endpoints are attacker-controlled URLs. Without a network policy the
// dispatcher would happily POST to loopback, RFC1918, link-local (including the
// cloud metadata endpoint 169.254.169.254) or other reserved ranges, turning
// the service into a server-side request forgery pivot into the internal
// network.
//
// The guard validates the *actual IP a connection is opened to*, via the
// dialer Control hook, which runs for the initial request AND for every
// redirect hop after DNS resolution. Validating the connect-time IP (not just
// the URL) closes the TOCTOU / DNS-rebinding gap where a hostname resolves to a
// public IP at check time and an internal IP at connect time. Redirects are
// additionally capped, and the transport keeps strict timeouts.

const (
	// maxRedirects bounds how many redirect hops a delivery may follow. Each
	// hop is still IP-validated by the dialer Control hook.
	maxRedirects = 3
	// dialTimeout bounds the TCP connect per hop.
	dialTimeout = 5 * time.Second
	// tlsTimeout bounds the TLS handshake per hop.
	tlsTimeout = 5 * time.Second
)

// errBlockedIP is returned by the dialer when a destination resolves to a
// non-public address.
type errBlockedIP struct{ ip string }

func (e errBlockedIP) Error() string {
	return fmt.Sprintf("dispatcher: refusing to connect to blocked address %s (SSRF guard)", e.ip)
}

// isBlockedIP is the dispatcher's name for the shared network policy
// (domain.IsBlockedIP): loopback, private, link-local (including the cloud
// metadata address), CGNAT, multicast, reserved and tunnelling ranges
// (NAT64, 6to4, Teredo), unspecified. Only plain public unicast passes.
func isBlockedIP(ip net.IP) bool { return domain.IsBlockedIP(ip) }

// safeControl is the net.Dialer Control hook. address is "host:port" with host
// already resolved to a literal IP, so validating it here vets the exact peer
// the socket connects to.
func safeControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("dispatcher: cannot parse dial address %q: %w", address, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// Control always receives a resolved IP literal; a non-IP here is
		// unexpected, so fail closed.
		return errBlockedIP{ip: host}
	}
	if isBlockedIP(ip) {
		return errBlockedIP{ip: ip.String()}
	}
	return nil
}

// newSafeClient builds the hardened HTTP client used by the dispatcher: a
// per-hop IP allow-check, capped redirects and strict timeouts.
func newSafeClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
		Control:   safeControl,
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("dispatcher: stopped after %d redirects", maxRedirects)
			}
			// The redirected request replays the signed body: it may only go
			// to the same host, and never from https down to http.
			first := via[0].URL
			if req.URL.Hostname() != first.Hostname() {
				return fmt.Errorf("dispatcher: refusing a redirect to another host")
			}
			if first.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("dispatcher: refusing a redirect from https to http")
			}
			return nil
		},
	}
}
