// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"time"

	"github.com/google/uuid"
)

// Security alert kinds (roadmap 7.10).
const (
	AlertCredentialFirstUse = "credential_first_use" // a credential's first accepted request
	AlertCredentialNewIP    = "credential_new_ip"    // an accepted request from an address the credential never used
	AlertRejectionBurst     = "rejection_burst"      // BurstThreshold rejections from one address or credential in one window
)

// Severities.
const (
	SeverityInfo    = "info"
	SeverityWarning = "warning"
	SeverityHigh    = "high"
)

// A burst is BurstThreshold rejections for one key inside one BurstWindow. The
// alert is raised once, at the request that reaches the threshold.
const (
	BurstWindow    = 5 * time.Minute
	BurstThreshold = 20
)

// SecurityAlert is one row of the append-only alert trail. TenantID is nil for
// an alert no tenant can be blamed for (a burst of unknown keys): only the
// operator sees those.
type SecurityAlert struct {
	ID           int64
	OccurredAt   time.Time
	TenantID     *uuid.UUID
	Kind         string
	Severity     string
	CredentialID *uuid.UUID
	ClientIP     string
	Details      map[string]any
}
