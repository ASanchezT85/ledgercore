// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package geoip

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDegradesToUnknown(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "not-an-mmdb")
	if err := os.WriteFile(bad, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", filepath.Join(t.TempDir(), "missing.mmdb"), bad} {
		r := Load(path)
		if _, isUnknown := r.(Unknown); !isUnknown {
			t.Fatalf("Load(%q) = %T, want Unknown", path, r)
		}
		if c, ok := r.Country("8.8.8.8"); ok || c != "" {
			t.Errorf("Unknown answered %q", c)
		}
	}
}

func TestOpenReportsFileErrors(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "missing.mmdb")); err == nil {
		t.Fatal("expected an error for a missing file")
	}
}
