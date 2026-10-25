// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

// Mail is one transactional message. Body is plain text and carries the
// one-time link, so a Mailer must treat it as a secret.
type Mail struct {
	To      string
	Subject string
	Body    string
}

// Mailer delivers transactional email (invitations, password resets).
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

// SMTPTimeout bounds one whole delivery (dial, STARTTLS, auth, data).
const SMTPTimeout = 20 * time.Second

// SMTPMailer delivers through the "smtp" integration (7.9): host, port, from
// and the optional username/password are resolved on every Send, so a rotation
// in the back office applies within the resolver's cache TTL. While no host is
// configured it hands the mail to Fallback (LogMailer in dev).
//
// Gmail: host smtp.gmail.com, port 587, username the address, password an app
// password. The server must offer STARTTLS; credentials are never sent in clear.
type SMTPMailer struct {
	Secrets     *IntegrationService
	Environment string
	Fallback    Mailer
	// deliver is the transport; tests replace it.
	deliver func(ctx context.Context, host, port, user, pass, from, to string, msg []byte) error
}

// NewSMTPMailer wires the mailer to the integration secrets of one environment.
func NewSMTPMailer(secrets *IntegrationService, environment string, fallback Mailer) *SMTPMailer {
	return &SMTPMailer{Secrets: secrets, Environment: environment, Fallback: fallback, deliver: smtpDeliver}
}

// Send implements Mailer.
func (s *SMTPMailer) Send(ctx context.Context, m Mail) error {
	cfg := map[string]string{}
	for _, k := range []string{"host", "port", "from", "username", "password"} {
		v, _, _, err := s.Secrets.Resolve(ctx, "smtp", s.Environment, k)
		if err != nil {
			return fmt.Errorf("resolve smtp %s: %w", k, err)
		}
		cfg[k] = v
	}
	if cfg["host"] == "" {
		return s.Fallback.Send(ctx, m)
	}
	if cfg["port"] == "" || cfg["from"] == "" {
		return errors.New("smtp integration is incomplete: port and from are required with host")
	}
	from, err := mail.ParseAddress(cfg["from"])
	if err != nil {
		return fmt.Errorf("smtp from: %w", err)
	}
	to, err := mail.ParseAddress(m.To)
	if err != nil {
		return fmt.Errorf("mail to: %w", err)
	}
	if strings.ContainsAny(m.Subject, "\r\n") {
		return errors.New("mail subject must be one line")
	}
	msg := "From: " + from.String() + "\r\n" +
		"To: " + to.String() + "\r\n" +
		"Subject: " + mime.QEncoding.Encode("utf-8", m.Subject) + "\r\n" +
		"Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\n" +
		strings.ReplaceAll(strings.ReplaceAll(m.Body, "\r\n", "\n"), "\n", "\r\n")
	if err := s.deliver(ctx, cfg["host"], cfg["port"], cfg["username"], cfg["password"], from.Address, to.Address, []byte(msg)); err != nil {
		return fmt.Errorf("smtp send: %w", err)
	}
	return nil
}

// smtpDeliver is net/smtp.SendMail with a deadline: STARTTLS when offered,
// required before AUTH (smtp.PlainAuth refuses a clear channel off localhost).
func smtpDeliver(ctx context.Context, host, port, user, pass, from, to string, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, SMTPTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if user != "" {
		if err := c.Auth(smtp.PlainAuth("", user, pass, host)); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
