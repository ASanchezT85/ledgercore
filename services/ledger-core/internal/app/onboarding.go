// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// OnboardedAccount is one account of an onboarding and whether this call
// created it.
type OnboardedAccount struct {
	Account domain.Account
	Created bool
}

// OnboardHolder creates holder h's fixed subtree in one transaction (6.5): the
// parent liabilities:holder:<h> and the leaves asked for (available by
// default). Repeating the call returns what exists; an existing account of a
// different shape is a conflict.
func (s *Service) OnboardHolder(ctx context.Context, tenantID, ledgerID uuid.UUID, holder string, leaves []string) ([]OnboardedAccount, error) {
	specs, err := domain.HolderAccounts(holder, leaves)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return s.onboard(ctx, tenantID, ledgerID, specs)
}

// OnboardProvider creates provider p's own accounts in one transaction (6.5):
// custody, receivable and payable by default, each carrying the provider
// attribute (6.6). A new provider adds nothing per holder.
func (s *Service) OnboardProvider(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string, leaves []string) ([]OnboardedAccount, error) {
	specs, err := domain.ProviderAccounts(provider, leaves)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return s.onboard(ctx, tenantID, ledgerID, specs)
}

func (s *Service) onboard(ctx context.Context, tenantID, ledgerID uuid.UUID, specs []domain.Account) ([]OnboardedAccount, error) {
	now := s.now()
	for i := range specs {
		id, err := newID()
		if err != nil {
			return nil, err
		}
		specs[i].ID, specs[i].TenantID, specs[i].LedgerID = id, tenantID, ledgerID
		specs[i].Status, specs[i].CreatedAt = domain.AccountActive, now
	}
	return s.store.OnboardAccounts(ctx, tenantID, ledgerID, specs)
}
