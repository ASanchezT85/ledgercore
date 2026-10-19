// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

// Package app orchestrates the reconciliation use cases over the storage
// port. All persistence for a use case happens inside one tenant-scoped
// transaction (Store.Within), so runs, imports and their side effects
// (discrepancies, outbox events) commit or roll back atomically.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// ErrValidation marks client errors (HTTP 400). Wrap it with %w.
var ErrValidation = errors.New("validation failed")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrValidation, fmt.Sprintf(format, args...))
}

// TxStore is the storage port scoped to one open tenant transaction.
type TxStore interface {
	InsertSource(ctx context.Context, s domain.Source) error
	ListSources(ctx context.Context, limit int, cursor httpx.Cursor) ([]domain.Source, error)
	GetSource(ctx context.Context, id uuid.UUID) (domain.Source, error)

	InsertImport(ctx context.Context, imp domain.Import) error
	InsertExternalTransactions(ctx context.Context, txs []domain.ExternalTransaction) error

	ListUnmatchedExternals(ctx context.Context, sourceID uuid.UUID) ([]domain.ExternalTransaction, error)
	// ListMirrorEntries returns free entries (not in a match), optionally
	// only those on one account.
	ListMirrorEntries(ctx context.Context, accountID *uuid.UUID) ([]domain.MirrorEntry, error)
	// InsertMatch fails with domain.ErrConflict when a row or entry of the
	// match was paired meanwhile.
	InsertMatch(ctx context.Context, m domain.MatchRecord) error
	MarkExternalDisputed(ctx context.Context, externalID uuid.UUID) error

	// InsertMatchRule stores the source's next rule version and returns it.
	InsertMatchRule(ctx context.Context, r domain.MatchRule) (domain.MatchRule, error)
	ListMatchRules(ctx context.Context, sourceID uuid.UUID) ([]domain.MatchRule, error)
	// GetMatchRule returns a version, or the latest when version is 0.
	GetMatchRule(ctx context.Context, sourceID uuid.UUID, version int) (domain.MatchRule, error)

	InsertRun(ctx context.Context, run domain.Run) error
	UpdateRun(ctx context.Context, run domain.Run) error
	GetRun(ctx context.Context, id uuid.UUID) (domain.Run, error)

	InsertDiscrepancy(ctx context.Context, d domain.Discrepancy) error
	ListDiscrepancies(ctx context.Context, f domain.DiscrepancyFilter, limit int, cursor httpx.Cursor) ([]domain.Discrepancy, error)
	// GetDiscrepancy locks the row (FOR UPDATE) until the transaction ends.
	GetDiscrepancy(ctx context.Context, id uuid.UUID) (domain.Discrepancy, error)
	UpdateDiscrepancy(ctx context.Context, d domain.Discrepancy) error

	SourceSummaries(ctx context.Context) ([]domain.SourceSummary, error)

	InsertOutboxEnvelope(ctx context.Context, env events.Envelope) error

	// RecordAudit appends a privileged action to audit_log in this
	// transaction.
	RecordAudit(ctx context.Context, e audit.Event) error
}

// Store is the storage port. Within opens a tenant-scoped transaction
// (SET LOCAL app.tenant_id, so RLS applies) and runs fn inside it.
type Store interface {
	Within(ctx context.Context, tenantID uuid.UUID, fn func(TxStore) error) error
}

// Service implements the reconciliation use cases.
type Service struct {
	store Store
	log   *slog.Logger
}

// NewService builds a Service. logger must not be nil.
func NewService(store Store, logger *slog.Logger) *Service {
	return &Service{store: store, log: logger}
}

// CreateSource registers an external source for the tenant.
func (s *Service) CreateSource(ctx context.Context, tenantID uuid.UUID, name string, kind domain.SourceKind) (domain.Source, error) {
	if name == "" || len(name) > 255 {
		return domain.Source{}, invalid("name is required and must be at most 255 characters")
	}
	if !domain.ValidSourceKind(kind) {
		return domain.Source{}, invalid("kind must be one of bank, psp, provider, manual")
	}
	src := domain.Source{
		ID:        newID(),
		TenantID:  tenantID,
		Name:      name,
		Kind:      kind,
		CreatedAt: time.Now().UTC(),
	}
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		return tx.InsertSource(ctx, src)
	})
	if err != nil {
		return domain.Source{}, err
	}
	return src, nil
}

