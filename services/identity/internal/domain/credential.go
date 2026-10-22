// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"fmt"
	"regexp"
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
	// AllowedCIDRs is reserved for the IP allow-list (7.7); not enforced yet.
	AllowedCIDRs []string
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
