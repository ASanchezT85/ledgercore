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
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// Audit rows written here carry counts and ids, never a secret or a code.

// GetTOTP returns the user's authenticator (pending or confirmed).
func (s *Store) GetTOTP(ctx context.Context, tenantID, userID uuid.UUID) (domain.TOTP, error) {
	var t domain.TOTP
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var confirmed *time.Time
		err := tx.QueryRow(ctx,
			`SELECT secret_enc, confirmed_at, last_counter FROM user_totp WHERE user_id = $1`, userID,
		).Scan(&t.SecretEnc, &confirmed, &t.LastCounter)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		t.Confirmed = confirmed != nil
		return err
	})
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return domain.TOTP{}, fmt.Errorf("postgres: get totp: %w", err)
	}
	return t, err
}

// InsertPendingTOTP stores a pending enrolment unless the user already has a
// row (pending or confirmed): callers read the row back, so two concurrent
// enrolment requests end up showing the same secret.
func (s *Store) InsertPendingTOTP(ctx context.Context, tenantID, userID uuid.UUID, secretEnc string) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`INSERT INTO user_totp (user_id, tenant_id, secret_enc) VALUES ($1, $2, $3) ON CONFLICT (user_id) DO NOTHING`,
			userID, tenantID, secretEnc)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "2fa.enrollment_started", ResourceType: "user", ResourceID: userID.String(),
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: insert pending totp: %w", err)
	}
	return nil
}

// ConfirmTOTP turns the pending enrolment into the active authenticator,
// records the step of the confirming code and stores the first set of
// recovery codes, in one transaction. domain.ErrNotFound when there is no
// pending enrolment (never started, or already confirmed).
func (s *Store) ConfirmTOTP(ctx context.Context, tenantID, userID uuid.UUID, counter int64, codeHashes [][]byte) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE user_totp SET confirmed_at = now(), last_counter = $2 WHERE user_id = $1 AND confirmed_at IS NULL`, userID, counter)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrNotFound
		}
		if err := replaceRecoveryCodes(ctx, tx, tenantID, userID, codeHashes); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "2fa.enrolled", ResourceType: "user", ResourceID: userID.String(),
			After: map[string]any{"recovery_codes": len(codeHashes)},
		})
	})
	if errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: confirm totp: %w", err)
	}
	return nil
}

func replaceRecoveryCodes(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID, hashes [][]byte) error {
	if _, err := tx.Exec(ctx, `DELETE FROM user_recovery_codes WHERE user_id = $1`, userID); err != nil {
		return err
	}
	for _, h := range hashes {
		id, err := uuid.NewV7()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_recovery_codes (id, tenant_id, user_id, secret_hash) VALUES ($1, $2, $3, $4)`,
			id, tenantID, userID, h); err != nil {
			return err
		}
	}
	return nil
}

// AdvanceTOTPCounter records that the step was used, only if it is newer than
// every step used before: the conditional UPDATE is what makes a code
// single-use even when two requests carry it at once. False means someone got
// there first.
func (s *Store) AdvanceTOTPCounter(ctx context.Context, tenantID, userID uuid.UUID, counter int64, action string) (bool, error) {
	ok := false
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE user_totp SET last_counter = $2 WHERE user_id = $1 AND confirmed_at IS NOT NULL AND last_counter < $2`, userID, counter)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		ok = true
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: action, ResourceType: "user", ResourceID: userID.String(),
		})
	})
	if err != nil {
		return false, fmt.Errorf("postgres: advance totp counter: %w", err)
	}
	return ok, nil
}

// UseRecoveryCode consumes one unused code by its hash and reports how many
// remain. False when the code is unknown or already used.
func (s *Store) UseRecoveryCode(ctx context.Context, tenantID, userID uuid.UUID, hash []byte) (remaining int, ok bool, err error) {
	err = pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE user_recovery_codes SET used_at = now() WHERE user_id = $1 AND secret_hash = $2 AND used_at IS NULL`, userID, hash)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		ok = true
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM user_recovery_codes WHERE user_id = $1 AND used_at IS NULL`, userID).Scan(&remaining); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "2fa.recovery_used", ResourceType: "user", ResourceID: userID.String(),
			After: map[string]any{"remaining": remaining},
		})
	})
	if err != nil {
		return 0, false, fmt.Errorf("postgres: use recovery code: %w", err)
	}
	return remaining, ok, nil
}

// ReplaceRecoveryCodes swaps every recovery code of the user for a new set.
func (s *Store) ReplaceRecoveryCodes(ctx context.Context, tenantID, userID uuid.UUID, hashes [][]byte) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		if err := replaceRecoveryCodes(ctx, tx, tenantID, userID, hashes); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "2fa.recovery_regenerated", ResourceType: "user", ResourceID: userID.String(),
			After: map[string]any{"recovery_codes": len(hashes)},
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: replace recovery codes: %w", err)
	}
	return nil
}

// CountRecoveryCodes returns how many unused recovery codes the user has.
func (s *Store) CountRecoveryCodes(ctx context.Context, tenantID, userID uuid.UUID) (int, error) {
	var n int
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM user_recovery_codes WHERE user_id = $1 AND used_at IS NULL`, userID).Scan(&n)
	})
	if err != nil {
		return 0, fmt.Errorf("postgres: count recovery codes: %w", err)
	}
	return n, nil
}

// ResetTwoFactor removes the user's authenticator and recovery codes and ends
// every session of theirs, so the next login has to enrol again. The audit row
// carries the actor (the owner or admin who did it).
func (s *Store) ResetTwoFactor(ctx context.Context, tenantID, userID uuid.UUID) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM user_recovery_codes WHERE user_id = $1`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_passkeys WHERE user_id = $1`, userID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM user_totp WHERE user_id = $1`, userID)
		if err != nil {
			return err
		}
		del, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "2fa.reset", ResourceType: "user", ResourceID: userID.String(),
			After: map[string]any{"had_authenticator": tag.RowsAffected() > 0, "sessions_revoked": del.RowsAffected()},
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: reset two-factor: %w", err)
	}
	return nil
}
