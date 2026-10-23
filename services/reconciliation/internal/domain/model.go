// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package domain holds the pure reconciliation domain: entities, the CSV
// statement parser and the naive matcher. It has no I/O dependencies so every
// rule in this package is unit-testable without a database.
package domain

import (
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
)

// ErrNotFound is returned when a requested entity does not exist for the
// tenant. Adapters translate their storage-specific "no rows" errors to it.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when a write lost a race with another one (HTTP
// 409), e.g. two runs pairing the same statement row.
var ErrConflict = errors.New("conflict")

// SourceKind classifies an external reconciliation source.
type SourceKind string

// Valid source kinds.
const (
	SourceBank     SourceKind = "bank"
	SourcePSP      SourceKind = "psp"
	SourceProvider SourceKind = "provider"
	SourceManual   SourceKind = "manual"
)

// ValidSourceKind reports whether k is one of the known kinds.
func ValidSourceKind(k SourceKind) bool {
	switch k {
	case SourceBank, SourcePSP, SourceProvider, SourceManual:
		return true
	}
	return false
}

// ImportStatus is the lifecycle state of a statement import.
type ImportStatus string

// Import statuses.
const (
	ImportPending   ImportStatus = "pending"
	ImportProcessed ImportStatus = "processed"
	ImportFailed    ImportStatus = "failed"
)

// MatchStatus is the reconciliation state of an external transaction.
type MatchStatus string

// Match statuses.
const (
	MatchUnmatched MatchStatus = "unmatched"
	MatchMatched   MatchStatus = "matched"
	MatchDisputed  MatchStatus = "disputed"
)

// RunStatus is the lifecycle state of a reconciliation run.
type RunStatus string

// Run statuses.
const (
	RunPending   RunStatus = "pending"
	RunRunning   RunStatus = "running"
	RunCompleted RunStatus = "completed"
	RunFailed    RunStatus = "failed"
)

// DiscrepancyKind classifies a reconciliation discrepancy.
type DiscrepancyKind string

// Discrepancy kinds. KindDuplicate is reserved for the v2 matcher and is
// never produced by MatchNaive.
const (
	KindMissingInternal DiscrepancyKind = "missing_internal"
	KindMissingExternal DiscrepancyKind = "missing_external"
	KindAmountMismatch  DiscrepancyKind = "amount_mismatch"
	KindDuplicate       DiscrepancyKind = "duplicate"
	// KindBalanceMismatch: a custodian reports a balance the ledger does
	// not have (custody snapshot). Not produced by runs.
	KindBalanceMismatch DiscrepancyKind = "balance_mismatch"
	// KindSettlementMismatch: a settlement batch's payout or captures do not
	// add up.
	KindSettlementMismatch DiscrepancyKind = "settlement_mismatch"
	// KindProviderBackingBreak: the ledger reports customer funds that no
	// provider backs (ADR-020). Opened by ledger.provider_backing.broken.
	KindProviderBackingBreak DiscrepancyKind = "provider_backing_break"
	// KindMovementTransitResidual: a staged movement closed with transit left
	// (ADR-019 section 4). Opened by ledger.movement.closed, resolved by
	// ledger.movement.transit_cleared.
	KindMovementTransitResidual DiscrepancyKind = "movement_transit_residual"
	// KindMovementStale: a staged movement stayed open past its ledger's
	// stale_movement_after (ADR-019 section 8). Opened by
	// ledger.movement.stale, resolved by ledger.movement.closed.
	KindMovementStale DiscrepancyKind = "movement_stale"
	// KindIntercompanyBreak: the due accounts of a transfer between ledgers do
	// not eliminate for an asset (ADR-015). Opened and closed by
	// ledger.intercompany.checked.
	KindIntercompanyBreak DiscrepancyKind = "intercompany_break"
)

// DiscrepancyStatus is the triage state of a discrepancy.
type DiscrepancyStatus string

// Discrepancy statuses.
const (
	DiscrepancyOpen          DiscrepancyStatus = "open"
	DiscrepancyInvestigating DiscrepancyStatus = "investigating"
	DiscrepancyResolved      DiscrepancyStatus = "resolved"
)

// ValidDiscrepancyStatus reports whether s is one of the known statuses.
func ValidDiscrepancyStatus(s DiscrepancyStatus) bool {
	switch s {
	case DiscrepancyOpen, DiscrepancyInvestigating, DiscrepancyResolved:
		return true
	}
	return false
}

