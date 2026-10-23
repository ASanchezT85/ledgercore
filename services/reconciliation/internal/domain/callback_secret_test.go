// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestVerifyCallbackSignature(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ts := strconv.FormatInt(now.Unix(), 10)
	body := []byte(`{"event_id":"evt_1"}`)
	cur, prev := "lccb_current", "lccb_previous"
	later, earlier := now.Add(time.Hour), now.Add(-time.Second)
	sig := func(secret string) string { return "v1=" + SignCallback(secret, ts, body) }

	cases := []struct {
		name    string
		secrets CallbackSecrets
		ts, sig string
		body    []byte
		ok      bool
	}{
		{"valid", CallbackSecrets{Current: cur}, ts, sig(cur), body, true},
		{"wrong secret", CallbackSecrets{Current: cur}, ts, sig("lccb_other"), body, false},
		{"tampered body", CallbackSecrets{Current: cur}, ts, sig(cur), []byte(`{"event_id":"evt_2"}`), false},
		{"previous within grace", CallbackSecrets{Current: cur, Previous: prev, PreviousExpiresAt: &later}, ts, sig(prev), body, true},
		{"previous after grace", CallbackSecrets{Current: cur, Previous: prev, PreviousExpiresAt: &earlier}, ts, sig(prev), body, false},
		{"stale timestamp", CallbackSecrets{Current: cur}, strconv.FormatInt(now.Unix()-301, 10), "", body, false},
		{"future timestamp", CallbackSecrets{Current: cur}, strconv.FormatInt(now.Unix()+301, 10), "", body, false},
		{"several v1 values, one matches", CallbackSecrets{Current: cur}, ts, sig("lccb_other") + ", " + sig(cur), body, true},
		{"malformed header", CallbackSecrets{Current: cur}, ts, "t=1,v2=" + SignCallback(cur, ts, body), body, false},
		{"non-hex signature", CallbackSecrets{Current: cur}, ts, "v1=zz", body, false},
		{"missing headers", CallbackSecrets{Current: cur}, "", "", body, false},
		{"malformed timestamp", CallbackSecrets{Current: cur}, "1.5", sig(cur), body, false},
		{"no secret", CallbackSecrets{}, ts, "v1=" + SignCallback("", ts, body), body, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The stale/future cases sign with their own timestamp.
			if c.sig == "" && c.ts != "" {
				c.sig = "v1=" + SignCallback(cur, c.ts, c.body)
			}
			err := VerifyCallbackSignature(c.secrets, c.ts, c.sig, c.body, now)
			if c.ok && err != nil {
				t.Fatalf("err = %v; want nil", err)
			}
			if !c.ok && !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("err = %v; want ErrUnauthenticated", err)
			}
		})
	}
}

func TestNewCallbackSecret(t *testing.T) {
	a, err := NewCallbackSecret()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewCallbackSecret()
	if !strings.HasPrefix(a, CallbackSecretPrefix) || len(a) != len(CallbackSecretPrefix)+43 || a == b {
		t.Fatalf("secrets %q, %q; want distinct lccb_ + 43 base64url chars", a, b)
	}
}
