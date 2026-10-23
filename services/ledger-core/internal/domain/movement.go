// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

// MovementStatus is where a staged movement stands (ADR-019). It starts at
// open and only moves forward: authorized -> captured -> dispatched (stages may
// be skipped), then one of the terminal statuses. Writes tagged with the
// movement move it forward (Movement.Admit); a close ends it (Movement.CloseTo).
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
	// TransitResidual is the transit the movement still held when it closed,
	// per asset (ADR-019 §4, I-14): empty when the close left none, or once
	// writes at stage correct have brought it back to zero.
	TransitResidual []money.Amount `json:"transit_residual,omitempty"`
	// StaleAt is when the sweeper found the movement open past its ledger's
	// stale_movement_after and emitted ledger.movement.stale (ADR-019 §8).
	StaleAt *time.Time `json:"stale_at,omitempty"`
	// ParentMovementID is set on a return or chargeback: a new movement that
	// undoes part or all of a completed one (ADR-019 §6).
	ParentMovementID *uuid.UUID `json:"parent_movement_id,omitempty"`
	// Figures are derived on read (ADR-019 §5), per asset; nil when not read.
	Figures []MovementFigures `json:"-"`
}

// MovementFigures is what one movement did in one asset (ADR-019 §5). Transit
// is the movement's own; Revenue (net credits on revenue accounts) and Cost
// (net debits on expense accounts) add those of its return movements, so a
// refunded operation shows its net margin.
type MovementFigures struct {
	Asset   string
	Transit int64
	Revenue int64
	Cost    int64
}

// Margin is revenue minus cost.
func (f MovementFigures) Margin() int64 { return f.Revenue - f.Cost }

// MovementSummaryRow sums the figures of the movements of one type closed in a
// period, in one asset. Each movement counts its own writes only, so a return
// shows under its own type and nothing is counted twice.
type MovementSummaryRow struct {
	Type      string
	Asset     string
	Movements int64
	Revenue   int64
	Cost      int64
}

// CheckReturnParent judges the movement a return names as its parent: only a
// completed movement is returned, and a return is not returned again (a
// chargeback of a refund is a new return of the original).
func CheckReturnParent(parent Movement) error {
	if parent.ParentMovementID != nil {
		return fmt.Errorf("%w: movement %s is itself a return", ErrReturnParent, parent.ID)
	}
	if parent.Status != MovementCompleted {
		return fmt.Errorf("%w: movement %s is %s; only a completed movement is returned", ErrMovementStageInvalid, parent.ID, parent.Status)
	}
	return nil
}

// MovementStage is the step of a movement a write belongs to (ADR-019 §2).
// authorize, capture and dispatch are ordered and move the movement's status
// forward; complete and fail tag the writes that pay out, book components or
// undo, and are accepted at any time the movement is not terminal. correct is
// the one stage a closed movement accepts, and only while it holds a transit
// residual: it is how that residual is brought back to zero (ADR-019 §4).
type MovementStage string

// Movement stages a write can carry.
const (
	StageAuthorize MovementStage = "authorize"
	StageCapture   MovementStage = "capture"
	StageDispatch  MovementStage = "dispatch"
	StageComplete  MovementStage = "complete"
	StageFail      MovementStage = "fail"
	StageCorrect   MovementStage = "correct"
)

var movementStages = []MovementStage{StageAuthorize, StageCapture, StageDispatch, StageComplete, StageFail, StageCorrect}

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
// transaction or hold as movement_id and movement_stage. Close and Reason are
// instructions of the request, not stored on the write: Close ends the movement
// with that outcome right after the write, and Reason explains a write at stage
// correct (it goes to the audit row). Both are in the write's fingerprint.
type MovementRef struct {
	ID     uuid.UUID      `json:"id"`
	Stage  MovementStage  `json:"stage"`
	Close  MovementStatus `json:"close,omitempty"`
	Reason string         `json:"reason,omitempty"`
}

// MaxCorrectionReason bounds the reason of a write at stage correct.
const MaxCorrectionReason = 1024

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
	// ErrReturnParent: parent_movement_id names a return. Maps to 400.
	ErrReturnParent = errors.New("domain: a return's parent cannot be a return")
)

// Check validates the shape of a reference: a movement id and a known stage.
func (r MovementRef) Check() error {
	if r.ID == uuid.Nil {
		return fmt.Errorf("movement.id is required")
	}
	if !r.Stage.Valid() {
		return fmt.Errorf("movement.stage must be one of authorize|capture|dispatch|complete|fail|correct")
	}
	if r.Stage == StageCorrect {
		if r.Reason == "" || len(r.Reason) > MaxCorrectionReason {
			return fmt.Errorf("movement.reason must be 1-%d characters at stage correct", MaxCorrectionReason)
		}
	} else if r.Reason != "" {
		return fmt.Errorf("movement.reason is only for stage correct")
	}
	if r.Close != "" {
		if !r.Close.Terminal() {
			return fmt.Errorf("movement.close must be one of completed|failed|cancelled")
		}
		if r.Stage == StageCorrect {
			return fmt.Errorf("movement.close cannot go with stage correct: the movement is already closed")
		}
	}
	return nil
}

// Admit judges a write at stage against the movement's status (ADR-019 §2) and
// returns the status the movement is left in. A terminal movement admits
// nothing but stage correct, and that only while it holds a transit residual;
// correct is refused on a movement still going (it books with complete or
// fail). An ordered stage is admitted while the movement has not passed it
// (skipping stages is allowed, repeating one is too), and moves the status to
// it; complete and fail leave the status as it is.
func (m Movement) Admit(stage MovementStage) (MovementStatus, error) {
	if stage == StageCorrect {
		switch {
		case !m.Status.Terminal():
			return m.Status, fmt.Errorf("%w: movement %s is %s; stage correct is for a closed movement with a transit residual", ErrMovementStageInvalid, m.ID, m.Status)
		case len(m.TransitResidual) == 0:
			return m.Status, fmt.Errorf("%w: movement %s is %s with no transit residual, there is nothing to correct", ErrMovementClosed, m.ID, m.Status)
		}
		return m.Status, nil
	}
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

// CloseTo judges a close with outcome (ADR-019 §2, §7). Closing again with the
// outcome the movement already has is a replay (true); another outcome on a
// terminal movement is ErrMovementClosed. completed needs the movement to have
// reached captured. outcome must be terminal; the caller validated it.
func (m Movement) CloseTo(outcome MovementStatus) (bool, error) {
	if m.Status.Terminal() {
		if m.Status == outcome {
			return true, nil
		}
		return false, fmt.Errorf("%w: movement %s is already %s", ErrMovementClosed, m.ID, m.Status)
	}
	if outcome == MovementCompleted && m.Status.rank() < MovementCaptured.rank() {
		return false, fmt.Errorf("%w: movement %s is %s; completed needs it captured", ErrMovementStageInvalid, m.ID, m.Status)
	}
	return false, nil
}

// MaxMovementReference bounds Movement.Reference, as the table does.
const MaxMovementReference = 255

var movementTypeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidMovementType reports whether t is a usable movement type: lower case,
// digits and . _ -, starting with a letter or digit, at most 64 characters. The
// same shape as a posting rule's event type.
func ValidMovementType(t string) bool { return movementTypeRe.MatchString(t) }
