// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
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

	if got := reverseFingerprint(id, "chargeback", "bank paid it", nil); !bytes.Equal(got, want[:]) {
		t.Errorf("fingerprint without metadata changed")
	}
	if got := reverseFingerprint(id, "chargeback", "bank paid it", map[string]string{}); !bytes.Equal(got, want[:]) {
		t.Errorf("empty metadata must hash like none")
	}
	if got := reverseFingerprint(id, "chargeback", "bank paid it", map[string]string{"settlement_id": "stl_42"}); bytes.Equal(got, want[:]) {
		t.Errorf("fingerprint with metadata must differ from the legacy one")
	}
}
