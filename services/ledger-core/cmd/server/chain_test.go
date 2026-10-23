// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

// An anchor file mixes chain heads and coverage-snapshot records (6.33):
// readAnchor finds each ledger's pair and ignores other ledgers' lines.
func TestReadAnchorFindsChainAndCoverageRecords(t *testing.T) {
	a, b, snap := uuid.New(), uuid.New(), uuid.New()
	file := filepath.Join(t.TempDir(), "anchor.jsonl")
	body := `{"format":"ledgercore.anchor.v1","tenant_id":"` + uuid.NewString() + `","ledger_id":"` + a.String() + `","journal_number":7,"entry_hash":"aa"}
{"format":"ledgercore.anchor.v1","tenant_id":"` + uuid.NewString() + `","ledger_id":"` + b.String() + `","journal_number":3,"entry_hash":"bb"}
{"format":"ledgercore.anchor.coverage.v1","tenant_id":"` + uuid.NewString() + `","ledger_id":"` + a.String() + `","snapshot_id":"` + snap.String() + `","snapshot_hash":"cc"}
`
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	chain, cov, err := readAnchor(file, a)
	if err != nil || chain == nil || chain.JournalNumber != 7 || cov == nil || cov.SnapshotID != snap || cov.SnapshotHash != "cc" {
		t.Fatalf("ledger with a snapshot: chain = %+v, cov = %+v, err = %v", chain, cov, err)
	}
	chain, cov, err = readAnchor(file, b)
	if err != nil || chain == nil || chain.JournalNumber != 3 || cov != nil {
		t.Fatalf("ledger without a snapshot: chain = %+v, cov = %+v, err = %v", chain, cov, err)
	}
	if _, _, err := readAnchor(file, uuid.New()); err == nil {
		t.Fatal("a ledger absent from the file must be an error")
	}

	if err := os.WriteFile(file, []byte(`{"format":"other.v9"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readAnchor(file, a); err == nil {
		t.Fatal("an unknown format must be an error")
	}
}
