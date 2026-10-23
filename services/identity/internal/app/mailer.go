// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"log/slog"
)

// Mail is one transactional message. Body is plain text and carries the
// one-time link, so a Mailer must treat it as a secret.
type Mail struct {
	To      string
	Subject string
	Body    string
}

// Mailer delivers transactional email (invitations, password resets).
//
// The real SMTP transport arrives with roadmap 7.9; until then LogMailer is
// the only implementation, which is a development convenience: with it the
// operator reads the one-time links from the service log.
type Mailer interface {
	Send(ctx context.Context, m Mail) error
}

// LogMailer "sends" mail by writing it to the log. DEV ONLY: the log line
// contains the one-time link.
type LogMailer struct{}

// Send implements Mailer.
func (LogMailer) Send(_ context.Context, m Mail) error {
	slog.Info("mail (dev log mailer; no SMTP configured)", "to", m.To, "subject", m.Subject, "body", m.Body)
	return nil
}
