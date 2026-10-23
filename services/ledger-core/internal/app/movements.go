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

// OpenMovementInput carries a movement as submitted.
type OpenMovementInput struct {
	LedgerID       uuid.UUID
	IdempotencyKey string
	Type           string
	Reference      string
	FXQuoteID      *uuid.UUID
	Metadata       map[string]string
	// ParentMovementID makes this a return of a completed movement (ADR-019 §6).
	ParentMovementID *uuid.UUID
}

// OpenMovement opens a staged movement (ADR-019) in status open. The same key
// with the same request returns the movement already opened (the bool result is
// true); the same key with another request is an idempotency conflict.
func (s *Service) OpenMovement(ctx context.Context, tenantID uuid.UUID, in OpenMovementInput) (domain.Movement, bool, error) {
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > 240 {
		return domain.Movement{}, false, fmt.Errorf("%w: idempotency_key must be 1-240 characters", ErrValidation)
	}
	if in.LedgerID == uuid.Nil {
		return domain.Movement{}, false, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	if !domain.ValidMovementType(in.Type) {
		return domain.Movement{}, false, fmt.Errorf("%w: type must be 1-64 characters of a-z, 0-9, '.', '_' or '-', starting with a letter or digit", ErrValidation)
	}
	if len(in.Reference) > domain.MaxMovementReference {
		return domain.Movement{}, false, fmt.Errorf("%w: reference must be at most %d characters", ErrValidation, domain.MaxMovementReference)
	}
	if in.ParentMovementID != nil && *in.ParentMovementID == uuid.Nil {
		return domain.Movement{}, false, fmt.Errorf("%w: parent_movement_id must be a movement id", ErrValidation)
	}
	if in.FXQuoteID != nil && *in.FXQuoteID == uuid.Nil {
		return domain.Movement{}, false, fmt.Errorf("%w: fx_quote_id must be a quote id", ErrValidation)
	}
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return domain.Movement{}, false, err
	}
	id, err := newID()
	if err != nil {
		return domain.Movement{}, false, err
	}
	now := s.now()
	return s.store.OpenMovement(ctx, domain.Movement{
		ID: id, TenantID: tenantID, LedgerID: in.LedgerID, IdempotencyKey: in.IdempotencyKey,
		Type: in.Type, Reference: in.Reference, Status: domain.MovementOpen, FXQuoteID: in.FXQuoteID,
		OpenedAt: now, LastStageAt: now, Metadata: in.Metadata, ParentMovementID: in.ParentMovementID,
	})
}

// SummarizeMovements sums the movements closed in [from, to) by type and asset.
func (s *Service) SummarizeMovements(ctx context.Context, tenantID uuid.UUID, ledgerID *uuid.UUID, from, to *time.Time) ([]domain.MovementSummaryRow, error) {
	if from != nil && to != nil && !from.Before(*to) {
		return nil, fmt.Errorf("%w: from must be before to", ErrValidation)
	}
	return s.store.SummarizeMovements(ctx, tenantID, ledgerID, from, to)
}

// GetMovement fetches one movement.
func (s *Service) GetMovement(ctx context.Context, tenantID, id uuid.UUID) (domain.Movement, error) {
	return s.store.GetMovement(ctx, tenantID, id)
}

// ListMovements pages through the tenant's movements, newest first.
func (s *Service) ListMovements(ctx context.Context, tenantID uuid.UUID, filter MovementFilter, page Page) ([]domain.Movement, error) {
	return s.store.ListMovements(ctx, tenantID, filter, page)
}

// CloseMovement ends a movement with outcome completed, failed or cancelled
// (ADR-019 §2, §4): it releases the movement's active holds and records the
// transit it still holds as its residual. Closing again with the same outcome
// returns the movement as it is.
func (s *Service) CloseMovement(ctx context.Context, tenantID, id uuid.UUID, outcome domain.MovementStatus) (domain.Movement, error) {
	if !outcome.Terminal() {
		return domain.Movement{}, fmt.Errorf("%w: outcome must be one of completed|failed|cancelled", ErrValidation)
	}
	return s.store.CloseMovement(ctx, tenantID, id, outcome, s.now())
}

// validMovementRef checks the shape of the `movement` object a write carries
// (ADR-019); nil means the write names no movement.
func validMovementRef(ref *domain.MovementRef) error {
	if ref == nil {
		return nil
	}
	if err := ref.Check(); err != nil {
		return fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return nil
}

// validHoldMovementRef is validMovementRef for the hold writes (create,
// capture, release), which take neither close nor stage correct: a close
// releases the movement's holds, and a closed movement has none to settle.
func validHoldMovementRef(ref *domain.MovementRef) error {
	if err := validMovementRef(ref); err != nil || ref == nil {
		return err
	}
	if ref.Close != "" || ref.Stage == domain.StageCorrect {
		return fmt.Errorf("%w: a hold write takes neither movement.close nor stage correct", ErrValidation)
	}
	return nil
}
