// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"log/slog"
)

// SMS is one text message. Body carries a verification code, so a transport
// must treat it as a secret.
type SMS struct {
	To   string // E.164
	Body string
}

// SMSSender delivers text messages (phone verification, roadmap 7.4).
//
// No real provider is integrated: LogSMS is the only implementation, a
// development convenience that writes the message to the service log, like
// LogMailer does for email until the SMTP transport (7.9).
type SMSSender interface {
	Send(ctx context.Context, m SMS) error
}

// LogSMS "sends" a text by writing it to the log. DEV ONLY: the line contains
// the code.
type LogSMS struct{}

// Send implements SMSSender.
func (LogSMS) Send(_ context.Context, m SMS) error {
	slog.Info("sms (dev log sender; no SMS provider configured)", "to", m.To, "body", m.Body)
	return nil
}
