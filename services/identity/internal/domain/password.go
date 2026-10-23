// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters: the OWASP Password Storage Cheat Sheet minimum
// (19 MiB, t=2, p=1), which keeps a login under ~50 ms on the 1-vCPU demo
// VPS. Raise them as hardware allows: every hash carries its own parameters,
// so old ones keep verifying.
const (
	argonMemoryKiB = 19 * 1024
	argonTime      = 2
	argonThreads   = 1
	argonSaltLen   = 16
	argonKeyLen    = 32
)

// Password policy.
const (
	MinPasswordLength = 12
	MaxPasswordLength = 128 // bounds the hashing work an attacker can force
)

// ErrWeakPassword wraps the reason a password was refused.
var ErrWeakPassword = errors.New("password refused")

//go:embed common_passwords.txt
var commonPasswordsRaw string

var commonPasswords = func() map[string]struct{} {
	m := map[string]struct{}{}
	for _, l := range strings.Split(commonPasswordsRaw, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			m[l] = struct{}{}
		}
	}
	return m
}()

// CheckPassword enforces the policy: 12-128 characters, not on the
// common-passwords list (compared case-insensitively), not one repeated
// character, and not the user's email or its local part.
func CheckPassword(password, email string) error {
	n := utf8.RuneCountInString(password)
	switch {
	case n < MinPasswordLength:
		return fmt.Errorf("%w: must be at least %d characters", ErrWeakPassword, MinPasswordLength)
	case n > MaxPasswordLength:
		return fmt.Errorf("%w: must be at most %d characters", ErrWeakPassword, MaxPasswordLength)
	}
	lower := strings.ToLower(password)
	if _, common := commonPasswords[lower]; common {
		return fmt.Errorf("%w: it is on the list of commonly used passwords", ErrWeakPassword)
	}
	if strings.Trim(lower, string([]rune(lower)[:1])) == "" {
		return fmt.Errorf("%w: it repeats a single character", ErrWeakPassword)
	}
	if email = strings.ToLower(email); email != "" {
		local, _, _ := strings.Cut(email, "@")
		if lower == email || lower == local {
			return fmt.Errorf("%w: it must not be your email", ErrWeakPassword)
		}
	}
	return nil
}

// HashPassword returns a PHC-style argon2id string:
// $argon2id$v=19$m=19456,t=2,p=1$<salt b64>$<hash b64>
func HashPassword(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("domain: read salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version,
		argonMemoryKiB, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

type argonParams struct {
	memory, time uint32
	threads      uint8
}

func parseHash(encoded string) (p argonParams, salt, key []byte, err error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return p, nil, nil, errors.New("domain: not an argon2id hash")
	}
	var version int
	if _, err = fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return p, nil, nil, errors.New("domain: unsupported argon2 version")
	}
	if _, err = fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.threads); err != nil {
		return p, nil, nil, fmt.Errorf("domain: bad argon2 params: %w", err)
	}
	if salt, err = base64.RawStdEncoding.DecodeString(parts[4]); err != nil {
		return p, nil, nil, err
	}
	if key, err = base64.RawStdEncoding.DecodeString(parts[5]); err != nil {
		return p, nil, nil, err
	}
	return p, salt, key, nil
}

// VerifyPassword compares password to an encoded hash in constant time. A
// malformed hash never verifies.
func VerifyPassword(password, encoded string) bool {
	p, salt, key, err := parseHash(encoded)
	if err != nil || len(key) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, p.time, p.memory, p.threads, uint32(len(key)))
	return subtle.ConstantTimeCompare(got, key) == 1
}

// dummyPasswordHash is verified when the account does not exist (or cannot
// sign in), so the response time does not reveal it.
var dummyPasswordHash, _ = HashPassword("timing-equalizer-not-a-real-password")

// BurnVerify spends the cost of one password verification.
func BurnVerify(password string) { VerifyPassword(password, dummyPasswordHash) }
