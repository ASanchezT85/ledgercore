// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"time"
)

// One-time token kinds and lifetimes.
const (
	TokenKindInvite = "invite"
	TokenKindReset  = "reset"

	InviteTTL = 7 * 24 * time.Hour
	ResetTTL  = time.Hour
)

// NewSecretToken returns 32 random bytes base64url-encoded (256 bits, no
// padding) and its SHA-256. Only the hash is ever stored: the plaintext
// travels in the email link or the session cookie and is gone from our
// side the moment it is sent.
func NewSecretToken() (plain string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, fmt.Errorf("domain: read random: %w", err)
	}
	plain = base64.RawURLEncoding.EncodeToString(b)
	return plain, HashToken(plain), nil
}

// HashToken is the lookup key of a secret token. SHA-256 (not a slow KDF) is
// right here: the input has 256 bits of entropy, so there is nothing to
// brute-force.
func HashToken(plain string) []byte {
	h := sha256.Sum256([]byte(plain))
	return h[:]
}
