// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// Passkeys (WebAuthn) are a second 2FA method next to TOTP (roadmap D2): same
// lockout, same session rules, usable at login and for the step-up of ADR-030.
// TOTP stays the mandatory baseline (enrolment, recovery codes); a passkey is
// added from an active session by proving a fresh TOTP code.

// MaxPasskeys is how many live passkeys one user may hold.
const MaxPasskeys = 10

// ErrNoPasskey: the user has no passkey to assert with.
var ErrNoPasskey = errors.New("no passkey is registered")

// PasskeyRepository persists passkeys and the short-lived ceremonies. The
// mutating methods audit themselves (ids and names only, never a credential).
type PasskeyRepository interface {
	ListPasskeys(ctx context.Context, tenantID, userID uuid.UUID) ([]domain.Passkey, error)
	SaveCeremony(ctx context.Context, tenantID, userID uuid.UUID, kind string, data []byte, expires time.Time) (uuid.UUID, error)
	// TakeCeremony deletes and returns a live ceremony (domain.ErrNotFound otherwise).
	TakeCeremony(ctx context.Context, tenantID, userID, id uuid.UUID, kind string) ([]byte, error)
	AddPasskey(ctx context.Context, tenantID, userID uuid.UUID, credentialID, credential []byte, name string) (domain.Passkey, error)
	RevokePasskey(ctx context.Context, tenantID, userID, id uuid.UUID) error
	TouchPasskey(ctx context.Context, tenantID, userID uuid.UUID, credentialID, credential []byte, action string) error
}

// WithPasskeys enables passkeys; wa carries the relying party id and origins.
func (a *AuthService) WithPasskeys(repo PasskeyRepository, wa *webauthn.WebAuthn) *AuthService {
	a.pk, a.wa = repo, wa
	return a
}

// PasskeyAssertion is the browser's answer to a challenge from BeginPasskeyAssertion.
type PasskeyAssertion struct {
	ChallengeID uuid.UUID
	Credential  []byte // PublicKeyCredential.toJSON()
}

// waUser adapts a console user to the library.
type waUser struct {
	u     domain.User
	creds []webauthn.Credential
}

func (w waUser) WebAuthnID() []byte                         { return w.u.ID[:] }
func (w waUser) WebAuthnName() string                       { return w.u.Email }
func (w waUser) WebAuthnDisplayName() string                { return w.u.Email }
func (w waUser) WebAuthnCredentials() []webauthn.Credential { return w.creds }

func (a *AuthService) passkeyUser(ctx context.Context, u domain.User) (waUser, []domain.Passkey, error) {
	if a.pk == nil {
		return waUser{}, nil, ErrNoPasskey
	}
	list, err := a.pk.ListPasskeys(ctx, u.TenantID, u.ID)
	if err != nil {
		return waUser{}, nil, err
	}
	wu := waUser{u: u}
	for _, p := range list {
		var c webauthn.Credential
		if err := json.Unmarshal(p.Credential, &c); err != nil {
			return waUser{}, nil, fmt.Errorf("app: decode passkey %s: %w", p.ID, err)
		}
		wu.creds = append(wu.creds, c)
	}
	return wu, list, nil
}

// ListPasskeys returns the user's live passkeys.
func (a *AuthService) ListPasskeys(ctx context.Context, au Authenticated) ([]domain.Passkey, error) {
	if a.pk == nil {
		return nil, nil
	}
	return a.pk.ListPasskeys(ctx, au.User.TenantID, au.User.ID)
}

func (a *AuthService) saveCeremony(ctx context.Context, u domain.User, kind string, sd *webauthn.SessionData) (uuid.UUID, error) {
	raw, err := json.Marshal(sd)
	if err != nil {
		return uuid.Nil, err
	}
	return a.pk.SaveCeremony(ctx, u.TenantID, u.ID, kind, raw, a.now().Add(domain.PasskeyCeremonyTTL))
}

// BeginPasskeyRegistration starts adding a passkey. It needs an active session
// and a fresh TOTP code: a stolen session alone cannot plant a second factor.
func (a *AuthService) BeginPasskeyRegistration(ctx context.Context, au Authenticated, code, ip string) (uuid.UUID, *protocol.CredentialCreation, error) {
	u := au.User
	ctx = userCtx(ctx, u.ID)
	if a.pk == nil {
		return uuid.Nil, nil, ErrNoPasskey
	}
	if au.Session.State != domain.SessionActive {
		return uuid.Nil, nil, ErrWrongSessionState
	}
	if !u.TwoFactorEnabled {
		return uuid.Nil, nil, ErrNoAuthenticator
	}
	if err := a.checkSecondFactorLock(ctx, u, ip); err != nil {
		return uuid.Nil, nil, err
	}
	ok, err := a.verifyTOTP(ctx, u, code, "2fa.verified")
	if err != nil {
		return uuid.Nil, nil, err
	}
	if !ok {
		return uuid.Nil, nil, a.failSecondFactor(ctx, u, ip, "bad_totp")
	}
	wu, _, err := a.passkeyUser(ctx, u)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if len(wu.creds) >= MaxPasskeys {
		return uuid.Nil, nil, ValidationError{Msg: fmt.Sprintf("a user can hold at most %d passkeys; revoke one first", MaxPasskeys)}
	}
	var exclude []protocol.CredentialDescriptor
	for _, c := range wu.creds {
		exclude = append(exclude, c.Descriptor())
	}
	creation, sd, err := a.wa.BeginRegistration(wu,
		webauthn.WithExclusions(exclude),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementPreferred, UserVerification: protocol.VerificationPreferred,
		}))
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("app: begin passkey registration: %w", err)
	}
	id, err := a.saveCeremony(ctx, u, domain.CeremonyRegistration, sd)
	return id, creation, err
}

