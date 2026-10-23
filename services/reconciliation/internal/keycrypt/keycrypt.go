// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package keycrypt encrypts the per-source callback signing secrets stored in
// Postgres (ADR-017): AES-256-GCM under the master key provided via
// LEDGERCORE_MASTER_KEY (32 bytes, hex-encoded).
//
// It is a self-contained copy of the webhooks service's keycrypt (services
// live in separate modules and must not import each other's internal
// packages). The wire format is identical — "enc:v1:" + base64(nonce||ct) —
// and the AAD binds tenant_id and source_id, so a blob cannot be replayed
// against another row. Unlike the webhooks copy there is no plaintext
// passthrough: recon never stored a secret in plaintext.
package keycrypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// prefix marks an encrypted blob (versioned so the format can evolve).
const prefix = "enc:v1:"

// ErrNoMasterKey is returned when a secret must be sealed or opened but no
// master key was configured.
var ErrNoMasterKey = errors.New("keycrypt: callback secrets need LEDGERCORE_MASTER_KEY")

// Cipher encrypts/decrypts callback signing secrets with AES-256-GCM.
// A nil *Cipher means no master key: every call fails with ErrNoMasterKey.
type Cipher struct {
	aead cipher.AEAD
}

// New parses a 32-byte hex master key and builds the AEAD.
func New(hexKey string) (*Cipher, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil {
		return nil, errors.New("keycrypt: LEDGERCORE_MASTER_KEY must be hex-encoded")
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("keycrypt: LEDGERCORE_MASTER_KEY must be 32 bytes (64 hex chars), got %d bytes", len(raw))
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, fmt.Errorf("keycrypt: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("keycrypt: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// Encrypt seals a plaintext secret bound to aad, with a fresh random nonce.
func (c *Cipher) Encrypt(plaintext, aad string) (string, error) {
	if c == nil {
		return "", ErrNoMasterKey
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("keycrypt: nonce: %w", err)
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), []byte(aad))
	return prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt opens a blob produced by Encrypt, verifying the aad.
func (c *Cipher) Decrypt(stored, aad string) (string, error) {
	if c == nil {
		return "", ErrNoMasterKey
	}
	if !strings.HasPrefix(stored, prefix) {
		return "", errors.New("keycrypt: value is not an enc:v1: blob")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, prefix))
	if err != nil {
		return "", errors.New("keycrypt: malformed encrypted blob (base64)")
	}
	ns := c.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("keycrypt: malformed encrypted blob (too short)")
	}
	plain, err := c.aead.Open(nil, raw[:ns], raw[ns:], []byte(aad))
	if err != nil {
		return "", errors.New("keycrypt: decryption failed (wrong master key or tampered blob)")
	}
	return string(plain), nil
}
