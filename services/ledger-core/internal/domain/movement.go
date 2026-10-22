// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
)

// MovementStatus is where a staged movement stands (ADR-019). It starts at
// open and only moves forward: authorized -> captured -> dispatched (stages may
// be skipped), then one of the terminal statuses. Writes tagged with the
// movement move it forward (Movement.Admit); the close that ends it comes later.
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

// MovementStage is the step of a movement a write belongs to (ADR-019 §2).
// authorize, capture and dispatch are ordered and move the movement's status
// forward; complete and fail tag the writes that pay out, book components or
// undo, and are accepted at any time the movement is not terminal.
type MovementStage string

// Movement stages a write can carry.
const (
	StageAuthorize MovementStage = "authorize"
	StageCapture   MovementStage = "capture"
	StageDispatch  MovementStage = "dispatch"
	StageComplete  MovementStage = "complete"
	StageFail      MovementStage = "fail"
)

var movementStages = []MovementStage{StageAuthorize, StageCapture, StageDispatch, StageComplete, StageFail}

// Valid reports whether s is a stage a write can carry.
func (s MovementStage) Valid() bool {
	for _, k := range movementStages {
		if s == k {
			return true
		}
	}
	return false
}

// status is the movement status an ordered stage leaves the movement in, and
// false for the stages that do not move it.
func (s MovementStage) status() (MovementStatus, bool) {
	switch s {
	case StageAuthorize:
		return MovementAuthorized, true
	case StageCapture:
		return MovementCaptured, true
	case StageDispatch:
		return MovementDispatched, true
	}
	return "", false
}

// rank orders the statuses a movement walks through before it ends.
func (s MovementStatus) rank() int {
	switch s {
	case MovementOpen:
		return 0
	case MovementAuthorized:
		return 1
	case MovementCaptured:
		return 2
	case MovementDispatched:
		return 3
	}
	return -1
}

// MovementRef names the movement a write belongs to and the stage it is
// written in: the `movement` object of the tagged writes, stored on the
// transaction or hold as movement_id and movement_stage.
type MovementRef struct {
	ID    uuid.UUID     `json:"id"`
	Stage MovementStage `json:"stage"`
}

var (
	// ErrMovementStageInvalid: the write names a stage the movement has already
	// passed. Maps to 409 movement_stage_invalid.
	ErrMovementStageInvalid = errors.New("domain: the movement is past that stage")
	// ErrMovementClosed: the movement is terminal, so no write can name it. Maps
	// to 409 movement_closed.
	ErrMovementClosed = errors.New("domain: the movement is closed")
	// ErrMovementRequired: a posting on a transit account needs a transaction
	// that names a movement. Maps to 422 movement_required.
	ErrMovementRequired = errors.New("domain: a posting on a transit account needs a movement")
	// ErrMovementTransitOverdrawn: a write took the movement's transit below
	// zero, paying out or booking more than was captured. Maps to 422
	// movement_transit_overdrawn.
	ErrMovementTransitOverdrawn = errors.New("domain: the movement's transit would go negative")
)

// Check validates the shape of a reference: a movement id and a known stage.
func (r MovementRef) Check() error {
	if r.ID == uuid.Nil {
		return fmt.Errorf("movement.id is required")
	}
	if !r.Stage.Valid() {
		return fmt.Errorf("movement.stage must be one of authorize|capture|dispatch|complete|fail")
	}
	return nil
}

// Admit judges a write at stage against the movement's status (ADR-019 §2) and
// returns the status the movement is left in. A terminal movement admits
// nothing; an ordered stage is admitted while the movement has not passed it
// (skipping stages is allowed, repeating one is too), and moves the status to
// it; complete and fail leave the status as it is.
func (m Movement) Admit(stage MovementStage) (MovementStatus, error) {
	if m.Status.Terminal() {
		return m.Status, fmt.Errorf("%w: movement %s is %s", ErrMovementClosed, m.ID, m.Status)
	}
	to, ordered := stage.status()
	if !ordered {
		return m.Status, nil
	}
	if m.Status.rank() > to.rank() {
		return m.Status, fmt.Errorf("%w: movement %s is %s, a write at stage %s is too late", ErrMovementStageInvalid, m.ID, m.Status, stage)
	}
	return to, nil
}

// MaxMovementReference bounds Movement.Reference, as the table does.
const MaxMovementReference = 255

var movementTypeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidMovementType reports whether t is a usable movement type: lower case,
// digits and . _ -, starting with a letter or digit, at most 64 characters. The
// same shape as a posting rule's event type.
func ValidMovementType(t string) bool { return movementTypeRe.MatchString(t) }
