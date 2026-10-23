// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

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
	"strings"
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
	// EnsureSource returns the tenant's source with that name, creating it
	// (with the kind) when there is none.
	EnsureSource(ctx context.Context, s domain.Source) (domain.Source, error)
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

	MirrorBalance(ctx context.Context, accountID uuid.UUID, asset string, asOf time.Time) (int64, error)
	InsertCustodyBalance(ctx context.Context, c domain.CustodyBalance) error
	ListCustodyBalances(ctx context.Context, sourceID uuid.UUID, limit int, cursor httpx.Cursor) ([]domain.CustodyBalance, error)
	// InsertSettlementBatch fails with domain.ErrConflict on a repeated ref.
	InsertSettlementBatch(ctx context.Context, b domain.SettlementBatch) error
	ListSettlementBatches(ctx context.Context, sourceID uuid.UUID, status domain.BatchStatus, limit int, cursor httpx.Cursor) ([]domain.SettlementBatch, error)
	// OpenSettlementBatches locks the source's open batches.
	OpenSettlementBatches(ctx context.Context, sourceID uuid.UUID) ([]domain.SettlementBatch, error)
	UpdateSettlementBatch(ctx context.Context, b domain.SettlementBatch) error
	BatchCaptured(ctx context.Context, b domain.SettlementBatch) (int64, error)
	// BatchReversed sums the credit legs of linked reversals tagged with the batch.
	BatchReversed(ctx context.Context, b domain.SettlementBatch) (int64, error)
	ExternalsByRef(ctx context.Context, sourceID uuid.UUID, ref string) ([]domain.ExternalTransaction, error)

	// GetCallback locks the source's callback with that event id.
	GetCallback(ctx context.Context, sourceID uuid.UUID, eventID string) (domain.Callback, error)
	// InsertCallback fails with domain.ErrConflict when a concurrent
	// delivery of the same event won.
	InsertCallback(ctx context.Context, c domain.Callback) error
	MarkCallbackDuplicate(ctx context.Context, id uuid.UUID) (domain.Callback, error)
	ListCallbacks(ctx context.Context, sourceID uuid.UUID, status domain.CallbackStatus, limit int, cursor httpx.Cursor) ([]domain.Callback, error)
	// PutCallbackSecret seals and installs a source's signing secret,
	// keeping the old one until prevExpiresAt; true when it is the first.
	PutCallbackSecret(ctx context.Context, tenantID, sourceID uuid.UUID, secret string, now, prevExpiresAt time.Time) (bool, error)
	// GetCallbackSecrets returns the decrypted secrets, or ErrNotFound.
	GetCallbackSecrets(ctx context.Context, sourceID uuid.UUID) (domain.CallbackSecrets, error)

	// InsertMatchRule stores the source's next rule version and returns it.
	InsertMatchRule(ctx context.Context, r domain.MatchRule) (domain.MatchRule, error)
	ListMatchRules(ctx context.Context, sourceID uuid.UUID) ([]domain.MatchRule, error)
	// GetMatchRule returns a version, or the latest when version is 0.
	GetMatchRule(ctx context.Context, sourceID uuid.UUID, version int) (domain.MatchRule, error)

	InsertRun(ctx context.Context, run domain.Run) error
	UpdateRun(ctx context.Context, run domain.Run) error
	GetRun(ctx context.Context, id uuid.UUID) (domain.Run, error)

	InsertDiscrepancy(ctx context.Context, d domain.Discrepancy) error
	// HasOpenDiscrepancy reports whether an unresolved discrepancy of the kind
	// carries that details.key.
	HasOpenDiscrepancy(ctx context.Context, kind domain.DiscrepancyKind, key string) (bool, error)
	// FindDiscrepancyByKey locks and returns the latest discrepancy of the kind
	// with that details.key, in any status, or ErrNotFound.
	FindDiscrepancyByKey(ctx context.Context, kind domain.DiscrepancyKind, key string) (domain.Discrepancy, error)
	// UnresolvedForRows locks the source's unresolved missing_internal and
	// missing_external exceptions that name one of the statement rows
	// (details.external_id or group_external_ids) or mirror entries (entry_id).
	UnresolvedForRows(ctx context.Context, sourceID uuid.UUID, externalIDs, entryIDs []uuid.UUID) ([]domain.Discrepancy, error)
	// UnresolvedBalanceMismatches locks the source's unresolved balance_mismatch
	// exceptions on the account and asset with an as_of before the cut-off.
	UnresolvedBalanceMismatches(ctx context.Context, sourceID, accountID uuid.UUID, asset string, before time.Time) ([]domain.Discrepancy, error)
	// UnresolvedBackingBreaks locks the unresolved provider_backing_break
	// exceptions of a ledger.
	UnresolvedBackingBreaks(ctx context.Context, ledgerID uuid.UUID) ([]domain.Discrepancy, error)
	// UnresolvedIntercompanyBreaks locks the tenant's unresolved
	// intercompany_break exceptions.
	UnresolvedIntercompanyBreaks(ctx context.Context) ([]domain.Discrepancy, error)
	ListDiscrepancies(ctx context.Context, f domain.DiscrepancyFilter, limit int, cursor httpx.Cursor) ([]domain.Discrepancy, error)
	// GetDiscrepancy locks the row (FOR UPDATE) until the transaction ends.
	GetDiscrepancy(ctx context.Context, id uuid.UUID) (domain.Discrepancy, error)
	UpdateDiscrepancy(ctx context.Context, d domain.Discrepancy) error

	SourceSummaries(ctx context.Context) ([]domain.SourceSummary, error)
	// CloseItems lists, per source with anything open, the unmatched
	// statement rows dated before asOf and the open settlement batches
	// declared before it.
	CloseItems(ctx context.Context, asOf time.Time) ([]domain.SourceCloseItems, error)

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
			matchID := newID()
			if err := tx.InsertMatch(ctx, domain.MatchRecord{
				ID: matchID, TenantID: tenantID, RunID: run.ID, RuleID: run.RuleID, RuleVersion: run.RuleVersion,
				Cardinality: rule.Cardinality, ExternalIDs: g.ExternalIDs, EntryIDs: g.EntryIDs, CreatedAt: time.Now().UTC(),
			}); err != nil {
				return err
			}
			run.MatchedCount += len(g.ExternalIDs)
			// A row that an earlier run reported missing is now paired: its
			// exceptions are corrected (6.24).
			stale, err := tx.UnresolvedForRows(ctx, sourceID, g.ExternalIDs, g.EntryIDs)
			if err != nil {
				return err
			}
			for _, d := range stale {
				if err := autoResolve(ctx, tx, tenantID, d, map[string]any{"type": "match", "run_id": run.ID.String(), "match_id": matchID.String()},
					"matched by run "+run.ID.String()); err != nil {
					return err
				}
			}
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

		// Statement rows that just arrived may be the payout of an open
		// settlement batch.
		batches, err := tx.OpenSettlementBatches(ctx, sourceID)
		if err != nil {
			return err
		}
		for _, b := range batches {
			if _, err := evaluateBatch(ctx, tx, b, &run.ID); err != nil {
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

// RecordCustodyBalance stores a custodian's reported balance for a ledger
// account next to the mirror's balance at the same cut-off (ADR-011). A
// difference opens a critical balance_mismatch exception.
func (s *Service) RecordCustodyBalance(ctx context.Context, tenantID uuid.UUID, c domain.CustodyBalance) (domain.CustodyBalance, error) {
	switch {
	case c.AccountID == uuid.Nil:
		return domain.CustodyBalance{}, invalid("account_id is required")
	case c.Asset == "" || len(c.Asset) > 12:
		return domain.CustodyBalance{}, invalid("asset is required")
	case c.AsOf.IsZero():
		return domain.CustodyBalance{}, invalid("as_of is required")
	}
	now := time.Now().UTC()
	c.ID, c.TenantID, c.CreatedAt = newID(), tenantID, now
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, c.SourceID); err != nil {
			return err
		}
		var err error
		if c.Ledger, err = tx.MirrorBalance(ctx, c.AccountID, c.Asset, c.AsOf); err != nil {
			return err
		}
		if c.Difference() != 0 {
			d := newDiscrepancy(tenantID, c.SourceID, nil, domain.KindBalanceMismatch, map[string]any{
				"custody_balance_id": c.ID.String(),
				"account_id":         c.AccountID.String(),
				"asset":              c.Asset,
				"as_of":              c.AsOf,
				"reported":           strconv.FormatInt(c.Reported, 10),
				"ledger":             strconv.FormatInt(c.Ledger, 10),
				"detail": fmt.Sprintf("custodian reports %d %s on %s at %s, the ledger has %d",
					c.Reported, c.Asset, c.AccountID, c.AsOf.Format(time.RFC3339), c.Ledger),
			})
			if err := tx.InsertDiscrepancy(ctx, d); err != nil {
				return err
			}
			c.DiscrepancyID = &d.ID
		}
		if err := tx.InsertCustodyBalance(ctx, c); err != nil {
			return err
		}
		if c.Difference() != 0 {
			return nil
		}
		// A later snapshot that agrees closes the earlier breaks on the account
		// (6.24); the append-only snapshots stay as evidence.
		stale, err := tx.UnresolvedBalanceMismatches(ctx, c.SourceID, c.AccountID, c.Asset, c.AsOf)
		if err != nil {
			return err
		}
		for _, d := range stale {
			if err := autoResolve(ctx, tx, tenantID, d, map[string]any{"type": "custody_balance", "custody_balance_id": c.ID.String()},
				"a later custody snapshot agrees with the ledger"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return domain.CustodyBalance{}, err
	}
	return c, nil
}

// ListCustodyBalances pages a source's custody snapshots, newest first.
func (s *Service) ListCustodyBalances(ctx context.Context, tenantID, sourceID uuid.UUID, limit int, cursor httpx.Cursor) ([]domain.CustodyBalance, error) {
	var out []domain.CustodyBalance
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, sourceID); err != nil {
			return err
		}
		var err error
		out, err = tx.ListCustodyBalances(ctx, sourceID, limit, cursor)
		return err
	})
	return out, err
}

