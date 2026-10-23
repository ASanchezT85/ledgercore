// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
)

// Verification channels.
const (
	ChannelEmail = "email"
	ChannelPhone = "phone"
)

// Limits of the one-time verification codes (roadmap 7.4).
const (
	CodeTTL = 10 * time.Minute
	// CodeMaxAttempts wrong guesses kill a code; the user must ask for another.
	CodeMaxAttempts = 5
	// ResendCooldown is the minimum gap between two codes for one channel, and
	// MaxCodesPerHour the cap on codes per channel per hour.
	ResendCooldown  = 60 * time.Second
	MaxCodesPerHour = 5
)

// VerificationCode is a one-time code row. The plaintext is never stored.
type VerificationCode struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	UserID     uuid.UUID
	Channel    string
	SecretHash []byte
	ExpiresAt  time.Time
	CreatedAt  time.Time
}

// NewVerificationCode returns a fresh 6-digit code (from crypto/rand, leading
// zeros kept) and the row that stores its salted hash.
func NewVerificationCode(tenantID, userID uuid.UUID, channel string, now time.Time) (plain string, vc VerificationCode, err error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", VerificationCode{}, fmt.Errorf("domain: read random: %w", err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return "", VerificationCode{}, fmt.Errorf("domain: generate code id: %w", err)
	}
	plain = fmt.Sprintf("%06d", n.Int64())
	return plain, VerificationCode{
		ID: id, TenantID: tenantID, UserID: userID, Channel: channel,
		SecretHash: HashCode(id, plain), ExpiresAt: now.Add(CodeTTL), CreatedAt: now,
	}, nil
}

// HashCode salts the code with the row id so equal codes hash differently.
func HashCode(id uuid.UUID, code string) []byte {
	h := sha256.Sum256([]byte(id.String() + ":" + code))
	return h[:]
}

// CodeMatches compares a submitted code with a stored hash in constant time.
func CodeMatches(id uuid.UUID, submitted string, stored []byte) bool {
	return subtle.ConstantTimeCompare(HashCode(id, submitted), stored) == 1
}
