// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"errors"
	"testing"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

func TestNewMetadataMatch(t *testing.T) {
	if m, err := NewMetadataMatch("", ""); m != nil || err != nil {
		t.Errorf("no filter = %v, %v", m, err)
	}
	if m, err := NewMetadataMatch("order", "A1"); err != nil || m == nil || m.Key != "order" || m.Value != "A1" {
		t.Errorf("pair = %v, %v", m, err)
	}
	if _, err := NewMetadataMatch("order", ""); !errors.Is(err, ErrValidation) {
		t.Errorf("key without value = %v, want ErrValidation", err)
	}
	if _, err := NewMetadataMatch("email", "ana@example.com"); !errors.Is(err, domain.ErrMetadataPII) {
		t.Errorf("PII value = %v, want ErrMetadataPII", err)
	}
}