// CreateSettlementBatch registers a PSP settlement report and evaluates it
// at once (the payout may already be on an imported statement).
func (s *Service) CreateSettlementBatch(ctx context.Context, tenantID uuid.UUID, b domain.SettlementBatch) (domain.SettlementBatch, error) {
	if b.MetadataKey == "" {
		b.MetadataKey = domain.DefaultBatchMetadataKey
	}
	if err := b.Validate(); err != nil {
		return domain.SettlementBatch{}, invalid("%s", err.Error())
	}
	b.ID, b.TenantID, b.Status, b.CreatedAt = newID(), tenantID, domain.BatchOpen, time.Now().UTC()
	var out domain.SettlementBatch
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, b.SourceID); err != nil {
			return err
		}
		if err := tx.InsertSettlementBatch(ctx, b); err != nil {
			return err
		}
		var err error
		out, err = evaluateBatch(ctx, tx, b, nil)
		return err
	})
	return out, err
}

// ListSettlementBatches pages a source's batches, newest first.
func (s *Service) ListSettlementBatches(ctx context.Context, tenantID, sourceID uuid.UUID, status string, limit int, cursor httpx.Cursor) ([]domain.SettlementBatch, error) {
	st := domain.BatchStatus(status)
	if st != "" && !domain.ValidBatchStatus(st) {
		return nil, invalid("status must be one of open, settled, mismatched")
	}
	var out []domain.SettlementBatch
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, sourceID); err != nil {
			return err
		}
		var err error
		out, err = tx.ListSettlementBatches(ctx, sourceID, st, limit, cursor)
		return err
	})
	return out, err
}

