// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

// Roadmap 7.3: TOTP is mandatory for console users. Login opens a
// password_verified session; the user either enrols an authenticator (first
// time, the only thing that session may do) or proves one (a TOTP code, or one
// of ten single-use recovery codes), and only then does the session turn
// active. Wrong codes feed the same progressive lockout as wrong passwords.

var (
	// ErrInvalidCode: the TOTP or recovery code did not check out. Deliberately
	// says nothing about which part was wrong.
	ErrInvalidCode = errors.New("invalid code")
	// ErrTwoFactorEnabled: the user already has a confirmed authenticator.
	ErrTwoFactorEnabled = errors.New("two-factor authentication is already enabled")
	// ErrNoAuthenticator: there is nothing to verify against; enrol first.
	ErrNoAuthenticator = errors.New("no authenticator is enrolled")
	// ErrWrongSessionState: the call does not fit the session's state.
	ErrWrongSessionState = errors.New("the session is not in the right state for this")
)

// TwoFactorRepository persists authenticators and recovery codes. Every
// mutating method audits itself in its own transaction (no secrets, no codes).
type TwoFactorRepository interface {
	GetTOTP(ctx context.Context, tenantID, userID uuid.UUID) (domain.TOTP, error)
	// InsertPendingTOTP is a no-op when the user already has a row.
	InsertPendingTOTP(ctx context.Context, tenantID, userID uuid.UUID, secretEnc string) error
	// ConfirmTOTP activates the pending enrolment (domain.ErrNotFound if none)
	// and stores the recovery code hashes.
	ConfirmTOTP(ctx context.Context, tenantID, userID uuid.UUID, counter int64, codeHashes [][]byte) error
	// AdvanceTOTPCounter returns false when the step is not newer than the last
	// one used; on success it writes an audit row with action.
	AdvanceTOTPCounter(ctx context.Context, tenantID, userID uuid.UUID, counter int64, action string) (bool, error)
	UseRecoveryCode(ctx context.Context, tenantID, userID uuid.UUID, hash []byte) (remaining int, ok bool, err error)
	ReplaceRecoveryCodes(ctx context.Context, tenantID, userID uuid.UUID, hashes [][]byte) error
	CountRecoveryCodes(ctx context.Context, tenantID, userID uuid.UUID) (int, error)
	ResetTwoFactor(ctx context.Context, tenantID, userID uuid.UUID) error
}

// AlwaysSecondFactor is the production policy: every user needs a second factor.
type AlwaysSecondFactor struct{}

// Required implements SecondFactor.
func (AlwaysSecondFactor) Required(context.Context, domain.User) bool { return true }

// TOTPIssuer is the name authenticator apps show next to the account.
const TOTPIssuer = "LedgerCore"

// plainPrefix marks a secret stored without encryption: only possible when the
// service runs without LEDGERCORE_MASTER_KEY (dev; sandbox-public refuses to
// start without it), exactly like the signing keys.
const plainPrefix = "plain:v1:"

// WithTwoFactor installs the TOTP policy: every user needs a second factor, and
// secrets are sealed with c (nil only in dev, see plainPrefix).
func (a *AuthService) WithTwoFactor(repo TwoFactorRepository, c *keycrypt.Cipher) *AuthService {
	a.tf, a.box, a.second = repo, c, AlwaysSecondFactor{}
	return a
}

func totpKID(userID uuid.UUID) string { return "totp:" + userID.String() }

func (a *AuthService) sealSecret(userID uuid.UUID, secretB32 string) (string, error) {
	if a.box == nil {
		return plainPrefix + secretB32, nil
	}
	return a.box.Encrypt(secretB32, totpKID(userID))
}

func (a *AuthService) openSecret(userID uuid.UUID, stored string) (string, []byte, error) {
	var b32 string
	switch {
	case keycrypt.IsEncrypted(stored):
		var err error
		if b32, err = a.box.Decrypt(stored, totpKID(userID)); err != nil {
			return "", nil, err
		}
	case strings.HasPrefix(stored, plainPrefix):
		b32 = strings.TrimPrefix(stored, plainPrefix)
	default:
		return "", nil, errors.New("app: unrecognized stored TOTP secret")
	}
	raw, err := domain.DecodeTOTPSecret(b32)
	if err != nil {
		return "", nil, fmt.Errorf("app: decode TOTP secret: %w", err)
	}
	return b32, raw, nil
}

