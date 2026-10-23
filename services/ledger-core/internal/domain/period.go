// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// PeriodStatus is the lifecycle state of an accounting period. It only moves
// forward: open -> soft_closed -> hard_closed (soft_closed may be skipped).
type PeriodStatus string

// Period lifecycle states, in order.
const (
	PeriodOpen       PeriodStatus = "open"
	PeriodSoftClosed PeriodStatus = "soft_closed"
	PeriodHardClosed PeriodStatus = "hard_closed"
)

var periodRank = map[PeriodStatus]int{PeriodOpen: 0, PeriodSoftClosed: 1, PeriodHardClosed: 2}

// Valid reports whether s is a known period status.
func (s PeriodStatus) Valid() bool {
	_, ok := periodRank[s]
	return ok
}

// AccountingPeriod is a span [StartsAt, EndsAt) of a ledger's effective dates.
// The periods of a ledger are contiguous: each starts where the previous one
// ends, so they never overlap and leave no gaps.
type AccountingPeriod struct {
	ID        uuid.UUID    `json:"id"`
	TenantID  uuid.UUID    `json:"tenant_id"`
	LedgerID  uuid.UUID    `json:"ledger_id"`
	Name      string       `json:"name"`
	StartsAt  time.Time    `json:"starts_at"`
	EndsAt    time.Time    `json:"ends_at"`
	Status    PeriodStatus `json:"status"`
	CreatedAt time.Time    `json:"created_at"`
	UpdatedAt time.Time    `json:"updated_at"`
}

// Contains reports whether t falls in [StartsAt, EndsAt).
func (p AccountingPeriod) Contains(t time.Time) bool {
	return !t.Before(p.StartsAt) && t.Before(p.EndsAt)
}

// Period rule violations.
var (
	ErrPeriodClosed        = errors.New("domain: accounting period is closed")
	ErrPeriodBackward      = errors.New("domain: an accounting period only moves forward")
	ErrPeriodNotContiguous = errors.New("domain: accounting periods of a ledger must be contiguous")
	ErrInvalidAdjustment   = errors.New("domain: invalid adjustment reference")
	// ErrPeriodPendingAdjustments refuses a hard close that would strand
	// adjustment requests dated in the period (6.19).
	ErrPeriodPendingAdjustments = errors.New("domain: accounting period has pending adjustment requests")
)