// evaluateBatch re-checks an open batch against the ledger captures and the
// statement, stores the outcome and, on a mismatch, opens a
// settlement_mismatch exception. runID is the run that triggered it, if any.
func evaluateBatch(ctx context.Context, tx TxStore, b domain.SettlementBatch, runID *uuid.UUID) (domain.SettlementBatch, error) {
	captured, err := tx.BatchCaptured(ctx, b)
	if err != nil {
		return b, err
	}
	reversed, err := tx.BatchReversed(ctx, b)
	if err != nil {
		return b, err
	}
	payouts, err := tx.ExternalsByRef(ctx, b.SourceID, b.BatchRef)
	if err != nil {
		return b, err
	}
	status, payout, why := domain.EvaluateBatch(b, captured, reversed, payouts)
	now := time.Now().UTC()
	b.Status, b.Captured, b.Reversed, b.EvaluatedAt = status, &captured, &reversed, &now
	if payout != nil {
		b.PayoutExternalID = &payout.ID
	}
	if status == domain.BatchMismatched {
		d := newDiscrepancy(b.TenantID, b.SourceID, runID, domain.KindSettlementMismatch, map[string]any{
			"settlement_batch_id": b.ID.String(),
			"batch_ref":           b.BatchRef,
			"asset":               b.Asset,
			"gross":               strconv.FormatInt(b.Gross, 10),
			"fees":                strconv.FormatInt(b.Fees, 10),
			"chargebacks":         strconv.FormatInt(b.Chargebacks, 10),
			"refunds":             strconv.FormatInt(b.Refunds, 10),
			"captured":            strconv.FormatInt(captured, 10),
			"reversed":            strconv.FormatInt(reversed, 10),
			"detail":              why,
		})
		if err := tx.InsertDiscrepancy(ctx, d); err != nil {
			return b, err
		}
		b.DiscrepancyID = &d.ID
	}
	return b, tx.UpdateSettlementBatch(ctx, b)
}

// BackingSourceName is the system source that owns the exceptions raised by the
// ledger itself (no bank statement is involved), one per tenant.
const BackingSourceName = "ledger:provider-backing"

// ProviderBackingBreak is one ledger.provider_backing.broken event.
type ProviderBackingBreak struct {
	LedgerID   uuid.UUID
	Kind       string
	Provider   string
	Asset      string
	Amount     string
	DetectedAt time.Time
}

