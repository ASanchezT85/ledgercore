// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// ProviderExposureReport is the provider-level view of a ledger (ADR-020 §2):
// what each provider holds, and where the customer funds are not backed. It
// needs no loss_allocation, so it always works.
type ProviderExposureReport struct {
	Ledger    domain.Ledger
	Providers []domain.ProviderExposure
	Breaks    []domain.BackingBreak
}

// ExposureMatrixReport is the provider × holder matrix under the ledger's
// loss_allocation.
type ExposureMatrixReport struct {
	Ledger domain.Ledger
	Rows   []domain.HolderExposure
}

// SetLossAllocation sets the ledger's loss-allocation rule (ADR-020 §6).
// Audited; setting the rule the ledger already has is a no-op.
func (s *Service) SetLossAllocation(ctx context.Context, tenantID, ledgerID uuid.UUID, rule domain.LossAllocation) (domain.Ledger, error) {
	if err := domain.CheckLossAllocation(rule); err != nil {
		return domain.Ledger{}, err
	}
	return s.store.SetLossAllocation(ctx, tenantID, ledgerID, rule)
}

// ProviderExposure reports, per provider and asset, the customer custody, the
// claims, the operator's own money and what is payable, plus the backing
// breaks. With asOf it is as it stood then, with the fund_class and liquidity
// in force then (like Coverage); the loss_allocation shown is today's.
func (s *Service) ProviderExposure(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (ProviderExposureReport, error) {
	led, accts, err := s.exposureData(ctx, tenantID, ledgerID, asOf)
	if err != nil {
		return ProviderExposureReport{}, err
	}
	prov := domain.ProviderExposures(accts)
	rep := ProviderExposureReport{
		Ledger: led, Providers: prov,
		Breaks: domain.BackingBreaks(prov, domain.CoverageOf(accts)),
	}
	if led.LossAllocation == domain.LossByProvider {
		rows, err := s.tracedMatrix(ctx, tenantID, ledgerID, asOf)
		if err != nil {
			return ProviderExposureReport{}, err
		}
		rep.Breaks = append(rep.Breaks, domain.TracedBreaks(rows, prov)...)
	}
	return rep, nil
}

// ExposureMatrix computes the provider × holder matrix on read. It is refused
// with ErrLossAllocationNotConfigured while the ledger has no rule (there is no
// default); by_provider is the fold over the ledger's movements
// (domain.TraceExposure).
func (s *Service) ExposureMatrix(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (ExposureMatrixReport, error) {
	led, accts, err := s.exposureData(ctx, tenantID, ledgerID, asOf)
	if err != nil {
		return ExposureMatrixReport{}, err
	}
	switch led.LossAllocation {
	case domain.LossProRataPool:
		return ExposureMatrixReport{Ledger: led, Rows: domain.PoolMatrix(accts, domain.ProviderExposures(accts))}, nil
	case domain.LossByProvider:
		rows, err := s.tracedMatrix(ctx, tenantID, ledgerID, asOf)
		if err != nil {
			return ExposureMatrixReport{}, err
		}
		return ExposureMatrixReport{Ledger: led, Rows: rows}, nil
	default:
		return ExposureMatrixReport{}, domain.ErrLossAllocationNotConfigured
	}
}

// BackingSweepBatch caps the ledgers one backing sweep checks.
// ponytail: one batch per tick, in id order; a tenant base past this needs a
// cursor (or the due-first ordering holds use).
const BackingSweepBatch = 1000

// SweepProviderBacking runs one pass of the backing check (ADR-020 section 2):
// for every ledger with provider accounts it computes the breaks and publishes
// them as ledger.provider_backing.broken, which reconciliation turns into an
// exception. A ledger that fails is logged and retried on the next pass.
// Every pass also publishes ledger.provider_backing.checked per ledger, with
// the breaks found, so reconciliation closes the exceptions of breaks that are
// gone (6.24).
// ponytail: a break is re-sent every pass while it lasts (reconciliation
// dedupes), plus one checked event per ledger per pass; add a state table if
// the volume matters. Returns the breaks sent.
func (s *Service) SweepProviderBacking(ctx context.Context) (int, error) {
	refs, err := s.store.ProviderLedgers(ctx)
	if err != nil {
		return 0, err
	}
	if len(refs) > BackingSweepBatch {
		refs = refs[:BackingSweepBatch]
	}
	sent := 0
	for _, ref := range refs {
		rep, err := s.ProviderExposure(ctx, ref.TenantID, ref.ID, nil)
		if err == nil {
			err = s.store.PublishBackingBreaks(ctx, ref.TenantID, ref.ID, rep.Breaks, s.now())
			if err == nil {
				sent += len(rep.Breaks)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return sent, ctx.Err()
			}
			slog.Error("provider backing check failed", "tenant_id", ref.TenantID, "ledger_id", ref.ID, "error", err)
		}
	}
	return sent, nil
}

// RunBackingSweeper checks immediately and then on every tick until ctx is done.
func (s *Service) RunBackingSweeper(ctx context.Context, interval time.Duration) {
	slog.Info("provider backing sweeper started", "interval", interval.String())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		n, err := s.SweepProviderBacking(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("provider backing sweep failed", "error", err)
		} else if n > 0 {
			slog.Warn("provider funds are not backed", "breaks", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// tracedMatrix runs the by_provider fold.
func (s *Service) tracedMatrix(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) ([]domain.HolderExposure, error) {
	asOf = truncAsOf(asOf)
	accts, postings, err := s.store.ProviderTrace(ctx, tenantID, ledgerID, asOf)
	if err != nil {
		return nil, err
	}
	return domain.TraceExposure(accts, postings), nil
}

func (s *Service) exposureData(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (domain.Ledger, []domain.ExposureAccount, error) {
	return s.store.ProviderExposureData(ctx, tenantID, ledgerID, truncAsOf(asOf))
}

// truncAsOf is asOf in UTC at the database's microsecond precision.
func truncAsOf(asOf *time.Time) *time.Time {
	if asOf == nil {
		return nil
	}
	t := asOf.UTC().Truncate(time.Microsecond)
	return &t
}