// ListSources returns a keyset page of the tenant's sources, newest first.
func (s *Service) ListSources(ctx context.Context, tenantID uuid.UUID, limit int, cursor httpx.Cursor) ([]domain.Source, error) {
	var out []domain.Source
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		var err error
		out, err = tx.ListSources(ctx, limit, cursor)
		return err
	})
	return out, err
}

// ImportStatement parses a CSV statement and stores it. Row errors mark the
// import failed with the row-level detail and store no transactions; the
// import record itself is always created so failures are visible.
func (s *Service) ImportStatement(ctx context.Context, tenantID, sourceID uuid.UUID, filename string, csvBody io.Reader) (domain.Import, error) {
	if sourceID == uuid.Nil {
		return domain.Import{}, invalid("source_id is required")
	}
	if filename == "" {
		filename = "statement.csv"
	}

	rows, parseErr := domain.ParseStatementCSV(csvBody, domain.DefaultAssetExponent)

	imp := domain.Import{
		ID:        newID(),
		TenantID:  tenantID,
		SourceID:  sourceID,
		Filename:  filename,
		CreatedAt: time.Now().UTC(),
	}

	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, sourceID); err != nil {
			return err
		}
		if parseErr != nil {
			imp.Status = domain.ImportFailed
			imp.Error = parseErr.Error()
			imp.RowCount = 0
			return tx.InsertImport(ctx, imp)
		}
		imp.Status = domain.ImportProcessed
		imp.RowCount = len(rows)
		if err := tx.InsertImport(ctx, imp); err != nil {
			return err
		}
		txs := make([]domain.ExternalTransaction, 0, len(rows))
		for _, row := range rows {
			txs = append(txs, domain.ExternalTransaction{
				ID:          newID(),
				TenantID:    tenantID,
				ImportID:    imp.ID,
				SourceID:    sourceID,
				ExternalRef: row.ExternalRef,
				Amount:      row.AmountUnits,
				Asset:       row.Asset,
				Direction:   row.Direction,
				OccurredAt:  row.OccurredAt,
				Raw:         row.Raw,
				MatchStatus: domain.MatchUnmatched,
			})
		}
		return tx.InsertExternalTransactions(ctx, txs)
	})
	if err != nil {
		return domain.Import{}, err
	}
	return imp, nil
}

// CreateMatchRule stores the next version of a source's match rule
// (ADR-010). Rules are immutable; a change is a new version.
func (s *Service) CreateMatchRule(ctx context.Context, tenantID uuid.UUID, r domain.MatchRule) (domain.MatchRule, error) {
	if err := r.Validate(); err != nil {
		return domain.MatchRule{}, invalid("%s", err.Error())
	}
	r.ID, r.TenantID, r.CreatedAt = newID(), tenantID, time.Now().UTC()
	var out domain.MatchRule
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, r.SourceID); err != nil {
			return err
		}
		var err error
		if out, err = tx.InsertMatchRule(ctx, r); err != nil {
			return err
		}
		return tx.RecordAudit(ctx, audit.Event{
			TenantID: tenantID, Action: "match_rule.create", ResourceType: "match_rule", ResourceID: out.ID.String(),
			After: map[string]any{
				"source_id": out.SourceID, "version": out.Version, "cardinality": out.Cardinality,
				"group_by": out.GroupBy, "metadata_key": out.MetadataKey, "account_id": out.AccountID,
				"amount_tolerance": out.AmountTolerance,
			},
		})
	})
	return out, err
}

// ListMatchRules returns every version of a source's rule, newest first.
func (s *Service) ListMatchRules(ctx context.Context, tenantID, sourceID uuid.UUID) ([]domain.MatchRule, error) {
	var out []domain.MatchRule
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, sourceID); err != nil {
			return err
		}
		var err error
		out, err = tx.ListMatchRules(ctx, sourceID)
		return err
	})
	return out, err
}

