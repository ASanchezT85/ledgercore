// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// ErrStepUpRequired: a person without a fresh TOTP elevation tried to post a
// transaction at or above the ledger's step-up threshold, or to change a
// step-up policy that is on (ADR-030). Maps to 403 step_up_required.
var ErrStepUpRequired = errors.New("app: step-up required")

type stepUpKey struct{}

// WithStepUpPending marks ctx as a request from a person who has not stepped
// up; the store then refuses money writes over the threshold. The HTTP layer
// sets it from the token (ident.Claims.NeedsStepUp); background work never
// does, so sweepers and consumers are not gated.
func WithStepUpPending(ctx context.Context) context.Context {
	return context.WithValue(ctx, stepUpKey{}, true)
}

// StepUpPending reports whether WithStepUpPending marked ctx.
func StepUpPending(ctx context.Context) bool {
	v, _ := ctx.Value(stepUpKey{}).(bool)
	return v
}

// SetStepUpPolicy replaces a ledger's step-up thresholds (ADR-030); an empty
// map turns step-up off. The store refuses a change to a policy that is on
// unless the caller has stepped up, so a stolen session cannot switch it off.
func (s *Service) SetStepUpPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, t domain.StepUpThresholds) (domain.Ledger, error) {
	if err := t.Validate(); err != nil {
		return domain.Ledger{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if t == nil {
		t = domain.StepUpThresholds{}
	}
	return s.store.SetStepUpPolicy(ctx, tenantID, ledgerID, t)
}