// FinishPasskeyRegistration verifies the authenticator's attestation and stores
// the passkey under name.
func (a *AuthService) FinishPasskeyRegistration(ctx context.Context, au Authenticated, challenge uuid.UUID, name string, credential []byte) (domain.Passkey, error) {
	u := au.User
	ctx = userCtx(ctx, u.ID)
	if a.pk == nil {
		return domain.Passkey{}, ErrNoPasskey
	}
	if au.Session.State != domain.SessionActive {
		return domain.Passkey{}, ErrWrongSessionState
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Passkey"
	}
	if utf8.RuneCountInString(name) > 64 {
		return domain.Passkey{}, ValidationError{Msg: "name is at most 64 characters"}
	}
	bad := ValidationError{Msg: "the passkey could not be verified; start again"}
	raw, err := a.pk.TakeCeremony(ctx, u.TenantID, u.ID, challenge, domain.CeremonyRegistration)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Passkey{}, bad
	}
	if err != nil {
		return domain.Passkey{}, err
	}
	var sd webauthn.SessionData
	if err := json.Unmarshal(raw, &sd); err != nil {
		return domain.Passkey{}, err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(credential)
	if err != nil {
		return domain.Passkey{}, bad
	}
	wu, _, err := a.passkeyUser(ctx, u)
	if err != nil {
		return domain.Passkey{}, err
	}
	cred, err := a.wa.CreateCredential(wu, sd, parsed)
	if err != nil {
		return domain.Passkey{}, bad
	}
	stored, err := json.Marshal(cred)
	if err != nil {
		return domain.Passkey{}, err
	}
	return a.pk.AddPasskey(ctx, u.TenantID, u.ID, cred.ID, stored, name)
}

// RevokePasskey removes one of the user's passkeys (domain.ErrNotFound if it
// is not theirs). TOTP and recovery codes remain, so this cannot lock anyone out.
func (a *AuthService) RevokePasskey(ctx context.Context, au Authenticated, id uuid.UUID) error {
	if a.pk == nil {
		return domain.ErrNotFound
	}
	return a.pk.RevokePasskey(userCtx(ctx, au.User.ID), au.User.TenantID, au.User.ID, id)
}

// BeginPasskeyAssertion issues a challenge for the user's passkeys, for the
// second factor at login (password_verified session) or for a step-up (active).
func (a *AuthService) BeginPasskeyAssertion(ctx context.Context, au Authenticated) (uuid.UUID, *protocol.CredentialAssertion, error) {
	u := au.User
	ctx = userCtx(ctx, u.ID)
	wu, _, err := a.passkeyUser(ctx, u)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if len(wu.creds) == 0 {
		return uuid.Nil, nil, ErrNoPasskey
	}
	assertion, sd, err := a.wa.BeginLogin(wu, webauthn.WithUserVerification(protocol.VerificationPreferred))
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("app: begin passkey assertion: %w", err)
	}
	id, err := a.saveCeremony(ctx, u, domain.CeremonyAssertion, sd)
	return id, assertion, err
}

// verifyPasskey checks an assertion and, when it holds, stores the new sign
// counter and audits action. A signature counter that went backwards (a cloned
// authenticator) is refused.
func (a *AuthService) verifyPasskey(ctx context.Context, u domain.User, as *PasskeyAssertion, action string) (bool, error) {
	if a.pk == nil {
		return false, ErrNoPasskey
	}
	raw, err := a.pk.TakeCeremony(ctx, u.TenantID, u.ID, as.ChallengeID, domain.CeremonyAssertion)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var sd webauthn.SessionData
	if err := json.Unmarshal(raw, &sd); err != nil {
		return false, err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(as.Credential)
	if err != nil {
		return false, nil
	}
	wu, _, err := a.passkeyUser(ctx, u)
	if err != nil {
		return false, err
	}
	cred, err := a.wa.ValidateLogin(wu, sd, parsed)
	if err != nil || cred.Authenticator.CloneWarning {
		return false, nil
	}
	stored, err := json.Marshal(cred)
	if err != nil {
		return false, err
	}
	if err := a.pk.TouchPasskey(ctx, u.TenantID, u.ID, cred.ID, stored, action); err != nil {
		if errors.Is(err, domain.ErrNotFound) { // revoked while the ceremony was open
			return false, nil
		}
		return false, err
	}
	return true, nil
}