// StartRun executes the matcher for a source synchronously, inside one
// tenant transaction: matches, discrepancies, outbox events and run counters
// all commit together. ruleVersion 0 runs the source's latest rule, or the
// built-in DefaultRule when the source has none.
func (s *Service) StartRun(ctx context.Context, tenantID, sourceID uuid.UUID, ruleVersion int) (domain.Run, error) {
	if sourceID == uuid.Nil {
		return domain.Run{}, invalid("source_id is required")
	}
	if ruleVersion < 0 {
		return domain.Run{}, invalid("rule_version must be positive")
	}

	run := domain.Run{
		ID:        newID(),
		TenantID:  tenantID,
		SourceID:  sourceID,
		Status:    domain.RunRunning,
		StartedAt: time.Now().UTC(),
	}

	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, sourceID); err != nil {
			return err
		}
		rule, err := tx.GetMatchRule(ctx, sourceID, ruleVersion)
		switch {
		case errors.Is(err, domain.ErrNotFound) && ruleVersion == 0:
			rule = domain.DefaultRule()
		case errors.Is(err, domain.ErrNotFound):
			return invalid("source has no match rule version %d", ruleVersion)
		case err != nil:
			return err
		default:
			run.RuleID = &rule.ID
		}
		run.RuleVersion = rule.Version
		if err := tx.InsertRun(ctx, run); err != nil {
			return err
		}

		externals, err := tx.ListUnmatchedExternals(ctx, sourceID)
		if err != nil {
			return err
		}
		mirror, err := tx.ListMirrorEntries(ctx, rule.AccountID)
		if err != nil {
			return err
		}

		result := domain.Match(rule, externals, mirror)

		for _, g := range result.Matches {
			if err := tx.InsertMatch(ctx, domain.MatchRecord{
				ID: newID(), TenantID: tenantID, RunID: run.ID, RuleID: run.RuleID, RuleVersion: run.RuleVersion,
				Cardinality: rule.Cardinality, ExternalIDs: g.ExternalIDs, EntryIDs: g.EntryIDs, CreatedAt: time.Now().UTC(),
			}); err != nil {
				return err
			}
			run.MatchedCount += len(g.ExternalIDs)
		}
		for _, f := range result.Findings {
			rows := append([]domain.ExternalTransaction{f.External}, f.Others...)
			run.UnmatchedCount += len(rows)
			// amount_mismatch and duplicate rows are actively disputed so they
			// are not silently reconciled later.
			if f.Kind == domain.KindAmountMismatch || f.Kind == domain.KindDuplicate {
				for _, x := range rows {
					if err := tx.MarkExternalDisputed(ctx, x.ID); err != nil {
						return err
					}
				}
			}
			disc := discrepancyFromFinding(run, f)
			if err := tx.InsertDiscrepancy(ctx, disc); err != nil {
				return err
			}
			// Only emit an event for kinds the discrepancy contract defines.
			// KindDuplicate has no wire mapping yet (v2), so it is persisted
			// for triage but not published — never dropped, never an error.
			if _, ok := eventKind(f.Kind); !ok {
				continue
			}
			env, err := discrepancyEnvelope(run, disc, f)
			if err != nil {
				return err
			}
			if err := tx.InsertOutboxEnvelope(ctx, env); err != nil {
				return err
			}
		}

		now := time.Now().UTC()
		run.Status = domain.RunCompleted
		run.FinishedAt = &now
		return tx.UpdateRun(ctx, run)
	})
	if err != nil {
		return domain.Run{}, err
	}
	return run, nil
}

// GetRun returns one run of the tenant.
func (s *Service) GetRun(ctx context.Context, tenantID, id uuid.UUID) (domain.Run, error) {
	var out domain.Run
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		var err error
		out, err = tx.GetRun(ctx, id)
		return err
	})
	return out, err
}

