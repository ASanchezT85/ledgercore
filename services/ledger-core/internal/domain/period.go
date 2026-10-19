// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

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
