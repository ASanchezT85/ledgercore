// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package ident

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
)

// EnvTrustedProxies lists the proxies (comma-separated IPs or CIDRs) whose
// X-Forwarded-For this service believes (roadmap 7.7). Empty trusts none: the
// client address is then the TCP peer and the header is ignored.
const EnvTrustedProxies = "LEDGERCORE_TRUSTED_PROXIES"

// ParseTrustedProxies parses a comma-separated list of IPs and CIDRs. Entries
// that do not parse are dropped (and reported): trusting less is the safe side.
func ParseTrustedProxies(list string) (prefixes []netip.Prefix, invalid []string) {
	for _, raw := range strings.Split(list, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if p, err := netip.ParsePrefix(raw); err == nil {
			prefixes = append(prefixes, netip.PrefixFrom(p.Addr().Unmap(), unmapBits(p)).Masked())
			continue
		}
		if a, err := netip.ParseAddr(raw); err == nil {
			a = a.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		invalid = append(invalid, raw)
	}
	return prefixes, invalid
}

// unmapBits keeps the mask meaningful when a v4-mapped v6 prefix is unmapped.
func unmapBits(p netip.Prefix) int {
	if p.Addr().Is4In6() && p.Bits() >= 96 {
		return p.Bits() - 96
	}
	return p.Bits()
}

func trustedProxiesFromConfig(cfg []string) []netip.Prefix {
	list := strings.Join(cfg, ",")
	if len(cfg) == 0 {
		list = os.Getenv(EnvTrustedProxies)
	}
	prefixes, invalid := ParseTrustedProxies(list)
	if len(invalid) > 0 {
		slog.Error("ignoring invalid "+EnvTrustedProxies+" entries (they are not trusted)", "entries", invalid)
	}
	return prefixes
}

func inPrefixes(a netip.Addr, set []netip.Prefix) bool {
	for _, p := range set {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ClientIP returns the address a request really came from, as text, or "" when
// it cannot be told. X-Forwarded-For is believed only while the hop that
// delivered it is in trusted: starting from the TCP peer it walks the header
// from the right and stops at the first address that is not a trusted proxy.
// Entries to the left of that are whatever the client wrote and are never read,
// so a spoofed header can not change the answer, and a peer that is not a
// trusted proxy gets its own address no matter what the header says.
func ClientIP(r *http.Request, trusted []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	cur, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	cur = cur.Unmap().WithZone("")
	if len(trusted) == 0 || !inPrefixes(cur, trusted) {
		return cur.String()
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for i := len(hops) - 1; i >= 0 && inPrefixes(cur, trusted); i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break // a trusted proxy wrote garbage: stay on the proxy's address
		}
		cur = a.Unmap().WithZone("")
	}
	return cur.String()
}