// Report returns the per-source reconciliation summary.
func (s *Service) Report(ctx context.Context, tenantID uuid.UUID) ([]domain.SourceSummary, error) {
	var out []domain.SourceSummary
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		var err error
		out, err = tx.SourceSummaries(ctx)
		return err
	})
	return out, err
}

// ListDiscrepancies lists a keyset page of discrepancies, newest first,
// narrowed by the filter.
func (s *Service) ListDiscrepancies(ctx context.Context, tenantID uuid.UUID, f domain.DiscrepancyFilter, limit int, cursor httpx.Cursor) ([]domain.Discrepancy, error) {
	if f.Status != "" && !domain.ValidDiscrepancyStatus(f.Status) {
		return nil, invalid("status must be one of open, investigating, resolved")
	}
	if f.Severity != "" && !domain.ValidSeverity(f.Severity) {
		return nil, invalid("severity must be one of low, medium, high, critical")
	}
	if f.Owner != "" && !domain.ValidOwner(f.Owner) {
		return nil, invalid("owner must match ^[A-Za-z0-9._:-]{1,128}$")
	}
	var out []domain.Discrepancy
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		var err error
		out, err = tx.ListDiscrepancies(ctx, f, limit, cursor)
		return err
	})
	return out, err
}

// DiscrepancyPatch is a partial triage update; nil fields stay unchanged.
// An Owner of "" unassigns the exception.
type DiscrepancyPatch struct {
	Status         *domain.DiscrepancyStatus
	Severity       *domain.Severity
	Owner          *string
	ResolutionNote string
}

// UpdateDiscrepancy triages an exception: status (resolving stamps
// resolved_at, reopening clears it), severity (moves the SLA deadline), owner
// and an optional resolution note (kept inside the details JSONB).
func (s *Service) UpdateDiscrepancy(ctx context.Context, tenantID, id uuid.UUID, p DiscrepancyPatch) (domain.Discrepancy, error) {
	if p.Status == nil && p.Severity == nil && p.Owner == nil && p.ResolutionNote == "" {
		return domain.Discrepancy{}, invalid("nothing to update: set status, severity, owner or resolution_note")
	}
	if p.Status != nil && !domain.ValidDiscrepancyStatus(*p.Status) {
		return domain.Discrepancy{}, invalid("status must be one of open, investigating, resolved")
	}
	if p.Severity != nil && !domain.ValidSeverity(*p.Severity) {
		return domain.Discrepancy{}, invalid("severity must be one of low, medium, high, critical")
	}
	if p.Owner != nil && *p.Owner != "" && !domain.ValidOwner(*p.Owner) {
		return domain.Discrepancy{}, invalid("owner must be a handle matching ^[A-Za-z0-9._:-]{1,128}$ (no emails or names)")
	}
	var out domain.Discrepancy
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		d, err := tx.GetDiscrepancy(ctx, id)
		if err != nil {
			return err
		}
		before := triageState(d)
		if p.Status != nil {
			d.SetStatus(*p.Status, time.Now().UTC())
		}
		if p.Severity != nil {
			d.SetSeverity(*p.Severity)
		}
		if p.Owner != nil {
			d.Owner = *p.Owner
		}
		if p.ResolutionNote != "" {
			if d.Details == nil {
				d.Details = map[string]any{}
			}
			d.Details["resolution_note"] = p.ResolutionNote
		}
		if err := tx.UpdateDiscrepancy(ctx, d); err != nil {
			return err
		}
		// The note is free text (it may name people), so only its presence
		// is audited. The owner is a handle (ValidOwner), never PII.
		after := triageState(d)
		after["resolution_note_set"] = p.ResolutionNote != ""
		if err := tx.RecordAudit(ctx, audit.Event{
			TenantID: tenantID, Action: "discrepancy.update", ResourceType: "discrepancy", ResourceID: id.String(),
			Before: before, After: after,
		}); err != nil {
			return err
		}
		out = d
		return nil
	})
	if err != nil {
		return domain.Discrepancy{}, err
	}
	return out, nil
}