// RecordProviderBackingBreak opens a critical provider_backing_break exception
// for a break the ledger reported (ADR-020 section 2). The ledger repeats the
// event on every check while the break lasts, so a break that already has an
// unresolved exception opens nothing; once that one is resolved and the break
// is still there, the next event opens a new one. Reports whether it opened one.
func (s *Service) RecordProviderBackingBreak(ctx context.Context, tenantID uuid.UUID, b ProviderBackingBreak) (bool, error) {
	if b.LedgerID == uuid.Nil || b.Kind == "" || b.Asset == "" {
		return false, invalid("ledger_id, kind and asset are required")
	}
	key := backingKey(b.LedgerID, b)
	opened := false
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		open, err := tx.HasOpenDiscrepancy(ctx, domain.KindProviderBackingBreak, key)
		if err != nil || open {
			return err
		}
		src, err := tx.EnsureSource(ctx, domain.Source{ID: newID(), TenantID: tenantID, Name: BackingSourceName,
			Kind: domain.SourceManual, CreatedAt: time.Now().UTC()})
		if err != nil {
			return err
		}
		detail := fmt.Sprintf("customer funds are not backed (%s) in %s on ledger %s: %s missing", b.Kind, b.Asset, b.LedgerID, b.Amount)
		if b.Provider != "" {
			detail = fmt.Sprintf("customer funds are not backed (%s) at provider %s in %s on ledger %s: %s missing", b.Kind, b.Provider, b.Asset, b.LedgerID, b.Amount)
		}
		d := newDiscrepancy(tenantID, src.ID, nil, domain.KindProviderBackingBreak, map[string]any{
			"key": key, "ledger_id": b.LedgerID.String(), "break_kind": b.Kind, "provider": b.Provider,
			"asset": b.Asset, "amount": b.Amount, "detected_at": b.DetectedAt, "detail": detail,
		})
		opened = true
		return tx.InsertDiscrepancy(ctx, d)
	})
	return opened && err == nil, err
}

// MovementsSourceName is the system source that owns the exceptions the ledger
// raises about staged movements (ADR-019), one per tenant.
const MovementsSourceName = "ledger:movements"

// MoneyAmount is one {asset, amount} of an event, amount in minor units.
type MoneyAmount struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

// MovementClosed is one ledger.movement.closed event.
type MovementClosed struct {
	MovementID      uuid.UUID
	LedgerID        uuid.UUID
	Type            string
	Reference       string
	Outcome         string
	TransitResidual []MoneyAmount
	ClosedAt        time.Time
	// StaleAt is set when the ledger reported the movement stale before it
	// closed (ADR-019 section 8).
	StaleAt *time.Time
}

// MovementStale is one ledger.movement.stale event.
type MovementStale struct {
	MovementID        uuid.UUID
	LedgerID          uuid.UUID
	Type              string
	Reference         string
	Status            string
	OpenedAt          time.Time
	StaleAfterSeconds int64
	StaleAt           time.Time
}

// MovementTransitCleared is one ledger.movement.transit_cleared event.
type MovementTransitCleared struct {
	MovementID    uuid.UUID
	LedgerID      uuid.UUID
	TransactionID uuid.UUID
	ClearedAt     time.Time
}

// RecordMovementClosed opens a movement_transit_residual exception when a
// movement closed with transit left (ADR-019 section 4, I-14). A close without
// residual opens nothing. A movement has at most one residual, so it has at most
// one exception: a redelivery, or a close that arrives after its
// transit_cleared, opens nothing. Reports whether it opened one.
func (s *Service) RecordMovementClosed(ctx context.Context, tenantID uuid.UUID, m MovementClosed) (bool, error) {
	if m.MovementID == uuid.Nil || m.LedgerID == uuid.Nil {
		return false, invalid("movement_id and ledger_id are required")
	}
	if m.StaleAt != nil {
		if err := s.resolveMovementStale(ctx, tenantID, m); err != nil {
			return false, err
		}
	}
	if len(m.TransitResidual) == 0 {
		return false, nil
	}
	opened := false
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		_, err := tx.FindDiscrepancyByKey(ctx, domain.KindMovementTransitResidual, m.MovementID.String())
		if !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		d, err := newMovementDiscrepancy(ctx, tx, tenantID, domain.KindMovementTransitResidual, m.MovementID, m.LedgerID)
		if err != nil {
			return err
		}
		parts := make([]string, len(m.TransitResidual))
		for i, r := range m.TransitResidual {
			parts[i] = r.Amount + " " + r.Asset
		}
		d.Details["movement_type"] = m.Type
		d.Details["reference"] = m.Reference
		d.Details["outcome"] = m.Outcome
		d.Details["transit_residual"] = m.TransitResidual
		d.Details["closed_at"] = m.ClosedAt
		d.Details["detail"] = fmt.Sprintf("movement %s closed %s with transit left: %s", m.MovementID, m.Outcome, strings.Join(parts, ", "))
		opened = true
		return tx.InsertDiscrepancy(ctx, d)
	})
	return opened && err == nil, err
}

