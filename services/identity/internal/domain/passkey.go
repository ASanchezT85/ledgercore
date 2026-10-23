// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"time"

	"github.com/google/uuid"
)

// Passkey is one WebAuthn credential of a user. Credential is the WebAuthn
// library's record as JSON (public key and sign counter; nothing secret).
type Passkey struct {
	ID           uuid.UUID
	CredentialID []byte
	Credential   []byte
	Name         string
	CreatedAt    time.Time
	LastUsedAt   *time.Time
}

// Passkey ceremony kinds.
const (
	CeremonyRegistration = "registration"
	CeremonyAssertion    = "assertion"
)

// PasskeyCeremonyTTL is how long a challenge stays valid.
const PasskeyCeremonyTTL = 5 * time.Minute