// checkSecondFactorLock refuses while the account or the IP is locked out.
func (a *AuthService) checkSecondFactorLock(ctx context.Context, u domain.User, ip string) error {
	now := a.now()
	until, err := a.repo.LockedUntil(ctx, []string{
		domain.ThrottleKey(domain.ThrottleScopeAccount, u.Email), domain.ThrottleKey(domain.ThrottleScopeIP, ip),
	}, now)
	if err != nil {
		return fmt.Errorf("app: check lockout: %w", err)
	}
	if !until.IsZero() {
		return LockedOutError{RetryAfter: until.Sub(now)}
	}
	return nil
}

// failSecondFactor counts a wrong code against the account and the IP and audits it.
func (a *AuthService) failSecondFactor(ctx context.Context, u domain.User, ip, reason string) error {
	if err := a.repo.RecordLoginFailure(ctx, LoginFailure{
		AccountKey: domain.ThrottleKey(domain.ThrottleScopeAccount, u.Email),
		IPKey:      domain.ThrottleKey(domain.ThrottleScopeIP, ip),
		TenantID:   u.TenantID, UserID: u.ID, Action: "2fa.failed", Reason: reason,
	}, a.now()); err != nil {
		return fmt.Errorf("app: record second-factor failure: %w", err)
	}
	return ErrInvalidCode
}

// verifyTOTP checks a code against the user's confirmed authenticator and, when
// it matches, spends its time step and audits action.
func (a *AuthService) verifyTOTP(ctx context.Context, u domain.User, code, action string) (bool, error) {
	t, err := a.tf.GetTOTP(ctx, u.TenantID, u.ID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && !t.Confirmed) {
		return false, ErrNoAuthenticator
	}
	if err != nil {
		return false, err
	}
	_, secret, err := a.openSecret(u.ID, t.SecretEnc)
	if err != nil {
		return false, err
	}
	counter, ok := domain.VerifyTOTP(secret, domain.NormalizeTOTPCode(code), a.now(), t.LastCounter)
	if !ok {
		return false, nil
	}
	return a.tf.AdvanceTOTPCounter(ctx, u.TenantID, u.ID, counter, action)
}

// TwoFactorStatus is what the console needs to pick the right screen.
type TwoFactorStatus struct {
	Enabled                bool
	RecoveryCodesRemaining int
	Passkeys               int
}

// TwoFactorStatus reports whether the user has an authenticator and how many
// recovery codes are left.
func (a *AuthService) TwoFactorStatus(ctx context.Context, au Authenticated) (TwoFactorStatus, error) {
	if !au.User.TwoFactorEnabled {
		return TwoFactorStatus{}, nil
	}
	n, err := a.tf.CountRecoveryCodes(ctx, au.User.TenantID, au.User.ID)
	if err != nil {
		return TwoFactorStatus{}, err
	}
	keys, err := a.ListPasskeys(ctx, au)
	if err != nil {
		return TwoFactorStatus{}, err
	}
	return TwoFactorStatus{Enabled: true, RecoveryCodesRemaining: n, Passkeys: len(keys)}, nil
}

// Enrollment is what the console renders as a QR code (URI) and as text (Secret).
type Enrollment struct {
	Secret string
	URI    string
}

// StartEnrollment returns the user's pending authenticator, creating it only if
// there is none: asking again shows the same secret, so a QR already scanned
// stays valid. ErrTwoFactorEnabled when the user is already enrolled.
func (a *AuthService) StartEnrollment(ctx context.Context, au Authenticated) (Enrollment, error) {
	u := au.User
	ctx = userCtx(ctx, u.ID)
	t, err := a.tf.GetTOTP(ctx, u.TenantID, u.ID)
	if errors.Is(err, domain.ErrNotFound) {
		if err := a.createPendingTOTP(ctx, u); err != nil {
			return Enrollment{}, err
		}
		// Re-read: if a concurrent request won the insert, both show its secret.
		t, err = a.tf.GetTOTP(ctx, u.TenantID, u.ID)
	}
	if err != nil {
		return Enrollment{}, err
	}
	if t.Confirmed {
		return Enrollment{}, ErrTwoFactorEnabled
	}
	b32, _, err := a.openSecret(u.ID, t.SecretEnc)
	if err != nil {
		return Enrollment{}, err
	}
	return Enrollment{Secret: b32, URI: domain.ProvisioningURI(TOTPIssuer, u.Email, b32)}, nil
}