// RecordMovementTransitCleared resolves the movement's
// movement_transit_residual exception: a correction brought its transit back
// to zero. When the clear arrives before the close (a redelivery reorders
// them), it records the exception already resolved, so the late close opens
// nothing. Reports whether it resolved or recorded one.
func (s *Service) RecordMovementTransitCleared(ctx context.Context, tenantID uuid.UUID, c MovementTransitCleared) (bool, error) {
	if c.MovementID == uuid.Nil || c.LedgerID == uuid.Nil {
		return false, invalid("movement_id and ledger_id are required")
	}
	changed := false
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		now := time.Now().UTC()
		d, err := tx.FindDiscrepancyByKey(ctx, domain.KindMovementTransitResidual, c.MovementID.String())
		switch {
		case errors.Is(err, domain.ErrNotFound):
			if d, err = newMovementDiscrepancy(ctx, tx, tenantID, domain.KindMovementTransitResidual, c.MovementID, c.LedgerID); err != nil {
				return err
			}
			d.Details["detail"] = fmt.Sprintf("movement %s: transit cleared before its close was seen", c.MovementID)
			d.Details["cleared_by"] = c.TransactionID.String()
			d.Details["cleared_at"] = c.ClearedAt
			d.SetStatus(domain.DiscrepancyResolved, now)
			changed = true
			return tx.InsertDiscrepancy(ctx, d)
		case err != nil:
			return err
		case d.Status == domain.DiscrepancyResolved:
			return nil
		}
		d.Details["cleared_by"] = c.TransactionID.String()
		d.Details["cleared_at"] = c.ClearedAt
		changed = true
		return autoResolve(ctx, tx, tenantID, d, map[string]any{"type": "transaction", "transaction_id": c.TransactionID.String()},
			"transit cleared by transaction "+c.TransactionID.String())
	})
	return changed && err == nil, err
}

// RecordMovementStale opens a movement_stale exception: the movement is still
// open past its ledger's stale_movement_after (ADR-019 section 8). The ledger
// reports a movement once, so a movement has at most one: a redelivery, or a
// stale event that arrives after the close already recorded it, opens
// nothing. Reports whether it opened one.
func (s *Service) RecordMovementStale(ctx context.Context, tenantID uuid.UUID, m MovementStale) (bool, error) {
	if m.MovementID == uuid.Nil || m.LedgerID == uuid.Nil {
		return false, invalid("movement_id and ledger_id are required")
	}
	opened := false
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		_, err := tx.FindDiscrepancyByKey(ctx, domain.KindMovementStale, m.MovementID.String())
		if !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		d, err := newMovementDiscrepancy(ctx, tx, tenantID, domain.KindMovementStale, m.MovementID, m.LedgerID)
		if err != nil {
			return err
		}
		after := time.Duration(m.StaleAfterSeconds) * time.Second
		d.Details["movement_type"] = m.Type
		d.Details["reference"] = m.Reference
		d.Details["movement_status"] = m.Status
		d.Details["opened_at"] = m.OpenedAt
		d.Details["stale_after_seconds"] = m.StaleAfterSeconds
		d.Details["stale_at"] = m.StaleAt
		d.Details["detail"] = fmt.Sprintf("movement %s still %s after %s (opened %s)",
			m.MovementID, m.Status, after, m.OpenedAt.UTC().Format(time.RFC3339))
		opened = true
		return tx.InsertDiscrepancy(ctx, d)
	})
	return opened && err == nil, err
}

// resolveMovementStale resolves the movement_stale exception of a movement
// that closed (audited as discrepancy.update, actor system). When the close
// arrives before the stale event (a redelivery reorders them), it records the
// exception already resolved, so the late stale event opens nothing.
func (s *Service) resolveMovementStale(ctx context.Context, tenantID uuid.UUID, m MovementClosed) error {
	return s.store.Within(ctx, tenantID, func(tx TxStore) error {
		now := time.Now().UTC()
		d, err := tx.FindDiscrepancyByKey(ctx, domain.KindMovementStale, m.MovementID.String())
		switch {
		case errors.Is(err, domain.ErrNotFound):
			if d, err = newMovementDiscrepancy(ctx, tx, tenantID, domain.KindMovementStale, m.MovementID, m.LedgerID); err != nil {
				return err
			}
			d.Details["detail"] = fmt.Sprintf("movement %s: closed %s before its stale report was seen", m.MovementID, m.Outcome)
			d.Details["stale_at"] = m.StaleAt
			d.Details["closed_at"] = m.ClosedAt
			d.SetStatus(domain.DiscrepancyResolved, now)
			return tx.InsertDiscrepancy(ctx, d)
		case err != nil:
			return err
		case d.Status == domain.DiscrepancyResolved:
			return nil
		}
		d.Details["closed_at"] = m.ClosedAt
		return autoResolve(ctx, tx, tenantID, d, map[string]any{"type": "movement_closed", "movement_id": m.MovementID.String()},
			"movement closed "+m.Outcome)
	})
}

