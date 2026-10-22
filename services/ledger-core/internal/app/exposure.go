// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package app

import (
	"context"
	"fmt"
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
	return ProviderExposureReport{
		Ledger: led, Providers: prov,
		Breaks: domain.BackingBreaks(prov, domain.CoverageOf(accts)),
	}, nil
}

// ExposureMatrix computes the provider × holder matrix on read. It is refused
// with ErrLossAllocationNotConfigured while the ledger has no rule (there is no
// default), and by_provider answers ErrNotAvailableYet until the fold over
// ADR-019's movements exists (step 2).
func (s *Service) ExposureMatrix(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (ExposureMatrixReport, error) {
	led, accts, err := s.exposureData(ctx, tenantID, ledgerID, asOf)
	if err != nil {
		return ExposureMatrixReport{}, err
	}
	switch led.LossAllocation {
	case domain.LossProRataPool:
		return ExposureMatrixReport{Ledger: led, Rows: domain.PoolMatrix(accts, domain.ProviderExposures(accts))}, nil
	case domain.LossByProvider:
		// ponytail: the fold over the traced movements (ADR-020 §2) lands with
		// ADR-019 step 2; the rule can already be configured so tenants set it once.
		return ExposureMatrixReport{}, fmt.Errorf("%w: the by_provider matrix needs the traced movements of ADR-019 (step 2)", domain.ErrNotAvailableYet)
	default:
		return ExposureMatrixReport{}, domain.ErrLossAllocationNotConfigured
	}
}

func (s *Service) exposureData(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (domain.Ledger, []domain.ExposureAccount, error) {
	if asOf != nil {
		t := asOf.UTC().Truncate(time.Microsecond)
		asOf = &t
	}
	return s.store.ProviderExposureData(ctx, tenantID, ledgerID, asOf)
}
