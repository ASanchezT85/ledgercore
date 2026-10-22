// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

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

	if got := reverseFingerprint(id, "chargeback", "bank paid it", nil, nil); !bytes.Equal(got, want[:]) {
		t.Errorf("fingerprint without metadata changed")
	}
	if got := reverseFingerprint(id, "chargeback", "bank paid it", map[string]string{}, nil); !bytes.Equal(got, want[:]) {
		t.Errorf("empty metadata must hash like none")
	}
	if got := reverseFingerprint(id, "chargeback", "bank paid it", map[string]string{"settlement_id": "stl_42"}, nil); bytes.Equal(got, want[:]) {
		t.Errorf("fingerprint with metadata must differ from the legacy one")
	}
	// The movement a reversal is written under (ADR-019) moves the hash too, and
	// a different stage is a different request.
	m := &domain.MovementRef{ID: uuid.New(), Stage: domain.StageFail}
	tagged := reverseFingerprint(id, "chargeback", "bank paid it", nil, m)
	if bytes.Equal(tagged, want[:]) {
		t.Errorf("fingerprint with a movement must differ from the legacy one")
	}
	if other := reverseFingerprint(id, "chargeback", "bank paid it", nil, &domain.MovementRef{ID: m.ID, Stage: domain.StageComplete}); bytes.Equal(other, tagged) {
		t.Errorf("the stage must be part of the fingerprint")
	}
}