// autoResolve closes an unresolved exception whose cause was corrected and
// audits it as discrepancy.update by the system (6.24). Idempotent: a resolved
// exception is left alone.
func autoResolve(ctx context.Context, tx TxStore, tenantID uuid.UUID, d domain.Discrepancy, by map[string]any, note string) error {
	if d.Status == domain.DiscrepancyResolved {
		return nil
	}
	before := triageState(d)
	d.AutoResolve(time.Now().UTC(), by, note)
	if err := tx.UpdateDiscrepancy(ctx, d); err != nil {
		return err
	}
	after := triageState(d)
	after["resolution_note_set"] = true
	after["auto_resolved"] = true
	return tx.RecordAudit(ctx, audit.Event{
		TenantID: tenantID, Action: "discrepancy.update", ResourceType: "discrepancy", ResourceID: d.ID.String(),
		Before: before, After: after,
	})
}

// ProviderBackingChecked is one ledger.provider_backing.checked event: a pass
// of the backing check over a ledger and the breaks it found.
type ProviderBackingChecked struct {
	LedgerID  uuid.UUID
	Breaks    []ProviderBackingBreak
	CheckedAt time.Time
}

// RecordProviderBackingChecked closes the ledger's unresolved
// provider_backing_break exceptions whose break the check no longer found
// (6.24). The ledger sends the event on every pass, with or without breaks, so
// a ledger that is down closes nothing. A broken event that overtakes it
// reopens the exception and the next pass closes it again. Reports how many it
// closed.
func (s *Service) RecordProviderBackingChecked(ctx context.Context, tenantID uuid.UUID, c ProviderBackingChecked) (int, error) {
	if c.LedgerID == uuid.Nil {
		return 0, invalid("ledger_id is required")
	}
	still := map[string]bool{}
	for _, b := range c.Breaks {
		still[backingKey(c.LedgerID, b)] = true
	}
	closed := 0
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		open, err := tx.UnresolvedBackingBreaks(ctx, c.LedgerID)
		if err != nil {
			return err
		}
		for _, d := range open {
			if key, _ := d.Details["key"].(string); still[key] {
				continue
			}
			if err := autoResolve(ctx, tx, tenantID, d, map[string]any{"type": "backing_check", "checked_at": c.CheckedAt},
				"the provider backing check no longer finds the break"); err != nil {
				return err
			}
			closed++
		}
		return nil
	})
	return closed, err
}

// IntercompanySourceName is the system source that owns the intercompany
// exceptions, one per tenant.
const IntercompanySourceName = "ledger:intercompany"

// IntercompanyBreak is one transfer whose due accounts do not eliminate for an
// asset; Amount is the net of both due accounts (debits minus credits).
type IntercompanyBreak struct {
	TransferID     uuid.UUID
	SourceLedgerID uuid.UUID
	TargetLedgerID uuid.UUID
	Asset          string
	Amount         string
}

// IntercompanyChecked is one ledger.intercompany.checked event: a pass of the
// intercompany check over a tenant and the breaks it found.
type IntercompanyChecked struct {
	Breaks    []IntercompanyBreak
	CheckedAt time.Time
}

