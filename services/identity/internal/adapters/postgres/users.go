// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// Audit rows written here carry ids, roles and statuses, never an email, a
// password, a token or a cookie.

// userColsFor lists the user columns qualified by table alias, plus whether
// the user has a confirmed authenticator (read under the caller's RLS context).
func userColsFor(a string) string {
	return a + ".id, " + a + ".tenant_id, " + a + ".email, COALESCE(" + a + ".password_hash, ''), " +
		a + ".role, " + a + ".status, " + a + ".created_at, " + a + ".activated_at, " + a + ".last_login_at, " +
		"EXISTS (SELECT 1 FROM user_totp tf WHERE tf.user_id = " + a + ".id AND tf.confirmed_at IS NOT NULL)"
}

var userCols = userColsFor("users")

func scanUser(row pgx.Row) (domain.User, error) {
	var u domain.User
	var role string
	err := row.Scan(&u.ID, &u.TenantID, &u.Email, &u.PasswordHash, &role, &u.Status, &u.CreatedAt, &u.ActivatedAt, &u.LastLoginAt, &u.TwoFactorEnabled)
	u.Role = domain.Role(role)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.User{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("postgres: scan user: %w", err)
	}
	return u, nil
}

func userActor(id uuid.UUID) string { return "user:" + id.String() }

// ---- Reads ----------------------------------------------------------------

// FindUserByEmail looks a user up by (already normalized) email across every
// tenant: login does not know the tenant yet, so it runs without tenant context.
func (s *Store) FindUserByEmail(ctx context.Context, email string) (domain.User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE email = $1`, email))
}

// GetUser fetches a user of the given tenant.
func (s *Store) GetUser(ctx context.Context, tenantID, id uuid.UUID) (domain.User, error) {
	var u domain.User
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		u, err = scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1`, id))
		return err
	})
	return u, err
}

