// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 default and the only algorithm every authenticator app supports
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// TOTP parameters (RFC 6238, the profile Google Authenticator and compatible
// apps implement): HMAC-SHA1, 6 digits, 30-second steps, 160-bit secret.
const (
	TOTPDigits     = 6
	TOTPPeriod     = 30 * time.Second
	TOTPSecretSize = 20
	// TOTPWindow is how many steps either side of "now" are accepted, to
	// absorb clock drift between the phone and the server.
	TOTPWindow = 1

	RecoveryCodeCount = 10
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// TOTP is a user's authenticator enrolment. SecretEnc is the sealed secret
// (never the plaintext); LastCounter is the highest time step already
// accepted, so a code cannot be used twice.
type TOTP struct {
	SecretEnc   string
	Confirmed   bool
	LastCounter int64
}

// NewTOTPSecret returns a fresh random secret.
func NewTOTPSecret() ([]byte, error) {
	b := make([]byte, TOTPSecretSize)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("domain: read random: %w", err)
	}
	return b, nil
}

// EncodeTOTPSecret is the base32 form authenticator apps take as manual entry.
func EncodeTOTPSecret(secret []byte) string { return b32.EncodeToString(secret) }

// DecodeTOTPSecret reverses EncodeTOTPSecret.
func DecodeTOTPSecret(s string) ([]byte, error) { return b32.DecodeString(strings.ToUpper(s)) }

// TOTPCounter is the time step containing t.
func TOTPCounter(t time.Time) int64 { return t.Unix() / int64(TOTPPeriod/time.Second) }

// TOTPCode computes the code for a time step (RFC 4226 HOTP with dynamic truncation).
func TOTPCode(secret []byte, counter int64) string {
	mac := hmac.New(sha1.New, secret)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(counter))
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", TOTPDigits, bin%1_000_000)
}

// VerifyTOTP checks code against the steps within TOTPWindow of now and
// returns the matching step. A step <= lastCounter is never accepted, which is
// what stops a code (or an older one in the window) from being replayed.
func VerifyTOTP(secret []byte, code string, now time.Time, lastCounter int64) (int64, bool) {
	if len(code) != TOTPDigits {
		return 0, false
	}
	cur := TOTPCounter(now)
	var matched int64
	ok := false
	for c := cur - TOTPWindow; c <= cur+TOTPWindow; c++ {
		// Every step is compared, in constant time, whether or not one matched.
		if subtle.ConstantTimeCompare([]byte(code), []byte(TOTPCode(secret, c))) == 1 && c > lastCounter && !ok {
			matched, ok = c, true
		}
	}
	return matched, ok
}

// NormalizeTOTPCode strips the spaces and dashes people type between digit groups.
func NormalizeTOTPCode(s string) string {
	return strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(s))
}

// ProvisioningURI is the otpauth:// URI the QR code carries.
func ProvisioningURI(issuer, account, secretB32 string) string {
	label := url.PathEscape(issuer) + ":" + url.PathEscape(account)
	q := url.Values{}
	q.Set("secret", secretB32)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(TOTPDigits))
	q.Set("period", fmt.Sprint(int(TOTPPeriod.Seconds())))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// ---- Recovery codes ----------------------------------------------------------------

// recoveryAlphabet has no 0/O/1/I/L/U: codes get read aloud and retyped.
const recoveryAlphabet = "ABCDEFGHJKMNPQRSTVWXYZ23456789"

// NewRecoveryCodes returns RecoveryCodeCount single-use codes "XXXXX-XXXXX"
// (about 49 bits each) and the hash of each, which is all that is stored.
func NewRecoveryCodes() (plain []string, hashes [][]byte, err error) {
	for range RecoveryCodeCount {
		raw := make([]byte, 10)
		if _, err := rand.Read(raw); err != nil {
			return nil, nil, fmt.Errorf("domain: read random: %w", err)
		}
		var sb strings.Builder
		for i, b := range raw {
			if i == 5 {
				sb.WriteByte('-')
			}
			// 256 % 30 != 0 leaves a bias of under 1.5% per character; it
			// shaves a fraction of a bit off 49 and is not worth rejection sampling.
			sb.WriteByte(recoveryAlphabet[int(b)%len(recoveryAlphabet)])
		}
		code := sb.String()
		plain = append(plain, code)
		hashes = append(hashes, HashRecoveryCode(code))
	}
	return plain, hashes, nil
}

// HashRecoveryCode normalizes (case, dashes, spaces) and hashes a code the way
// it is stored. SHA-256 is enough: the code is random and every wrong try
// feeds the progressive lockout.
func HashRecoveryCode(code string) []byte {
	return HashToken(strings.ToUpper(NormalizeTOTPCode(code)))
}
