// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// DormantSweep is the result of closing a holder with balance (ADR-020 §7).
// A retry finds the holder already closed and returns it empty.
type DormantSweep struct {
	TransactionID uuid.UUID        // zero when nothing moved
	Moved         []money.Amount   // per asset, what went to the dormant leaf
	Closed        []domain.Account // the leaves closed by this call
	Dormant       *domain.Account  // the holder's dormant leaf, when it has one
}

// InactiveHolder is a holder with money and no movement since a cutoff.
type InactiveHolder struct {
	Holder       string
	AccountID    uuid.UUID // the holder's parent account
	LastActivity time.Time
	Balances     []money.Amount // posted balance of the holder's liability leaves, per asset
}

// MaxInactiveHolders bounds one listing of inactive holders.
const MaxInactiveHolders = 500

// SweepHolder closes a holder that still has money. One transaction moves what
// every liability leaf holds, asset by asset, to liabilities:holder:<h>:dormant,
// freezes that leaf and closes the emptied ones, with one audit row and one
// event per account. The money never leaves the holder's own customer
// liabilities, so coverage is unchanged and, under by_provider, the holder's
// portion at each provider moves with it. It refuses (409) a holder with active
// holds, pending drafts, a negative balance or a receivable, and (422) one with
// a frozen leaf: unfreeze it first. Naturally idempotent.
func (s *Service) SweepHolder(ctx context.Context, tenantID, id uuid.UUID, reason, caseRef string) (DormantSweep, error) {
	if err := validateFreeze(domain.FreezeChange{Reason: reason, CaseRef: caseRef}); err != nil {
		return DormantSweep{}, err
	}
	return s.store.SweepHolder(ctx, tenantID, id, domain.FreezeChange{Mode: domain.FreezeAll, Reason: reason, CaseRef: caseRef}, s.now())
}

// ListInactiveHolders lists the holders of a ledger with money in a liability
// leaf and no balance change for at least days days, oldest first.
func (s *Service) ListInactiveHolders(ctx context.Context, tenantID, ledgerID uuid.UUID, days, limit int) ([]InactiveHolder, error) {
	if days < 1 || days > 3650 {
		return nil, fmt.Errorf("%w: days must be between 1 and 3650", ErrValidation)
	}
	if limit < 1 || limit > MaxInactiveHolders {
		limit = 100
	}
	return s.store.InactiveHolders(ctx, tenantID, ledgerID, s.now().AddDate(0, 0, -days), limit)
}