// RecordIntercompanyChecked applies one pass of the intercompany check (ADR-015,
// roadmap 6.22), in one transaction: a break without an unresolved exception
// opens a critical intercompany_break on the tenant's system source (the
// check repeats a break while it lasts, so a known one opens nothing), and an
// unresolved exception whose break the check no longer lists closes as
// auto_resolved (I-15). The ledger sends the event on every pass, healthy or
// not, so a ledger that is down closes nothing. Returns how many it opened and
// closed.
func (s *Service) RecordIntercompanyChecked(ctx context.Context, tenantID uuid.UUID, c IntercompanyChecked) (opened, closed int, err error) {
	still := map[string]IntercompanyBreak{}
	for _, b := range c.Breaks {
		if b.TransferID == uuid.Nil || b.Asset == "" {
			return 0, 0, invalid("transfer_id and asset are required")
		}
		still[intercompanyKey(b)] = b
	}
	err = s.store.Within(ctx, tenantID, func(tx TxStore) error {
		open, err := tx.UnresolvedIntercompanyBreaks(ctx)
		if err != nil {
			return err
		}
		known := map[string]bool{}
		for _, d := range open {
			key, _ := d.Details["key"].(string)
			if _, ok := still[key]; ok {
				known[key] = true
				continue
			}
			if err := autoResolve(ctx, tx, tenantID, d, map[string]any{"type": "intercompany_check", "checked_at": c.CheckedAt},
				"the intercompany check no longer finds the break"); err != nil {
				return err
			}
			closed++
		}
		if len(known) == len(still) {
			return nil
		}
		src, err := tx.EnsureSource(ctx, domain.Source{ID: newID(), TenantID: tenantID, Name: IntercompanySourceName,
			Kind: domain.SourceManual, CreatedAt: time.Now().UTC()})
		if err != nil {
			return err
		}
		for _, b := range c.Breaks {
			key := intercompanyKey(b)
			if known[key] {
				continue
			}
			known[key] = true // a pass lists a break once; guard against a repeat within it
			detail := fmt.Sprintf("transfer %s does not eliminate in %s: its due accounts net %s (ledgers %s and %s)",
				b.TransferID, b.Asset, b.Amount, b.SourceLedgerID, b.TargetLedgerID)
			d := newDiscrepancy(tenantID, src.ID, nil, domain.KindIntercompanyBreak, map[string]any{
				"key": key, "transfer_id": b.TransferID.String(), "source_ledger_id": b.SourceLedgerID.String(),
				"target_ledger_id": b.TargetLedgerID.String(), "asset": b.Asset, "amount": b.Amount,
				"detected_at": c.CheckedAt, "detail": detail,
			})
			if err := tx.InsertDiscrepancy(ctx, d); err != nil {
				return err
			}
			opened++
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return opened, closed, nil
}

func intercompanyKey(b IntercompanyBreak) string {
	return b.TransferID.String() + "|" + b.Asset
}

func backingKey(ledgerID uuid.UUID, b ProviderBackingBreak) string {
	return strings.Join([]string{ledgerID.String(), b.Kind, b.Provider, b.Asset}, "|")
}

// newMovementDiscrepancy builds the open exception of the kind for a movement
// on the tenant's movements source.
func newMovementDiscrepancy(ctx context.Context, tx TxStore, tenantID uuid.UUID, kind domain.DiscrepancyKind, movementID, ledgerID uuid.UUID) (domain.Discrepancy, error) {
	src, err := tx.EnsureSource(ctx, domain.Source{ID: newID(), TenantID: tenantID, Name: MovementsSourceName,
		Kind: domain.SourceManual, CreatedAt: time.Now().UTC()})
	if err != nil {
		return domain.Discrepancy{}, err
	}
	return newDiscrepancy(tenantID, src.ID, nil, kind, map[string]any{
		"key": movementID.String(), "movement_id": movementID.String(), "ledger_id": ledgerID.String(),
	}), nil
}

// newDiscrepancy builds an open exception with the default severity of its
// kind.
func newDiscrepancy(tenantID, sourceID uuid.UUID, runID *uuid.UUID, kind domain.DiscrepancyKind, details map[string]any) domain.Discrepancy {
	d := domain.Discrepancy{
		ID: newID(), TenantID: tenantID, SourceID: sourceID, RunID: runID, Kind: kind,
		Details: details, Status: domain.DiscrepancyOpen, CreatedAt: time.Now().UTC(),
	}
	d.SetSeverity(domain.DefaultSeverity(kind))
	return d
}

// ReceiveCallback puts a provider callback in the source's inbox. The first
// delivery of an event is stored and, for a "transaction" event, becomes a
// statement row of the source (picked up by the next run). A redelivery with
// the same canonical payload returns the stored callback with duplicate=true;
// the same event id with a different payload is a conflict.
func (s *Service) ReceiveCallback(ctx context.Context, tenantID uuid.UUID, c domain.Callback) (domain.Callback, bool, error) {
	if err := domain.PrepareCallback(&c); err != nil {
		return domain.Callback{}, false, invalid("%s", err.Error())
	}
	var row *domain.StatementRow
	if c.EventType == domain.CallbackTypeTransaction {
		r, err := domain.CallbackRow(c)
		if err != nil {
			return domain.Callback{}, false, invalid("%s", err.Error())
		}
		row = &r
	}
	var out domain.Callback
	var duplicate bool
	receive := func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, c.SourceID); err != nil {
			return err
		}
		prev, err := tx.GetCallback(ctx, c.SourceID, c.EventID)
		switch {
		case err == nil && prev.PayloadHash != c.PayloadHash:
			return fmt.Errorf("%w: event_id %q was already received with a different payload", domain.ErrConflict, c.EventID)
		case err == nil:
			duplicate = true
			out, err = tx.MarkCallbackDuplicate(ctx, prev.ID)
			return err
		case !errors.Is(err, domain.ErrNotFound):
			return err
		}
		now := time.Now().UTC()
		c.ID, c.TenantID, c.ReceivedAt, c.Status = newID(), tenantID, now, domain.CallbackIgnored
		if row != nil {
			imp := domain.Import{ID: newID(), TenantID: tenantID, SourceID: c.SourceID,
				Filename: "callback:" + c.EventID, Status: domain.ImportProcessed, RowCount: 1, CreatedAt: now}
			if err := tx.InsertImport(ctx, imp); err != nil {
				return err
			}
			ext := domain.ExternalTransaction{ID: newID(), TenantID: tenantID, ImportID: imp.ID, SourceID: c.SourceID,
				ExternalRef: row.ExternalRef, Amount: row.AmountUnits, Asset: row.Asset, Direction: row.Direction,
				OccurredAt: row.OccurredAt, Raw: row.Raw, MatchStatus: domain.MatchUnmatched}
			if err := tx.InsertExternalTransactions(ctx, []domain.ExternalTransaction{ext}); err != nil {
				return err
			}
			c.Status, c.ExternalID = domain.CallbackProcessed, &ext.ID
		}
		out = c
		return tx.InsertCallback(ctx, c)
	}
	err := s.store.Within(ctx, tenantID, receive)
	if errors.Is(err, domain.ErrConflict) && !duplicate {
		// A concurrent first delivery won the insert (or the payload really
		// differs): run once more, which now sees the stored callback.
		err = s.store.Within(ctx, tenantID, receive)
	}
	if err != nil {
		return domain.Callback{}, false, err
	}
	return out, duplicate, nil
}

// RotateCallbackSecret gives the source a new callback signing secret and
// returns it; it is never stored or logged in plaintext (ADR-017). created
// is true the first time. On a rotation the old secret keeps verifying until
// previousExpiresAt.
func (s *Service) RotateCallbackSecret(ctx context.Context, tenantID, sourceID uuid.UUID) (secret string, created bool, previousExpiresAt *time.Time, err error) {
	if secret, err = domain.NewCallbackSecret(); err != nil {
		return "", false, nil, err
	}
	now := time.Now().UTC()
	grace := now.Add(domain.CallbackSecretGrace)
	err = s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, sourceID); err != nil {
			return err
		}
		var err error
		if created, err = tx.PutCallbackSecret(ctx, tenantID, sourceID, secret, now, grace); err != nil {
			return err
		}
		e := audit.Event{TenantID: tenantID, Action: "callback_secret.create", ResourceType: "source", ResourceID: sourceID.String()}
		if !created {
			e.Action, e.After = "callback_secret.rotate", map[string]any{"previous_expires_at": grace}
		}
		return tx.RecordAudit(ctx, e)
	})
	if err != nil {
		return "", false, nil, err
	}
	if !created {
		previousExpiresAt = &grace
	}
	return secret, created, previousExpiresAt, nil
}