// ListUsers returns the tenant's users, oldest first.
func (s *Store) ListUsers(ctx context.Context, tenantID uuid.UUID) ([]domain.User, error) {
	var out []domain.User
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+userCols+` FROM users ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			u, err := scanUser(rows)
			if err != nil {
				return err
			}
			out = append(out, u)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list users: %w", err)
	}
	return out, nil
}

// UserByToken returns the user a valid, unused, unexpired token of that kind
// belongs to, without consuming it.
func (s *Store) UserByToken(ctx context.Context, tokenHash []byte, kind string, now time.Time) (domain.User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `
		SELECT `+prefixed("u")+`
		FROM user_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.secret_hash = $1 AND t.kind = $2 AND t.used_at IS NULL AND t.expires_at > $3`,
		tokenHash, kind, now))
	if errors.Is(err, domain.ErrNotFound) {
		return domain.User{}, domain.ErrInvalidToken
	}
	return u, err
}

// prefixed is userCols with every column qualified by alias.
func prefixed(alias string) string { return userColsFor(alias) }

// ---- Invitations ----------------------------------------------------------------

// InviteUser inserts the invited user and the invitation token. If the same
// tenant already has that email as an unaccepted invitation, the token is
// replaced and the role updated (a resend). Any other holder of the email is
// domain.ErrUserEmailTaken.
func (s *Store) InviteUser(ctx context.Context, u domain.User, tokenHash []byte, expiresAt time.Time) (domain.User, error) {
	var out domain.User
	err := pgxutil.WithTenantTx(ctx, s.pool, u.TenantID, func(tx pgx.Tx) error {
		existing, err := scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE email = $1 FOR UPDATE`, u.Email))
		switch {
		case err == nil:
			unaccepted := existing.PasswordHash == "" && (existing.Status == domain.UserStatusInvited || existing.Status == domain.UserStatusDisabled)
			if !unaccepted {
				return domain.ErrUserEmailTaken
			}
			if _, err := tx.Exec(ctx, `UPDATE users SET role = $2, status = 'invited' WHERE id = $1`, existing.ID, string(u.Role)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE user_tokens SET used_at = now() WHERE user_id = $1 AND kind = 'invite' AND used_at IS NULL`, existing.ID); err != nil {
				return err
			}
			out = existing
			out.Role, out.Status = u.Role, domain.UserStatusInvited
		case errors.Is(err, domain.ErrNotFound):
			if _, err := tx.Exec(ctx,
				`INSERT INTO users (id, tenant_id, email, role, status, created_at) VALUES ($1, $2, $3, $4, 'invited', $5)`,
				u.ID, u.TenantID, u.Email, string(u.Role), u.CreatedAt); err != nil {
				if isUnique(err, "users_email_key") {
					return domain.ErrUserEmailTaken // another tenant's user, invisible under RLS
				}
				return err
			}
			out = u
		default:
			return err
		}
		if err := insertToken(ctx, tx, out, domain.TokenKindInvite, tokenHash, expiresAt); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: out.TenantID, Action: "user.invite", ResourceType: "user", ResourceID: out.ID.String(),
			After: map[string]any{"role": out.Role, "status": out.Status},
		})
	})
	if err != nil {
		if errors.Is(err, domain.ErrUserEmailTaken) {
			return domain.User{}, err
		}
		return domain.User{}, fmt.Errorf("postgres: invite user: %w", err)
	}
	return out, nil
}

func insertToken(ctx context.Context, tx pgx.Tx, u domain.User, kind string, hash []byte, expiresAt time.Time) error {
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO user_tokens (id, tenant_id, user_id, kind, secret_hash, expires_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		id, u.TenantID, u.ID, kind, hash, expiresAt)
	return err
}

// consumeToken marks a token used iff it is valid, returning its user id and
// tenant. domain.ErrInvalidToken when it is unknown, used or expired. Runs in
// a system tx: the token's tenant is not known beforehand.
func consumeToken(ctx context.Context, tx pgx.Tx, hash []byte, kind string, now time.Time) (userID, tenantID uuid.UUID, err error) {
	err = tx.QueryRow(ctx, `
		UPDATE user_tokens SET used_at = $3
		WHERE secret_hash = $1 AND kind = $2 AND used_at IS NULL AND expires_at > $3
		RETURNING user_id, tenant_id`, hash, kind, now).Scan(&userID, &tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, uuid.Nil, domain.ErrInvalidToken
	}
	return userID, tenantID, err
}

// AcceptInvitation consumes the invitation token, sets the password and
// activates the user in one transaction.
func (s *Store) AcceptInvitation(ctx context.Context, tokenHash []byte, passwordHash string, now time.Time) (domain.User, error) {
	var out domain.User
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		uid, tid, err := consumeToken(ctx, tx, tokenHash, domain.TokenKindInvite, now)
		if err != nil {
			return err
		}
		out, err = scanUser(tx.QueryRow(ctx, `
			UPDATE users SET password_hash = $2, status = 'active', activated_at = $3
			WHERE id = $1 AND status = 'invited' RETURNING `+userCols, uid, passwordHash, now))
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrInvalidToken // the user was disabled after the invitation went out
		}
		if err != nil {
			return err
		}
		return audit.Record(audit.WithActor(ctx, userActor(uid)), tx, audit.Event{
			TenantID: tid, Action: "user.accept_invitation", ResourceType: "user", ResourceID: uid.String(),
			After: map[string]any{"status": domain.UserStatusActive, "role": out.Role},
		})
	})
	if err != nil {
		if errors.Is(err, domain.ErrInvalidToken) {
			return domain.User{}, err
		}
		return domain.User{}, fmt.Errorf("postgres: accept invitation: %w", err)
	}
	return out, nil
}

// ---- Password reset ----------------------------------------------------------------

// CreateResetToken replaces any pending reset token of the user with a new one.
func (s *Store) CreateResetToken(ctx context.Context, u domain.User, tokenHash []byte, expiresAt time.Time) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, u.TenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE user_tokens SET used_at = now() WHERE user_id = $1 AND kind = 'reset' AND used_at IS NULL`, u.ID); err != nil {
			return err
		}
		if err := insertToken(ctx, tx, u, domain.TokenKindReset, tokenHash, expiresAt); err != nil {
			return err
		}
		return audit.Record(audit.WithActor(ctx, userActor(u.ID)), tx, audit.Event{
			TenantID: u.TenantID, Action: "password.reset_requested", ResourceType: "user", ResourceID: u.ID.String(),
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: create reset token: %w", err)
	}
	return nil
}

// ResetPassword consumes the reset token, sets the password and deletes every
// session of the user, in one transaction.
func (s *Store) ResetPassword(ctx context.Context, tokenHash []byte, passwordHash string, now time.Time) (domain.User, error) {
	var out domain.User
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		uid, tid, err := consumeToken(ctx, tx, tokenHash, domain.TokenKindReset, now)
		if err != nil {
			return err
		}
		out, err = scanUser(tx.QueryRow(ctx, `
			UPDATE users SET password_hash = $2 WHERE id = $1 AND status = 'active' RETURNING `+userCols, uid, passwordHash))
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrInvalidToken
		}
		if err != nil {
			return err
		}
		del, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, uid)
		if err != nil {
			return err
		}
		return audit.Record(audit.WithActor(ctx, userActor(uid)), tx, audit.Event{
			TenantID: tid, Action: "password.reset", ResourceType: "user", ResourceID: uid.String(),
			After: map[string]any{"sessions_revoked": del.RowsAffected()},
		})
	})
	if err != nil {
		if errors.Is(err, domain.ErrInvalidToken) {
			return domain.User{}, err
		}
		return domain.User{}, fmt.Errorf("postgres: reset password: %w", err)
	}
	return out, nil
}

