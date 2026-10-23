// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrUnauthenticated is returned when a public callback cannot be
// authenticated. Every reason maps to the same 401 (ADR-017), so the wrapped
// detail is for tests and logs only.
var ErrUnauthenticated = errors.New("unauthenticated")

// Callback signing (ADR-017).
const (
	// CallbackSecretPrefix marks a LedgerCore callback signing secret.
	CallbackSecretPrefix = "lccb_"
	// CallbackSecretGrace is how long the previous secret keeps verifying
	// after a rotation (same as webhook secrets).
	CallbackSecretGrace = 24 * time.Hour
	// CallbackSignatureTolerance bounds |now - LedgerCore-Timestamp|.
	CallbackSignatureTolerance = 300 * time.Second
)

// CallbackSecrets are a source's signing secrets in plaintext, as the store
// returns them after decryption.
type CallbackSecrets struct {
	Current           string
	Previous          string
	PreviousExpiresAt *time.Time
}

// NewCallbackSecret returns a fresh secret: the prefix + base64url of 32
// random bytes.
func NewCallbackSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("callback secret: %w", err)
	}
	return CallbackSecretPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// SignCallback returns the hex HMAC-SHA256 of ts + "." + body under secret,
// the value a sender puts after "v1=" in LedgerCore-Signature.
func SignCallback(secret, ts string, body []byte) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(ts + "."))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// VerifyCallbackSignature checks a public callback: ts is the
// LedgerCore-Timestamp header (unix seconds) and sigHeader the
// LedgerCore-Signature header, one or more comma-separated "v1=<hex>". It
// passes when the timestamp is within CallbackSignatureTolerance of now and
// any v1 value matches the current secret or the previous one before it
// expires. Every failure wraps ErrUnauthenticated.
func VerifyCallbackSignature(s CallbackSecrets, ts, sigHeader string, body []byte, now time.Time) error {
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: malformed timestamp", ErrUnauthenticated)
	}
	if skew := now.Sub(time.Unix(sec, 0)); skew > CallbackSignatureTolerance || skew < -CallbackSignatureTolerance {
		return fmt.Errorf("%w: timestamp outside tolerance", ErrUnauthenticated)
	}
	keys := []string{s.Current}
	if s.Previous != "" && s.PreviousExpiresAt != nil && now.Before(*s.PreviousExpiresAt) {
		keys = append(keys, s.Previous)
	}
	var macs [][]byte
	for _, k := range keys {
		if k != "" {
			m, _ := hex.DecodeString(SignCallback(k, ts, body))
			macs = append(macs, m)
		}
	}
	for _, part := range strings.Split(sigHeader, ",") {
		v, ok := strings.CutPrefix(strings.TrimSpace(part), "v1=")
		if !ok {
			continue
		}
		got, err := hex.DecodeString(v)
		if err != nil {
			continue
		}
		for _, m := range macs {
			if hmac.Equal(got, m) {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: no matching v1 signature", ErrUnauthenticated)
}