// Source is an external party whose statements are reconciled against the
// ledger mirror (a bank, a PSP, a payout provider or a manual upload).
type Source struct {
	ID        uuid.UUID
	TenantID  uuid.UUID
	Name      string
	Kind      SourceKind
	CreatedAt time.Time
}

// Import is one uploaded CSV statement.
type Import struct {
	ID        uuid.UUID
	TenantID  uuid.UUID
	SourceID  uuid.UUID
	Filename  string
	Status    ImportStatus
	RowCount  int
	Error     string
	CreatedAt time.Time
}

// ExternalTransaction is one row of an imported statement, normalized to
// integer minor units (never floats).
type ExternalTransaction struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	ImportID    uuid.UUID
	SourceID    uuid.UUID
	ExternalRef string
	Amount      int64 // minor units
	Asset       string
	// Direction is DEBIT/CREDIT when the statement declares it (optional CSV
	// column), or "" when it does not. An empty direction matches either side
	// (preserves v1 behavior); a declared direction must equal the mirror
	// entry's posting direction to match (LC-011).
	Direction      string
	OccurredAt     time.Time
	Raw            map[string]string // original CSV values, stored as JSONB
	MatchStatus    MatchStatus
	MatchedEntryID *uuid.UUID
}

// Posting directions shared by mirror entries and (optionally) external rows.
const (
	DirectionDebit  = "DEBIT"
	DirectionCredit = "CREDIT"
)

// MirrorEntry is a local copy of one ledger posting, fed exclusively by
// ledger.transaction.posted events (event-carried state transfer). This
// service never queries the ledger schema directly.
type MirrorEntry struct {
	ID            uuid.UUID
	TenantID      uuid.UUID
	TransactionID uuid.UUID
	AccountID     uuid.UUID
	Direction     string // DEBIT | CREDIT
	Amount        int64  // minor units
	Asset         string
	Reference     string // the transaction idempotency_key
	// Metadata is the transaction metadata (empty on rows mirrored before
	// recon 0005). Rules with group_by=metadata read it.
	Metadata map[string]string
	// ReversesID is the original transaction when this posting belongs to a
	// (partial) reversal; nil on rows mirrored before recon 0013.
	ReversesID *uuid.UUID
	PostedAt   time.Time
}

// Run is one execution of the matcher for a source.
type Run struct {
	ID       uuid.UUID
	TenantID uuid.UUID
	SourceID uuid.UUID
	Status   RunStatus
	// RuleID and RuleVersion name the match rule the run used; nil/0 is
	// the built-in DefaultRule.
	RuleID      *uuid.UUID
	RuleVersion int
	// MatchedCount and UnmatchedCount count statement rows.
	MatchedCount   int
	UnmatchedCount int
	StartedAt      time.Time
	FinishedAt     *time.Time
}

// Severity ranks a discrepancy for triage. It sets the SLA (see SLA).
type Severity string

// Severities, lowest first.
const (
	SeverityLow      Severity = "low"
	SeverityMedium   Severity = "medium"
	SeverityHigh     Severity = "high"
	SeverityCritical Severity = "critical"
)

// ValidSeverity reports whether s is one of the known severities.
func ValidSeverity(s Severity) bool {
	switch s {
	case SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical:
		return true
	}
	return false
}

// SLA is the time a discrepancy of severity s may stay unresolved, counted
// from its creation. Migration 0004 backfills due_at with the same table.
// ponytail: one fixed table for every tenant; a per-tenant policy table when a
// tenant needs different targets.
func SLA(s Severity) time.Duration {
	switch s {
	case SeverityCritical:
		return 4 * time.Hour
	case SeverityHigh:
		return 24 * time.Hour
	case SeverityLow:
		return 7 * 24 * time.Hour
	default:
		return 72 * time.Hour
	}
}

// DefaultSeverity is the severity a new discrepancy gets. A custodian
// holding a different balance than the ledger is critical; money that
// disagrees, or a statement line that could be counted twice, is high; a
// missing counterpart is medium (it is often only a timing difference).
func DefaultSeverity(k DiscrepancyKind) Severity {
	switch k {
	case KindBalanceMismatch, KindProviderBackingBreak, KindIntercompanyBreak:
		return SeverityCritical
	case KindAmountMismatch, KindDuplicate, KindSettlementMismatch, KindMovementTransitResidual:
		return SeverityHigh
	default:
		return SeverityMedium
	}
}

