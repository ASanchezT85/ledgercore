// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"time"

	"github.com/google/uuid"
)

// Session lifetimes: it dies after SessionIdleTimeout without use, and in any
// case SessionMaxAge after login.
const (
	SessionIdleTimeout = 30 * time.Minute
	SessionMaxAge      = 12 * time.Hour
)

// Session states. Login creates a session as SessionPasswordVerified when a
// second factor is required (roadmap 7.3) and as SessionActive otherwise; only
// an active session authorizes anything.
const (
	SessionPasswordVerified = "password_verified"
	SessionActive           = "active"
)

// Session is the server-side record behind the session cookie. The cookie
// holds a random secret; only its SHA-256 (SecretHash) is stored.
type Session struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	UserID     uuid.UUID
	SecretHash []byte
	CSRFSecret string
	State      string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
}

// Live reports whether the session is within both its idle and absolute
// lifetimes at now.
func (s Session) Live(now time.Time) bool {
	return now.Before(s.ExpiresAt) && now.Before(s.LastSeenAt.Add(SessionIdleTimeout))
}