func triageState(d domain.Discrepancy) map[string]any {
	return map[string]any{"status": d.Status, "severity": d.Severity, "owner": d.Owner, "due_at": d.DueAt}
}

// ---- helpers ----------------------------------------------------------------

// newID returns a UUIDv7 (time-sortable). uuid.NewV7 only fails when the
// system clock/entropy source is broken; fall back to v4 in that case.
func newID() uuid.UUID {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.New()
	}
	return id
}

func discrepancyFromFinding(run domain.Run, f domain.Finding) domain.Discrepancy {
	details := map[string]any{
		"external_id":     f.External.ID.String(),
		"external_ref":    f.External.ExternalRef,
		"external_amount": strconv.FormatInt(f.External.Amount, 10),
		"asset":           f.External.Asset,
		"detail":          f.Detail,
		"rule_version":    run.RuleVersion,
	}
	if len(f.Others) > 0 {
		ids := []string{f.External.ID.String()}
		for _, x := range f.Others {
			ids = append(ids, x.ID.String())
		}
		details["group_external_ids"] = ids
	}
	if f.Entry != nil {
		details["entry_id"] = f.Entry.ID.String()
		details["entry_transaction_id"] = f.Entry.TransactionID.String()
		details["entry_amount"] = strconv.FormatInt(f.Entry.Amount, 10)
		details["entry_asset"] = f.Entry.Asset
	}
	d := domain.Discrepancy{
		ID:        newID(),
		TenantID:  run.TenantID,
		RunID:     run.ID,
		Kind:      f.Kind,
		Details:   details,
		Status:    domain.DiscrepancyOpen,
		CreatedAt: time.Now().UTC(),
	}
	d.SetSeverity(domain.DefaultSeverity(f.Kind))
	return d
}

// discrepancyDetectedPayload matches
// contracts/events/recon.discrepancy.detected.schema.json.
type discrepancyDetectedPayload struct {
	DiscrepancyID uuid.UUID  `json:"discrepancy_id"`
	RunID         uuid.UUID  `json:"run_id"`
	SourceID      uuid.UUID  `json:"source_id"`
	Kind          string     `json:"kind"`
	ExternalID    string     `json:"external_id,omitempty"`
	TransactionID *uuid.UUID `json:"transaction_id,omitempty"`
	Asset         string     `json:"asset"`
	Amount        string     `json:"amount"`
	Detail        string     `json:"detail,omitempty"`
	Severity      string     `json:"severity"`
	DueAt         time.Time  `json:"due_at"`
	DetectedAt    time.Time  `json:"detected_at"`
}

// eventKind maps DB discrepancy kinds to the wire kinds of the event
// contract. domain.KindDuplicate has no wire equivalent yet (v2).
func eventKind(k domain.DiscrepancyKind) (string, bool) {
	switch k {
	case domain.KindMissingInternal:
		return "missing_in_ledger", true
	case domain.KindMissingExternal:
		return "missing_in_source", true
	case domain.KindAmountMismatch:
		return "amount_mismatch", true
	default:
		return "", false
	}
}

func discrepancyEnvelope(run domain.Run, disc domain.Discrepancy, f domain.Finding) (events.Envelope, error) {
	kind, ok := eventKind(disc.Kind)
	if !ok {
		return events.Envelope{}, fmt.Errorf("discrepancy kind %q has no event mapping", disc.Kind)
	}
	payload := discrepancyDetectedPayload{
		DiscrepancyID: disc.ID,
		RunID:         run.ID,
		SourceID:      run.SourceID,
		Kind:          kind,
		ExternalID:    f.External.ExternalRef,
		Asset:         f.External.Asset,
		Amount:        strconv.FormatInt(f.External.Amount, 10),
		Detail:        f.Detail,
		Severity:      string(disc.Severity),
		DueAt:         disc.DueAt,
		DetectedAt:    disc.CreatedAt,
	}
	if f.Entry != nil {
		txID := f.Entry.TransactionID
		payload.TransactionID = &txID
	}
	return events.NewEnvelope(events.TopicDiscrepancyDetected, run.TenantID, payload)
}
