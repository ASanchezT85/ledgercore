// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// API credential lifetimes (ADR-023).
const (
	CredentialDefaultTTL = 180 * 24 * time.Hour
	CredentialMaxTTL     = 365 * 24 * time.Hour
	// RotationDefaultOverlap is how long the old credential keeps working after
	// a rotation; RotationMaxOverlap bounds what a caller may ask for.
	RotationDefaultOverlap = 24 * time.Hour
	RotationMaxOverlap     = 7 * 24 * time.Hour
)

const (
	apiKeyRandomLength    = 20
	apiSecretRandomLength = 48
)

// apiKeyPattern is the shape of the public key id: ak_<env>_<20 base62>.
var apiKeyPattern = regexp.MustCompile(`^ak_(sandbox|live)_[0-9A-Za-z]{20}$`)

// ValidAPIKeyID reports whether s looks like a credential's public key id. The
// environment is part of the id, so a key can be told apart before any lookup.
func ValidAPIKeyID(s string) bool { return apiKeyPattern.MatchString(s) }

// APICredential is a key id plus a secret that signs every request. The
// plaintext secret exists only in the response that creates it; SecretEnc is
// the secret sealed with the master key (keycrypt).
type APICredential struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	Environment string
	Name        string
	APIKey      string
	SecretEnc   string
	Scopes      []string
	// AllowedCIDRs is the IP allow-list (7.7), canonical CIDR text, IPv4 and
	// IPv6. Empty means "any address"; IPMode says what a request from outside
	// a non-empty list gets.
	AllowedCIDRs []string
	IPMode       string
	CreatedBy    string
	CreatedAt    time.Time
	ExpiresAt    time.Time
	RevokedAt    *time.Time
	RotatedTo    *uuid.UUID
}

// Revoked reports whether the credential was revoked.
func (c APICredential) Revoked() bool { return c.RevokedAt != nil }

// Expired reports whether the credential's term ended at or before now.
func (c APICredential) Expired(now time.Time) bool { return !now.Before(c.ExpiresAt) }

// Usable reports whether the credential can sign requests at now.
func (c APICredential) Usable(now time.Time) bool { return !c.Revoked() && !c.Expired(now) }

// IP allow-list modes (roadmap 7.7).
const (
	IPModeObserve = "observe" // let the request pass, record and count the address
	IPModeEnforce = "enforce" // refuse with 403 ip_not_allowed
)

// MaxAllowedCIDRs bounds a credential's list.
const MaxAllowedCIDRs = 50

// ValidIPMode reports whether m is a known mode.
func ValidIPMode(m string) bool { return m == IPModeObserve || m == IPModeEnforce }

// NormalizeAllowlist validates a list of IPs and CIDRs (v4 and v6) and returns
// it canonical: a bare address becomes /32 or /128, host bits are masked,
// IPv4-mapped IPv6 is unmapped, duplicates collapse. A /0 is refused: it
// matches every address, which is what an empty list already says.
func NormalizeAllowlist(entries []string) ([]string, error) {
	if len(entries) > MaxAllowedCIDRs {
		return nil, fmt.Errorf("at most %d entries", MaxAllowedCIDRs)
	}
	out := make([]string, 0, len(entries))
	seen := map[string]bool{}
	for _, raw := range entries {
		raw = strings.TrimSpace(raw)
		var p netip.Prefix
		if strings.Contains(raw, "/") {
			var err error
			if p, err = netip.ParsePrefix(raw); err != nil {
				return nil, fmt.Errorf("%q is not a valid CIDR", raw)
			}
		} else {
			a, err := netip.ParseAddr(raw)
			if err != nil {
				return nil, fmt.Errorf("%q is not a valid IP address or CIDR", raw)
			}
			if a.Zone() != "" {
				return nil, fmt.Errorf("%q: zones are not allowed", raw)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if p.Addr().Is4In6() { // ::ffff:a.b.c.d/n is the IPv4 range a.b.c.d/(n-96)
			if p.Bits() < 96 {
				return nil, fmt.Errorf("%q: a mapped IPv4 prefix must be at least /96", raw)
			}
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		if p.Bits() == 0 {
			return nil, fmt.Errorf("%q matches every address; leave the list empty to allow any", raw)
		}
		s := p.Masked().String()
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}

// AllowsIP reports whether ip is covered by the list. An empty list allows
// everything; a non-empty list never allows an address that cannot be parsed.
func (c APICredential) AllowsIP(ip string) bool {
	if len(c.AllowedCIDRs) == 0 {
		return true
	}
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap().WithZone("")
	for _, s := range c.AllowedCIDRs {
		if p, err := netip.ParsePrefix(s); err == nil && p.Contains(a) {
			return true
		}
	}
	return false
}

// IPEvent is one distinct address seen outside a credential's allow-list.
type IPEvent struct {
	IP          string
	Outcome     string // "observed" (let through) | "rejected" (403 ip_not_allowed)
	Hits        int64
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// NewCredentialPair generates a fresh public key id and plaintext secret for an
// environment, from crypto/rand.
func NewCredentialPair(environment string) (apiKey, apiSecret string, err error) {
	if !ValidEnvironment(environment) {
		return "", "", fmt.Errorf("domain: invalid environment %q", environment)
	}
	k, err := randomBase62(apiKeyRandomLength)
	if err != nil {
		return "", "", fmt.Errorf("domain: generate api key: %w", err)
	}
	s, err := randomBase62(apiSecretRandomLength)
	if err != nil {
		return "", "", fmt.Errorf("domain: generate api secret: %w", err)
	}
	return "ak_" + environment + "_" + k, "as_" + environment + "_" + s, nil
}
