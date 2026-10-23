// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package keycrypt

import (
	"errors"
	"strings"
	"testing"
)

const testMasterKey = "3f8a2c1d9e4b7a6053c2e1f0b9d8a7c6e5f4a3b2c1d0e9f8a7b6c5d4e3f2a1b0"

func TestKeycrypt(t *testing.T) {
	c, err := New(testMasterKey)
	if err != nil {
		t.Fatal(err)
	}
	const secret, aad = "lccb_8Zt5xVcbXkO2qWm1nJp3rTyUuIoPaSdF", "tenant-a:source-a"
	blob, err := c.Encrypt(secret, aad)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(blob, "enc:v1:") || strings.Contains(blob, secret) {
		t.Fatalf("blob = %q; want an enc:v1: blob without the plaintext", blob)
	}
	if got, err := c.Decrypt(blob, aad); err != nil || got != secret {
		t.Fatalf("round trip = %q, %v", got, err)
	}
	if _, err := c.Decrypt(blob, "tenant-b:source-a"); err == nil {
		t.Fatal("decrypt succeeded with another row's AAD")
	}
	other, _ := New(strings.Repeat("11", 32))
	if _, err := other.Decrypt(blob, aad); err == nil {
		t.Fatal("decrypt succeeded with the wrong master key")
	}
	if _, err := c.Decrypt(secret, aad); err == nil {
		t.Fatal("a plaintext value was accepted as a stored secret")
	}
	var none *Cipher
	if _, err := none.Encrypt(secret, aad); !errors.Is(err, ErrNoMasterKey) {
		t.Fatalf("nil cipher Encrypt = %v; want ErrNoMasterKey", err)
	}
	for _, bad := range []string{"zz", strings.Repeat("ab", 16)} {
		if _, err := New(bad); err == nil {
			t.Fatalf("New(%q) accepted a bad master key", bad)
		}
	}
}