// ---- Role / status ----------------------------------------------------------------

// activeOwnersOtherThan counts the tenant's active owners besides id, locking
// the owner rows so two concurrent demotions cannot both succeed.
func activeOwnersOtherThan(ctx context.Context, tx pgx.Tx, id uuid.UUID) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM users WHERE role = 'owner' AND status = 'active' AND id <> $1 FOR UPDATE`, id)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

// SetUserRole changes a user's role, refusing to demote the last active owner.
func (s *Store) SetUserRole(ctx context.Context, tenantID, id uuid.UUID, role domain.Role) (domain.User, error) {
	var out domain.User
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if before.Role == domain.RoleOwner && role != domain.RoleOwner && before.Status == domain.UserStatusActive {
			if n, err := activeOwnersOtherThan(ctx, tx, id); err != nil {
				return err
			} else if n == 0 {
				return domain.ErrLastOwner
			}
		}
		out, err = scanUser(tx.QueryRow(ctx, `UPDATE users SET role = $2 WHERE id = $1 RETURNING `+userCols, id, string(role)))
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "user.role_change", ResourceType: "user", ResourceID: id.String(),
			Before: map[string]any{"role": before.Role}, After: map[string]any{"role": out.Role},
		})
	})
	return passDomainErr(out, err, "set user role", domain.ErrNotFound, domain.ErrLastOwner)
}

// SetUserStatus enables or disables a user, refusing to disable the last
// active owner. Disabling deletes the user's sessions and pending tokens.
func (s *Store) SetUserStatus(ctx context.Context, tenantID, id uuid.UUID, status string) (domain.User, error) {
	var out domain.User
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if status == domain.UserStatusDisabled && before.Role == domain.RoleOwner && before.Status == domain.UserStatusActive {
			if n, err := activeOwnersOtherThan(ctx, tx, id); err != nil {
				return err
			} else if n == 0 {
				return domain.ErrLastOwner
			}
		}
		out, err = scanUser(tx.QueryRow(ctx, `UPDATE users SET status = $2 WHERE id = $1 RETURNING `+userCols, id, status))
		if err != nil {
			return err
		}
		action := "user.enable"
		if status == domain.UserStatusDisabled {
			action = "user.disable"
			if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE user_tokens SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, id); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: action, ResourceType: "user", ResourceID: id.String(),
			Before: map[string]any{"status": before.Status}, After: map[string]any{"status": out.Status},
		})
	})
	return passDomainErr(out, err, "set user status", domain.ErrNotFound, domain.ErrLastOwner)
}

// passDomainErr returns the sentinel errors unwrapped and wraps the rest.
func passDomainErr(u domain.User, err error, what string, sentinels ...error) (domain.User, error) {
	if err == nil {
		return u, nil
	}
	for _, s := range sentinels {
		if errors.Is(err, s) {
			return domain.User{}, s
		}
	}
	return domain.User{}, fmt.Errorf("postgres: %s: %w", what, err)
}

// ---- Sessions ----------------------------------------------------------------

// CreateSession stores a session, stamps the user's last login and records
// "login.success" (the session secret is never written anywhere readable).
func (s *Store) CreateSession(ctx context.Context, sess domain.Session) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, sess.TenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE expires_at < now() - interval '1 day'`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, tenant_id, user_id, secret_hash, csrf_secret, state, created_at, last_seen_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			sess.ID, sess.TenantID, sess.UserID, sess.SecretHash, sess.CSRFSecret, sess.State, sess.CreatedAt, sess.LastSeenAt, sess.ExpiresAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET last_login_at = $2 WHERE id = $1`, sess.UserID, sess.CreatedAt); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: sess.TenantID, Action: "login.success", ResourceType: "session", ResourceID: sess.ID.String(),
			After: map[string]any{"state": sess.State},
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: create session: %w", err)
	}
	return nil
}

// FindSession resolves a session by the hash of its cookie secret.
func (s *Store) FindSession(ctx context.Context, secretHash []byte) (domain.Session, error) {
	var x domain.Session
	err := s.pool.QueryRow(ctx, `
		SELECT id, tenant_id, user_id, secret_hash, csrf_secret, state, created_at, last_seen_at, expires_at
		FROM sessions WHERE secret_hash = $1`, secretHash,
	).Scan(&x.ID, &x.TenantID, &x.UserID, &x.SecretHash, &x.CSRFSecret, &x.State, &x.CreatedAt, &x.LastSeenAt, &x.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Session{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Session{}, fmt.Errorf("postgres: find session: %w", err)
	}
	return x, nil
}

// TouchSession slides the idle timeout.
func (s *Store) TouchSession(ctx context.Context, id uuid.UUID, now time.Time) error {
	if _, err := s.pool.Exec(ctx, `UPDATE sessions SET last_seen_at = $2 WHERE id = $1`, id, now); err != nil {
		return fmt.Errorf("postgres: touch session: %w", err)
	}
	return nil
}

// ActivateSession promotes a password_verified session (second factor passed).
func (s *Store) ActivateSession(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE sessions SET state = 'active' WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("postgres: activate session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// DeleteSession ends a session and records "logout".
func (s *Store) DeleteSession(ctx context.Context, sess domain.Session) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, sess.TenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM sessions WHERE id = $1`, sess.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: sess.TenantID, Action: "logout", ResourceType: "session", ResourceID: sess.ID.String(),
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: delete session: %w", err)
	}
	return nil
}