// ownerPattern accepts a handle (user id, team slug, api_key:<id>), never an
// email or a name: the owner is copied into the audit trail, which holds no
// PII. The same pattern is a CHECK on recon.discrepancies.owner.
var ownerPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// ValidOwner reports whether owner is an acceptable assignee handle.
func ValidOwner(owner string) bool { return ownerPattern.MatchString(owner) }

// Discrepancy is a mismatch found by a run, kept for triage. It is the
// reconciliation exception: it has an owner, a severity, an SLA deadline
// (DueAt) and an age.
type Discrepancy struct {
	ID       uuid.UUID
	TenantID uuid.UUID
	SourceID uuid.UUID
	// RunID is nil for discrepancies no run produced (custody snapshots,
	// settlement batches evaluated on creation).
	RunID     *uuid.UUID
	Kind      DiscrepancyKind
	Details   map[string]any
	Status    DiscrepancyStatus
	Severity  Severity
	Owner     string // "" = unassigned
	DueAt     time.Time
	CreatedAt time.Time
	// ResolvedAt is set exactly while Status is resolved; reopening clears it.
	ResolvedAt *time.Time
}

// SetSeverity changes the severity and moves the SLA deadline with it. The
// deadline always counts from creation, so raising the severity of an old
// exception can make it overdue at once.
func (d *Discrepancy) SetSeverity(s Severity) {
	d.Severity = s
	d.DueAt = d.CreatedAt.Add(SLA(s))
}

// SetStatus changes the triage status and keeps ResolvedAt in step with it.
func (d *Discrepancy) SetStatus(s DiscrepancyStatus, now time.Time) {
	if s == DiscrepancyResolved && d.Status != DiscrepancyResolved {
		d.ResolvedAt = &now
	}
	if s != DiscrepancyResolved {
		d.ResolvedAt = nil
	}
	d.Status = s
}

// AutoResolve closes the exception because its cause was corrected (6.24):
// resolved, flagged details.auto_resolved and linked, in details.resolved_by,
// to what resolved it (a run and match, a snapshot, an event).
func (d *Discrepancy) AutoResolve(now time.Time, by map[string]any, note string) {
	d.SetStatus(DiscrepancyResolved, now)
	if d.Details == nil {
		d.Details = map[string]any{}
	}
	d.Details["auto_resolved"] = true
	d.Details["resolved_by"] = by
	d.Details["resolution_note"] = note
}

// end is when the exception's clock stops: its resolution, or now.
func (d Discrepancy) end(now time.Time) time.Time {
	if d.ResolvedAt != nil {
		return *d.ResolvedAt
	}
	return now
}

// Age is how long the exception has been (or was) open.
func (d Discrepancy) Age(now time.Time) time.Duration { return d.end(now).Sub(d.CreatedAt) }

// SLABreached reports whether the exception missed its SLA: still unresolved
// past DueAt, or resolved after it.
func (d Discrepancy) SLABreached(now time.Time) bool { return d.end(now).After(d.DueAt) }

// DiscrepancyFilter narrows a discrepancy listing. Zero fields do not filter.
type DiscrepancyFilter struct {
	Status   DiscrepancyStatus
	Severity Severity
	Owner    string
	// Overdue keeps only unresolved exceptions already past their DueAt.
	Overdue bool
}

// SourceSummary is one row of the reconciliation report read model.
// SourceCloseItems is what a source still has open at a period end (6.19):
// statement rows not matched yet and settlement batches still waiting for
// their payout, each with the date of the oldest one.
type SourceCloseItems struct {
	SourceID          uuid.UUID
	SourceName        string
	UnmatchedRows     int
	OldestUnmatchedAt *time.Time
	OpenBatches       int
	OldestOpenBatchAt *time.Time
}

type SourceSummary struct {
	SourceID          uuid.UUID
	SourceName        string
	Matched           int
	Unmatched         int
	Disputed          int
	OpenDiscrepancies int
	// OverdueDiscrepancies counts unresolved exceptions past their SLA.
	OverdueDiscrepancies int
}
