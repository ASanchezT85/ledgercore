// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// Progressive lockout: the first free wrong passwords cost nothing; each one
// after that locks the door for twice as long as the last, up to MaxLockout.
// A counter forgets itself after LockoutDecay without failures. The IP
// counter gets a much larger allowance than the account one: many people can
// share an address (an office, a NAT), nobody shares an account.
const (
	FreeAccountAttempts = 5
	FreeIPAttempts      = 20
	BaseLockout         = 30 * time.Second
	MaxLockout          = 15 * time.Minute
	LockoutDecay        = time.Hour

	ThrottleScopeAccount = "account"
	ThrottleScopeIP      = "ip"
)

// LockoutFor returns how long to lock after the n-th consecutive failure
// (zero while n is within the free attempts).
func LockoutFor(failures, free int) time.Duration {
	if failures <= free {
		return 0
	}
	d := BaseLockout
	for i := free + 1; i < failures && d < MaxLockout; i++ {
		d *= 2
	}
	return min(d, MaxLockout)
}

// ThrottleKey hashes a throttle subject (a normalized email or an IP) so the
// table stores neither. The same email gets the same key whether or not an
// account exists, which is what keeps the responses identical.
func ThrottleKey(scope, subject string) string {
	h := sha256.Sum256([]byte(scope + "\x00" + subject))
	return hex.EncodeToString(h[:])
}
