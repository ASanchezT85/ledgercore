// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"strings"
	"testing"
)

type recordMailer struct{ got []Mail }

func (r *recordMailer) Send(_ context.Context, m Mail) error { r.got = append(r.got, m); return nil }

func TestSMTPMailer(t *testing.T) {
	ctx := context.Background()
	env := map[string]string{}
	secrets := NewIntegrationService(&fakeIntegrationRepo{rows: map[string]string{}}, nil, "live", func(k string) string { return env[k] })
	fallback := &recordMailer{}
	var sent struct{ host, port, user, pass, from, to, msg string }
	m := NewSMTPMailer(secrets, "live", fallback)
	m.deliver = func(_ context.Context, host, port, user, pass, from, to string, msg []byte) error {
		sent.host, sent.port, sent.user, sent.pass, sent.from, sent.to, sent.msg = host, port, user, pass, from, to, string(msg)
		return nil
	}
	mail := Mail{To: "owner@example.com", Subject: "Invitación a LedgerCore", Body: "Hola\nenlace: https://x/y\n"}

	// No host: the fallback gets it, nothing goes out.
	if err := m.Send(ctx, mail); err != nil || len(fallback.got) != 1 || sent.host != "" {
		t.Fatalf("unconfigured: err=%v fallback=%d host=%q", err, len(fallback.got), sent.host)
	}

	env["LEDGERCORE_SMTP_HOST"] = "smtp.gmail.com"
	env["LEDGERCORE_SMTP_PORT"] = "587"
	env["LEDGERCORE_SMTP_FROM"] = "LedgerCore <demo@gmail.com>"
	env["LEDGERCORE_SMTP_USERNAME"] = "demo@gmail.com"
	env["LEDGERCORE_SMTP_PASSWORD"] = "app-password"
	secrets.Invalidate("smtp", "live")
	if err := m.Send(ctx, mail); err != nil {
		t.Fatal(err)
	}
	if sent.host != "smtp.gmail.com" || sent.port != "587" || sent.user != "demo@gmail.com" || sent.pass != "app-password" ||
		sent.from != "demo@gmail.com" || sent.to != "owner@example.com" {
		t.Fatalf("delivery args: %+v", sent)
	}
	for _, want := range []string{"Subject: =?utf-8?q?Invitaci=C3=B3n_a_LedgerCore?=\r\n", "To: <owner@example.com>\r\n",
		"Content-Type: text/plain; charset=utf-8\r\n", "\r\n\r\nHola\r\nenlace: https://x/y\r\n"} {
		if !strings.Contains(sent.msg, want) {
			t.Fatalf("message lacks %q:\n%s", want, sent.msg)
		}
	}
	if len(fallback.got) != 1 {
		t.Fatal("configured SMTP must not use the fallback")
	}

	// Header injection is refused.
	for _, bad := range []Mail{{To: "a@x.com\r\nBcc: b@x.com", Subject: "s"}, {To: "a@x.com", Subject: "s\r\nBcc: b@x.com"}} {
		if err := m.Send(ctx, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}