func (a *AuthService) createPendingTOTP(ctx context.Context, u domain.User) error {
	raw, err := domain.NewTOTPSecret()
	if err != nil {
		return err
	}
	sealed, err := a.sealSecret(u.ID, domain.EncodeTOTPSecret(raw))
	if err != nil {
		return err
	}
	return a.tf.InsertPendingTOTP(ctx, u.TenantID, u.ID, sealed)
}

// ConfirmEnrollment activates the pending authenticator once the user proves
// the app shows the right codes, opens the session if it was waiting, and
// returns the recovery codes (the only time they exist in plaintext).
func (a *AuthService) ConfirmEnrollment(ctx context.Context, au Authenticated, code, ip string) ([]string, error) {
	u := au.User
	ctx = userCtx(ctx, u.ID)
	if err := a.checkSecondFactorLock(ctx, u, ip); err != nil {
		return nil, err
	}
	t, err := a.tf.GetTOTP(ctx, u.TenantID, u.ID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, ErrNoAuthenticator
	}
	if err != nil {
		return nil, err
	}
	if t.Confirmed {
		return nil, ErrTwoFactorEnabled
	}
	_, secret, err := a.openSecret(u.ID, t.SecretEnc)
	if err != nil {
		return nil, err
	}
	counter, ok := domain.VerifyTOTP(secret, domain.NormalizeTOTPCode(code), a.now(), 0)
	if !ok {
		return nil, a.failSecondFactor(ctx, u, ip, "bad_totp")
	}
	plain, hashes, err := domain.NewRecoveryCodes()
	if err != nil {
		return nil, err
	}
	if err := a.tf.ConfirmTOTP(ctx, u.TenantID, u.ID, counter, hashes); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, ErrTwoFactorEnabled // a concurrent confirm won
		}
		return nil, err
	}
	if au.Session.State == domain.SessionPasswordVerified {
		if err := a.CompleteSecondFactor(ctx, au.Session.ID); err != nil {
			return nil, err
		}
	}
	a.clearAccountThrottle(ctx, u)
	if a.advancer != nil {
		if err := a.advancer.Advance(ctx, u.TenantID); err != nil {
			slog.Error("advance account after enrolment", "tenant_id", u.TenantID, "error", err)
		}
	}
	return plain, nil
}

// SecondFactorInput carries exactly one of a TOTP code, a recovery code or a
// passkey assertion.
type SecondFactorInput struct {
	Code         string
	RecoveryCode string
	Passkey      *PasskeyAssertion
}

// VerifySecondFactor checks a TOTP code (±1 step, never the same step twice) or
// a recovery code (each works once) and turns a password_verified session
// active. recoveryRemaining is -1 unless a recovery code was used.
func (a *AuthService) VerifySecondFactor(ctx context.Context, au Authenticated, in SecondFactorInput, ip string) (recoveryRemaining int, err error) {
	u := au.User
	ctx = userCtx(ctx, u.ID)
	if au.Session.State != domain.SessionPasswordVerified {
		return -1, ErrWrongSessionState
	}
	if !u.TwoFactorEnabled {
		return -1, ErrNoAuthenticator
	}
	if err := a.checkSecondFactorLock(ctx, u, ip); err != nil {
		return -1, err
	}
	recoveryRemaining = -1
	if in.RecoveryCode != "" {
		remaining, ok, err := a.tf.UseRecoveryCode(ctx, u.TenantID, u.ID, domain.HashRecoveryCode(in.RecoveryCode))
		if err != nil {
			return -1, err
		}
		if !ok {
			return -1, a.failSecondFactor(ctx, u, ip, "bad_recovery_code")
		}
		recoveryRemaining = remaining
	} else if err := a.checkFactor(ctx, u, in, "2fa.verified", ip); err != nil {
		return -1, err
	}
	if err := a.CompleteSecondFactor(ctx, au.Session.ID); err != nil {
		return -1, err
	}
	a.clearAccountThrottle(ctx, u)
	return recoveryRemaining, nil
}

