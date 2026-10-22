// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"regexp"
	"time"

	"github.com/google/uuid"
)

// MovementStatus is where a staged movement stands (ADR-019). It starts at
// open and only moves forward: authorized -> captured -> dispatched (stages may
// be skipped), then one of the terminal statuses. Nothing moves it yet; the
// tagged writes that do come after the object itself.
type MovementStatus string

// Movement statuses.
const (
	MovementOpen       MovementStatus = "open"
	MovementAuthorized MovementStatus = "authorized"
	MovementCaptured   MovementStatus = "captured"
	MovementDispatched MovementStatus = "dispatched"
	MovementCompleted  MovementStatus = "completed"
	MovementFailed     MovementStatus = "failed"
	MovementCancelled  MovementStatus = "cancelled"
)

var movementStatuses = []MovementStatus{
	MovementOpen, MovementAuthorized, MovementCaptured, MovementDispatched,
	MovementCompleted, MovementFailed, MovementCancelled,
}

// Valid reports whether s is one of the known statuses.
func (s MovementStatus) Valid() bool {
	for _, k := range movementStatuses {
		if s == k {
			return true
		}
	}
	return false
}

// Terminal reports whether the movement has ended: completed, failed or
// cancelled.
func (s MovementStatus) Terminal() bool {
	return s == MovementCompleted || s == MovementFailed || s == MovementCancelled
}

// NonTerminalMovementStatuses lists the statuses of a movement that is still
// going: what "open" means to the list filter (ADR-019 §8), where a movement
// that was authorized or captured is as open as one that has just begun.
func NonTerminalMovementStatuses() []MovementStatus {
	return []MovementStatus{MovementOpen, MovementAuthorized, MovementCaptured, MovementDispatched}
}

// Movement is one operation of a tenant, in one ledger, from the moment it
// opens to the moment it ends. Type is the tenant's own label (remittance,
// payroll_run...) and Reference its id for the operation; the ledger gives
// neither a meaning (C7).
type Movement struct {
	ID             uuid.UUID      `json:"id"`
	TenantID       uuid.UUID      `json:"tenant_id"`
	LedgerID       uuid.UUID      `json:"ledger_id"`
	IdempotencyKey string         `json:"idempotency_key"`
	Type           string         `json:"type"`
	Reference      string         `json:"reference,omitempty"`
	Status         MovementStatus `json:"status"`
	// FXQuoteID is the quote the operation was priced with, when it was.
	FXQuoteID   *uuid.UUID        `json:"fx_quote_id,omitempty"`
	OpenedAt    time.Time         `json:"opened_at"`
	LastStageAt time.Time         `json:"last_stage_at"`
	ClosedAt    *time.Time        `json:"closed_at,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// MaxMovementReference bounds Movement.Reference, as the table does.
const MaxMovementReference = 255

var movementTypeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidMovementType reports whether t is a usable movement type: lower case,
// digits and . _ -, starting with a letter or digit, at most 64 characters. The
// same shape as a posting rule's event type.
func ValidMovementType(t string) bool { return movementTypeRe.MatchString(t) }
