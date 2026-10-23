// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"strings"
	"testing"
	"time"
)

// RFC 6238 appendix B, SHA-1, secret "12345678901234567890". The RFC lists 8
// digits; the 6-digit code is their last six.
func TestTOTPCodeMatchesRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for _, tc := range []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	} {
		if got := TOTPCode(secret, TOTPCounter(time.Unix(tc.unix, 0))); got != tc.want {
			t.Errorf("t=%d: got %s, want %s", tc.unix, got, tc.want)
		}
	}
}

func TestVerifyTOTPWindowAndReplay(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	cur := TOTPCounter(now)

	for _, tc := range []struct {
		name   string
		step   int64
		accept bool
	}{
		{"two steps ago", cur - 2, false},
		{"one step ago", cur - 1, true},
		{"current", cur, true},
		{"one step ahead", cur + 1, true},
		{"two steps ahead", cur + 2, false},
	} {
		got, ok := VerifyTOTP(secret, TOTPCode(secret, tc.step), now, 0)
		if ok != tc.accept || (ok && got != tc.step) {
			t.Errorf("%s: ok=%v counter=%d, want accept=%v step=%d", tc.name, ok, got, tc.accept, tc.step)
		}
	}

	// A step that was already accepted — or any older one — never works again.
	code := TOTPCode(secret, cur)
	if _, ok := VerifyTOTP(secret, code, now, cur); ok {
		t.Error("the same step was accepted twice")
	}
	if _, ok := VerifyTOTP(secret, TOTPCode(secret, cur-1), now, cur); ok {
		t.Error("an older step was accepted after a newer one was used")
	}
	if _, ok := VerifyTOTP(secret, TOTPCode(secret, cur+1), now, cur); !ok {
		t.Error("the next step should still be accepted")
	}
}

func TestVerifyTOTPRejectsMalformedCodes(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	for _, code := range []string{"", "12345", "1234567", "abcdef", "０８１８０４"} {
		if _, ok := VerifyTOTP(secret, code, now, 0); ok {
			t.Errorf("accepted %q", code)
		}
	}
}

func TestTOTPSecretEncodingAndURI(t *testing.T) {
	raw, err := NewTOTPSecret()
	if err != nil || len(raw) != TOTPSecretSize {
		t.Fatalf("secret: %v len=%d", err, len(raw))
	}
	enc := EncodeTOTPSecret(raw)
	if strings.ContainsAny(enc, "=") || enc != strings.ToUpper(enc) {
		t.Errorf("secret not unpadded upper base32: %s", enc)
	}
	back, err := DecodeTOTPSecret(strings.ToLower(enc))
	if err != nil || string(back) != string(raw) {
		t.Errorf("round trip failed: %v", err)
	}
	uri := ProvisioningURI("LedgerCore", "ana+x@example.com", enc)
	for _, want := range []string{"otpauth://totp/LedgerCore:ana+x@example.com?", "secret=" + enc, "issuer=LedgerCore", "digits=6", "period=30"} {
		if !strings.Contains(uri, want) {
			t.Errorf("uri %q misses %q", uri, want)
		}
	}
}

func TestRecoveryCodes(t *testing.T) {
	plain, hashes, err := NewRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != RecoveryCodeCount || len(hashes) != RecoveryCodeCount {
		t.Fatalf("got %d codes, %d hashes", len(plain), len(hashes))
	}
	seen := map[string]bool{}
	for i, c := range plain {
		if len(c) != 11 || c[5] != '-' || seen[c] {
			t.Errorf("bad or repeated code %q", c)
		}
		seen[c] = true
		// People retype codes in lower case, with spaces, or without the dash.
		for _, typed := range []string{c, strings.ToLower(c), strings.ReplaceAll(c, "-", ""), " " + strings.ToLower(c) + " "} {
			if string(HashRecoveryCode(typed)) != string(hashes[i]) {
				t.Errorf("%q does not hash like %q", typed, c)
			}
		}
	}
	if string(HashRecoveryCode("AAAAA-AAAAA")) == string(hashes[0]) {
		t.Error("different codes share a hash")
	}
}