// CheckNextPeriod validates a new period against the ledger's last one (nil
// when the ledger has none): a non-empty range that starts exactly where the
// last period ends.
func CheckNextPeriod(last *AccountingPeriod, p AccountingPeriod) error {
	if !p.StartsAt.Before(p.EndsAt) {
		return fmt.Errorf("%w: starts_at must be before ends_at", ErrPeriodNotContiguous)
	}
	if last != nil && !p.StartsAt.Equal(last.EndsAt) {
		return fmt.Errorf("%w: the next period must start at %s", ErrPeriodNotContiguous,
			last.EndsAt.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

// Transition returns the period moved to status to and whether anything
// changed. Moving to the current status is a no-op; moving back (including
// reopening a hard close) is refused.
func (p AccountingPeriod) Transition(to PeriodStatus, now time.Time) (AccountingPeriod, bool, error) {
	if to == p.Status {
		return p, false, nil
	}
	if periodRank[to] < periodRank[p.Status] {
		return p, false, fmt.Errorf("%w: period %s is %s and cannot become %s", ErrPeriodBackward, p.ID, p.Status, to)
	}
	next := p
	next.Status = to
	next.UpdatedAt = now
	return next, true, nil
}

// CheckPeriod decides whether an entry dated effectiveAt may be written.
// period is the period of the ledger containing effectiveAt (nil when none
// does: such dates are not governed). adjusts is the period the entry
// declares it adjusts (nil for a regular entry).
//
//   - open: anything goes.
//   - soft_closed: only an adjustment of that same period.
//   - hard_closed: nothing; a correction is an adjustment dated in an open
//     period that references the closed one.
//
// An adjustment must reference a closed period and cannot be dated before it.
// The database enforces the same rules (migration 0016).
func CheckPeriod(period, adjusts *AccountingPeriod, effectiveAt time.Time) error {
	if adjusts != nil {
		if adjusts.Status == PeriodOpen {
			return fmt.Errorf("%w: period %s is open; post a regular entry instead", ErrInvalidAdjustment, adjusts.ID)
		}
		if effectiveAt.Before(adjusts.StartsAt) {
			return fmt.Errorf("%w: an adjustment cannot be dated before the period %s it adjusts", ErrInvalidAdjustment, adjusts.ID)
		}
	}
	if period == nil {
		return nil
	}
	switch period.Status {
	case PeriodOpen:
		return nil
	case PeriodSoftClosed:
		if adjusts != nil && adjusts.ID == period.ID {
			return nil
		}
		return fmt.Errorf("%w: period %s (%s) is soft_closed; only adjustments of it may be dated in it",
			ErrPeriodClosed, period.ID, period.Name)
	}
	return fmt.Errorf("%w: period %s (%s) is hard_closed", ErrPeriodClosed, period.ID, period.Name)
}

// PeriodTransition is a requested status change. Force with a Reason lets a
// hard close strand the period's pending adjustment requests; the override is
// audited (6.19, ADR-029).
type PeriodTransition struct {
	To     PeriodStatus
	Force  bool
	Reason string
}

// CloseItemsSample bounds the ids a checklist line lists, oldest first.
const CloseItemsSample = 20

// CloseItems is one line of the close checklist: how many objects are still
// open, when the oldest one started and the ids of the oldest few.
type CloseItems struct {
	Count    int64
	OldestAt *time.Time
	IDs      []uuid.UUID
}

// SuspenseBalance is the balance a suspense account still holds at the end of
// a period, on its normal side, and since when: OldestAt is the effective date
// of the oldest entry the balance still contains, taking what leaves the
// account from the oldest entries first (FIFO). Nil when the balance sits on
// the wrong side.
type SuspenseBalance struct {
	AccountID uuid.UUID
	Path      string
	Asset     string
	Balance   int64
	OldestAt  *time.Time
}

// PeriodChecklist is what is still open when a period closes (6.19). Every
// line is informational except PendingAdjustments, which blocks a hard close
// (CheckClose). AsOf is the period end; GeneratedAt is when it was read.
type PeriodChecklist struct {
	PeriodID    uuid.UUID
	AsOf        time.Time
	GeneratedAt time.Time
	// OpenMovements are non-terminal movements opened before AsOf (transit
	// and in flight); ByStatus splits them.
	OpenMovements         CloseItems
	OpenMovementsByStatus map[string]int64
	// TransitResiduals are movements opened before AsOf that closed holding
	// transit and still do (ADR-019 §4). Their age runs from the close.
	TransitResiduals CloseItems
	// ActiveHolds were created before AsOf and are still active.
	ActiveHolds CloseItems
	// PendingAdjustments are pending or approved adjustment requests dated in
	// the period: a hard close leaves them unexecutable.
	PendingAdjustments CloseItems
	Suspense           []SuspenseBalance
	// Uncovered lists the assets whose customer funds were not covered at
	// AsOf (or now, while the period has not ended), as /coverage reports.
	Uncovered []CoverageRow
}

// Clear reports whether nothing is open.
func (c PeriodChecklist) Clear() bool {
	return c.OpenMovements.Count == 0 && c.TransitResiduals.Count == 0 && c.ActiveHolds.Count == 0 &&
		c.PendingAdjustments.Count == 0 && len(c.Suspense) == 0 && len(c.Uncovered) == 0
}

// CheckClose refuses a hard close that would strand pending adjustment
// requests dated in the period, unless it is forced. Nothing else blocks.
func (c PeriodChecklist) CheckClose(t PeriodTransition) error {
	if t.To == PeriodHardClosed && c.PendingAdjustments.Count > 0 && !t.Force {
		return fmt.Errorf("%w: %d request(s) dated in period %s would never execute; execute, reject or cancel them, or force the close with a reason",
			ErrPeriodPendingAdjustments, c.PendingAdjustments.Count, c.PeriodID)
	}
	return nil
}
