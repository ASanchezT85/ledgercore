// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

var periodBase = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

func period(status PeriodStatus, fromDays, toDays int) *AccountingPeriod {
	return &AccountingPeriod{
		ID: uuid.New(), Name: "p", Status: status,
		StartsAt: periodBase.AddDate(0, 0, fromDays), EndsAt: periodBase.AddDate(0, 0, toDays),
	}
}

func TestCheckPeriod(t *testing.T) {
	open := period(PeriodOpen, 0, 30)
	soft := period(PeriodSoftClosed, -30, 0)
	hard := period(PeriodHardClosed, -60, -30)
	inOpen, inSoft, inHard := periodBase.AddDate(0, 0, 5), periodBase.AddDate(0, 0, -5), periodBase.AddDate(0, 0, -35)

	cases := []struct {
		name    string
		period  *AccountingPeriod
		adjusts *AccountingPeriod
		at      time.Time
		wantErr error
	}{
		{"no period governs the date", nil, nil, inOpen, nil},
		{"open period", open, nil, inOpen, nil},
		{"hard_closed rejects a regular entry", hard, nil, inHard, ErrPeriodClosed},
		{"hard_closed rejects even its own adjustment", hard, hard, inHard, ErrPeriodClosed},
		{"soft_closed rejects a regular entry", soft, nil, inSoft, ErrPeriodClosed},
		{"soft_closed accepts an adjustment of itself", soft, soft, inSoft, nil},
		{"soft_closed rejects an adjustment of another period", soft, hard, inSoft, ErrPeriodClosed},
		{"open period takes an adjustment of a hard_closed one", open, hard, inOpen, nil},
		{"open period takes an adjustment of a soft_closed one", open, soft, inOpen, nil},
		{"an adjustment must reference a closed period", open, open, inOpen, ErrInvalidAdjustment},
		{"an adjustment cannot predate its period", hard, soft, inHard, ErrInvalidAdjustment},
		{"an adjustment outside every period", nil, hard, periodBase.AddDate(1, 0, 0), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := CheckPeriod(c.period, c.adjusts, c.at); !errors.Is(err, c.wantErr) || (err == nil) != (c.wantErr == nil) {
				t.Fatalf("CheckPeriod = %v, want %v", err, c.wantErr)
			}
		})
	}
}

func TestPeriodTransition(t *testing.T) {
	now := periodBase.Add(time.Hour)
	cases := []struct {
		from, to    PeriodStatus
		wantChanged bool
		wantErr     error
	}{
		{PeriodOpen, PeriodSoftClosed, true, nil},
		{PeriodOpen, PeriodHardClosed, true, nil},
		{PeriodSoftClosed, PeriodHardClosed, true, nil},
		{PeriodOpen, PeriodOpen, false, nil},
		{PeriodHardClosed, PeriodHardClosed, false, nil},
		{PeriodSoftClosed, PeriodOpen, false, ErrPeriodBackward},
		{PeriodHardClosed, PeriodOpen, false, ErrPeriodBackward},
		{PeriodHardClosed, PeriodSoftClosed, false, ErrPeriodBackward},
	}
	for _, c := range cases {
		p := *period(c.from, 0, 30)
		got, changed, err := p.Transition(c.to, now)
		if !errors.Is(err, c.wantErr) || (err == nil) != (c.wantErr == nil) || changed != c.wantChanged {
			t.Errorf("%s -> %s = (changed %v, %v), want (changed %v, %v)", c.from, c.to, changed, err, c.wantChanged, c.wantErr)
			continue
		}
		wantStatus := c.from
		if changed {
			wantStatus = c.to
		}
		if got.Status != wantStatus || (changed && !got.UpdatedAt.Equal(now)) {
			t.Errorf("%s -> %s left status %s, updated_at %v", c.from, c.to, got.Status, got.UpdatedAt)
		}
	}
}

func TestCheckNextPeriod(t *testing.T) {
	last := period(PeriodOpen, 0, 30)
	at := func(from, to int) AccountingPeriod { return *period(PeriodOpen, from, to) }
	cases := []struct {
		name    string
		last    *AccountingPeriod
		next    AccountingPeriod
		wantErr error
	}{
		{"first period starts anywhere", nil, at(-400, -370), nil},
		{"contiguous", last, at(30, 60), nil},
		{"overlap", last, at(29, 60), ErrPeriodNotContiguous},
		{"gap", last, at(31, 60), ErrPeriodNotContiguous},
		{"inside the last one", last, at(5, 10), ErrPeriodNotContiguous},
		{"empty range", nil, at(10, 10), ErrPeriodNotContiguous},
		{"inverted range", nil, at(10, 5), ErrPeriodNotContiguous},
	}
	for _, c := range cases {
		if err := CheckNextPeriod(c.last, c.next); !errors.Is(err, c.wantErr) || (err == nil) != (c.wantErr == nil) {
			t.Errorf("%s: CheckNextPeriod = %v, want %v", c.name, err, c.wantErr)
		}
	}
}

func TestPeriodChecklistCheckClose(t *testing.T) {
	pending := PeriodChecklist{PendingAdjustments: CloseItems{Count: 1}}
	cases := []struct {
		name string
		c    PeriodChecklist
		t    PeriodTransition
		want error
	}{
		{"soft close never blocks", pending, PeriodTransition{To: PeriodSoftClosed}, nil},
		{"hard close strands a request", pending, PeriodTransition{To: PeriodHardClosed}, ErrPeriodPendingAdjustments},
		{"forced hard close", pending, PeriodTransition{To: PeriodHardClosed, Force: true, Reason: "r"}, nil},
		{"hard close with nothing pending", PeriodChecklist{ActiveHolds: CloseItems{Count: 3}}, PeriodTransition{To: PeriodHardClosed}, nil},
	}
	for _, tc := range cases {
		if err := tc.c.CheckClose(tc.t); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if pending.Clear() || !(PeriodChecklist{}).Clear() {
		t.Error("Clear: a pending request is not clear; an empty checklist is")
	}
}
