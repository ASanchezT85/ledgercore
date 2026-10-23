// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// TransferSideInput is one ledger's side of a transfer as submitted.
type TransferSideInput struct {
	LedgerID     uuid.UUID
	DueAccountID uuid.UUID
	Reference    string
	Description  string
	Metadata     map[string]string
	Postings     []PostingInput
}

// CreateLedgerTransferInput carries a transfer between two ledgers.
type CreateLedgerTransferInput struct {
	IdempotencyKey string
	Reference      string
	Description    string
	EffectiveAt    *time.Time // shared by both sides
	Source, Target TransferSideInput
	FX             *domain.GroupFX // quote and conversion account (ADR-018), or nil
}

// CreateLedgerTransfer writes one posted transaction in each ledger, keyed
// "<idempotency_key>/source" and "/target", correlated by the transfer id,
// whose due accounts must eliminate (ADR-015). The bool result reports an
// idempotent replay.
func (s *Service) CreateLedgerTransfer(ctx context.Context, tenantID uuid.UUID, in CreateLedgerTransferInput) (domain.LedgerTransfer, bool, error) {
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > 240 {
		return domain.LedgerTransfer{}, false, fmt.Errorf("%w: idempotency_key must be 1-240 characters", ErrValidation)
	}
	now := s.now()
	id, err := newID()
	if err != nil {
		return domain.LedgerTransfer{}, false, err
	}
	effectiveAt := now
	if in.EffectiveAt != nil {
		effectiveAt = in.EffectiveAt.UTC()
	}
	side := func(name string, si TransferSideInput) (domain.TransferSide, error) {
		if si.LedgerID == uuid.Nil || si.DueAccountID == uuid.Nil {
			return domain.TransferSide{}, fmt.Errorf("%w: %s.ledger_id and %s.due_account_id are required", ErrValidation, name, name)
		}
		if err := domain.ValidateMetadata(si.Metadata); err != nil {
			return domain.TransferSide{}, err
		}
		postings, err := buildPostings(si.Postings)
		if err != nil {
			return domain.TransferSide{}, fmt.Errorf("%s: %w", name, err)
		}
		tid, err := newID()
		if err != nil {
			return domain.TransferSide{}, err
		}
		postedAt := now
		return domain.TransferSide{LedgerID: si.LedgerID, DueAccountID: si.DueAccountID, Transaction: domain.Transaction{
			ID: tid, TenantID: tenantID, LedgerID: si.LedgerID, Reference: si.Reference, Description: si.Description,
			IdempotencyKey: in.IdempotencyKey + "/" + name, Status: domain.TransactionPosted,
			EffectiveAt: effectiveAt, EffectiveAtProvided: in.EffectiveAt != nil, PostedAt: &postedAt,
			TransferID: &id, Metadata: si.Metadata, Postings: postings, CreatedAt: now,
		}}, nil
	}
	t := domain.LedgerTransfer{
		ID: id, TenantID: tenantID, IdempotencyKey: in.IdempotencyKey, Reference: in.Reference,
		Description: in.Description, EffectiveAtProvided: in.EffectiveAt != nil, FX: in.FX, CreatedAt: now,
	}
	if in.FX != nil && (in.FX.QuoteID == uuid.Nil || in.FX.AccountID == uuid.Nil) {
		return domain.LedgerTransfer{}, false, fmt.Errorf("%w: fx.quote_id and fx.account_id are required", ErrValidation)
	}
	if t.Source, err = side("source", in.Source); err != nil {
		return domain.LedgerTransfer{}, false, err
	}
	if t.Target, err = side("target", in.Target); err != nil {
		return domain.LedgerTransfer{}, false, err
	}
	if err := t.CheckElimination(); err != nil {
		return domain.LedgerTransfer{}, false, err
	}
	return s.store.CreateLedgerTransfer(ctx, t)
}

// GetLedgerTransfer fetches one transfer with both sides.
func (s *Service) GetLedgerTransfer(ctx context.Context, tenantID, id uuid.UUID) (domain.LedgerTransfer, error) {
	return s.store.GetLedgerTransfer(ctx, tenantID, id)
}