// ---- Lockout ----------------------------------------------------------------

// LockedUntil returns the latest still-future locked_until among the keys.
func (s *Store) LockedUntil(ctx context.Context, keys []string, now time.Time) (time.Time, error) {
	var until *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT max(locked_until) FROM login_throttle WHERE key = ANY($1) AND locked_until > $2`, keys, now,
	).Scan(&until)
	if err != nil {
		return time.Time{}, fmt.Errorf("postgres: read lockout: %w", err)
	}
	if until == nil {
		return time.Time{}, nil
	}
	return *until, nil
}

// RecordLoginFailure bumps the account and IP counters (a counter idle for
// longer than domain.LockoutDecay starts over), sets each lock from the new
// count, and audits the failure. Account counters exist for unknown emails
// too, which is what keeps the responses identical.
func (s *Store) RecordLoginFailure(ctx context.Context, f app.LoginFailure, now time.Time) error {
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		for _, c := range []struct {
			scope, key string
			free       int
		}{
			{domain.ThrottleScopeAccount, f.AccountKey, domain.FreeAccountAttempts},
			{domain.ThrottleScopeIP, f.IPKey, domain.FreeIPAttempts},
		} {
			var failures int
			err := tx.QueryRow(ctx, `
				INSERT INTO login_throttle (scope, key, failures, last_failure_at) VALUES ($1, $2, 1, $3)
				ON CONFLICT (scope, key) DO UPDATE SET
				    failures = CASE WHEN login_throttle.last_failure_at < $3 - $4::interval THEN 1 ELSE login_throttle.failures + 1 END,
				    last_failure_at = $3
				RETURNING failures`, c.scope, c.key, now, fmt.Sprintf("%d seconds", int(domain.LockoutDecay.Seconds()))).Scan(&failures)
			if err != nil {
				return err
			}
			if d := domain.LockoutFor(failures, c.free); d > 0 {
				if _, err := tx.Exec(ctx, `UPDATE login_throttle SET locked_until = $3 WHERE scope = $1 AND key = $2`, c.scope, c.key, now.Add(d)); err != nil {
					return err
				}
			}
		}
		actor := "anonymous"
		resource := f.AccountKey[:12] // a prefix of a hash, enough to correlate attempts on one address
		if f.UserID != uuid.Nil {
			actor, resource = userActor(f.UserID), f.UserID.String()
		}
		action := f.Action
		if action == "" {
			action = "login.failed"
		}
		return audit.Record(audit.WithActor(ctx, actor), tx, audit.Event{
			TenantID: f.TenantID, Action: action, ResourceType: "login", ResourceID: resource,
			After: map[string]any{"reason": f.Reason},
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: record login failure: %w", err)
	}
	return nil
}

// ClearAccountThrottle forgets the account counter after a successful login.
func (s *Store) ClearAccountThrottle(ctx context.Context, accountKey string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM login_throttle WHERE scope = 'account' AND key = $1`, accountKey)
	if err != nil {
		return fmt.Errorf("postgres: clear throttle: %w", err)
	}
	return nil
}