// checkFactor verifies the passkey assertion or the TOTP code in in, counting a
// failure against the lockout. action is audited on success.
func (a *AuthService) checkFactor(ctx context.Context, u domain.User, in SecondFactorInput, action, ip string) error {
	var ok bool
	var err error
	reason := "bad_totp"
	if in.Passkey != nil {
		ok, err = a.verifyPasskey(ctx, u, in.Passkey, action)
		reason = "bad_passkey"
	} else {
		ok, err = a.verifyTOTP(ctx, u, in.Code, action)
	}
	if err != nil {
		return err
	}
	if !ok {
		return a.failSecondFactor(ctx, u, ip, reason)
	}
	return nil
}

// RegenerateRecoveryCodes replaces the user's recovery codes after a fresh TOTP
// code proves they still hold the authenticator.
func (a *AuthService) RegenerateRecoveryCodes(ctx context.Context, au Authenticated, code, ip string) ([]string, error) {
	u := au.User
	ctx = userCtx(ctx, u.ID)
	if err := a.checkSecondFactorLock(ctx, u, ip); err != nil {
		return nil, err
	}
	ok, err := a.verifyTOTP(ctx, u, code, "2fa.verified")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, a.failSecondFactor(ctx, u, ip, "bad_totp")
	}
	plain, hashes, err := domain.NewRecoveryCodes()
	if err != nil {
		return nil, err
	}
	if err := a.tf.ReplaceRecoveryCodes(ctx, u.TenantID, u.ID, hashes); err != nil {
		return nil, err
	}
	return plain, nil
}

// StepUp proves a fresh TOTP code from an active session and returns a token
// that carries the elevation ledger-core asks for before a write over a
// ledger's threshold (ADR-030). Same lock, counters and single-use steps as
// the login factor (a passkey assertion works too); recovery codes are not accepted, they exist to get back
// in, not to move money. Audited as 2fa.step_up (2fa.failed on a wrong code).
func (a *AuthService) StepUp(ctx context.Context, au Authenticated, in SecondFactorInput, ip string) (IssuedToken, error) {
	u := au.User
	ctx = userCtx(ctx, u.ID)
	if au.Session.State != domain.SessionActive {
		return IssuedToken{}, ErrWrongSessionState
	}
	if !u.TwoFactorEnabled {
		return IssuedToken{}, ErrNoAuthenticator
	}
	if err := a.checkSecondFactorLock(ctx, u, ip); err != nil {
		return IssuedToken{}, err
	}
	in.RecoveryCode = ""
	if err := a.checkFactor(ctx, u, in, "2fa.step_up", ip); err != nil {
		return IssuedToken{}, err
	}
	a.clearAccountThrottle(ctx, u)
	return a.issuer.IssueStepUp("user:"+u.ID.String(), au.Tenant.ID, au.Environment(), u.Role.Scopes())
}

// ResetTwoFactor removes another user's authenticator (lost phone and lost
// recovery codes) so they enrol again at their next login; it also ends their
// sessions. Owners reset anyone, admins operators/viewers/auditors; nobody
// resets themselves, which would let a stolen session strip the second factor.
func (a *AuthService) ResetTwoFactor(ctx context.Context, actor domain.User, id uuid.UUID) error {
	if id == actor.ID {
		return ErrForbidden
	}
	target, err := a.repo.GetUser(ctx, actor.TenantID, id)
	if err != nil {
		return err
	}
	if !actor.Role.CanAssign(target.Role) {
		return ErrForbidden
	}
	return a.tf.ResetTwoFactor(userCtx(ctx, actor.ID), actor.TenantID, id)
}

func (a *AuthService) clearAccountThrottle(ctx context.Context, u domain.User) {
	if err := a.repo.ClearAccountThrottle(ctx, domain.ThrottleKey(domain.ThrottleScopeAccount, u.Email)); err != nil {
		slog.Warn("clear account throttle", "error", err)
	}
}