// AuthenticateCallback checks a public callback's signature against the
// source's secrets, looked up under the URL's tenant (RLS decides what is
// visible). Every authentication failure is domain.ErrUnauthenticated.
func (s *Service) AuthenticateCallback(ctx context.Context, tenantID, sourceID uuid.UUID, ts, sig string, body []byte) error {
	if tenantID == uuid.Nil {
		return domain.ErrUnauthenticated
	}
	var sec domain.CallbackSecrets
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		var err error
		sec, err = tx.GetCallbackSecrets(ctx, sourceID)
		return err
	})
	if errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("%w: no callback secret", domain.ErrUnauthenticated)
	}
	if err != nil {
		return err
	}
	return domain.VerifyCallbackSignature(sec, ts, sig, body, time.Now())
}

// ListCallbacks pages a source's inbox, newest first.
func (s *Service) ListCallbacks(ctx context.Context, tenantID, sourceID uuid.UUID, status string, limit int, cursor httpx.Cursor) ([]domain.Callback, error) {
	st := domain.CallbackStatus(status)
	if st != "" && !domain.ValidCallbackStatus(st) {
		return nil, invalid("status must be processed or ignored")
	}
	var out []domain.Callback
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		if _, err := tx.GetSource(ctx, sourceID); err != nil {
			return err
		}
		var err error
		out, err = tx.ListCallbacks(ctx, sourceID, st, limit, cursor)
		return err
	})
	return out, err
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

// CloseChecklist is reconciliation's half of the period close checklist
// (6.19, ADR-029): what each source still has open at asOf, the end of the
// period being closed. Reconciliation knows no ledgers, so it is per tenant.
func (s *Service) CloseChecklist(ctx context.Context, tenantID uuid.UUID, asOf time.Time) ([]domain.SourceCloseItems, error) {
	if asOf.IsZero() {
		return nil, invalid("as_of is required")
	}
	var out []domain.SourceCloseItems
	err := s.store.Within(ctx, tenantID, func(tx TxStore) error {
		var err error
		out, err = tx.CloseItems(ctx, asOf)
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
	runID := run.ID
	d := domain.Discrepancy{
		ID:        newID(),
		TenantID:  run.TenantID,
		SourceID:  run.SourceID,
		RunID:     &runID,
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
