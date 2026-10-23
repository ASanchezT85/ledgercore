// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// A reversal's posted event carries the link to the original (6.13); an
// ordinary transaction carries none.
func TestPostedEventCarriesReverses(t *testing.T) {
	orig := uuid.New()
	rev := NewTransactionPostedEvent(domain.Transaction{ID: uuid.New(), ReversesID: &orig}, time.Time{})
	if rev.Reverses == nil || *rev.Reverses != orig {
		t.Fatalf("reverses = %v, want %s", rev.Reverses, orig)
	}
	if plain := NewTransactionPostedEvent(domain.Transaction{ID: uuid.New()}, time.Time{}); plain.Reverses != nil {
		t.Fatalf("plain transaction reverses = %v, want nil", plain.Reverses)
	}
}
