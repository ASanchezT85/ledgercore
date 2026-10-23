// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Reversals stored before the metadata field existed must keep their
// fingerprint, or a retry of them would be a 409; with metadata the hash moves.
func TestReverseFingerprintKeepsLegacyHash(t *testing.T) {
	id := uuid.New()
	legacy := struct {
		ReversesID     string `json:"reverses_id"`
		Reason         string `json:"reason"`
		FrozenOverride string `json:"frozen_override,omitempty"`
	}{ReversesID: id.String(), Reason: "chargeback", FrozenOverride: "bank paid it"}
	body, _ := json.Marshal(legacy)
	want := sha256.Sum256(body)

	if got := reverseFingerprint(id, "chargeback", "bank paid it", nil, nil, domain.ReversalScope{}); !bytes.Equal(got, want[:]) {
		t.Errorf("fingerprint without metadata changed")
	}
	if got := reverseFingerprint(id, "chargeback", "bank paid it", map[string]string{}, nil, domain.ReversalScope{}); !bytes.Equal(got, want[:]) {
		t.Errorf("empty metadata must hash like none")
	}
	if got := reverseFingerprint(id, "chargeback", "bank paid it", map[string]string{"settlement_id": "stl_42"}, nil, domain.ReversalScope{}); bytes.Equal(got, want[:]) {
		t.Errorf("fingerprint with metadata must differ from the legacy one")
	}
	// The movement a reversal is written under (ADR-019) moves the hash too, and
	// a different stage is a different request.
	m := &domain.MovementRef{ID: uuid.New(), Stage: domain.StageFail}
	tagged := reverseFingerprint(id, "chargeback", "bank paid it", nil, m, domain.ReversalScope{})
	if bytes.Equal(tagged, want[:]) {
		t.Errorf("fingerprint with a movement must differ from the legacy one")
	}
	if other := reverseFingerprint(id, "chargeback", "bank paid it", nil, &domain.MovementRef{ID: m.ID, Stage: domain.StageComplete}, domain.ReversalScope{}); bytes.Equal(other, tagged) {
		t.Errorf("the stage must be part of the fingerprint")
	}
}

// A partial or redirected reversal (6.12) is a different request; an empty
// scope keeps the legacy hash.
func TestReverseFingerprintScope(t *testing.T) {
	id := uuid.New()
	plain := reverseFingerprint(id, "chargeback", "", nil, nil, domain.ReversalScope{})
	part := reverseFingerprint(id, "chargeback", "", nil, nil, domain.ReversalScope{Amount: &money.Amount{Asset: "USD", Units: 100}})
	moved := reverseFingerprint(id, "chargeback", "", nil, nil, domain.ReversalScope{AccountOverrides: map[uuid.UUID]uuid.UUID{uuid.New(): uuid.New()}})
	if bytes.Equal(plain, part) || bytes.Equal(plain, moved) || bytes.Equal(part, moved) {
		t.Errorf("amount and account overrides must be part of the fingerprint")
	}
}
