// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/go-webauthn/webauthn/webauthn"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/geoip"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

// ErrForbidden: the caller is authenticated but their role does not allow the
// action. The HTTP adapter maps it to 403.
var ErrForbidden = errors.New("forbidden")

// LockedOutError is returned (before any password is checked) while the
// account or the caller's IP is in a lockout wait. It never says which of the
// two, nor whether the account exists.
type LockedOutError struct{ RetryAfter time.Duration }

func (e LockedOutError) Error() string { return "too many attempts" }

// ---- Ports ------------------------------------------------------------------

// LoginFailure is what the store needs to count one wrong password and audit it.
type LoginFailure struct {
	AccountKey string // domain.ThrottleKey(account, email)
	IPKey      string // domain.ThrottleKey(ip, ip)
	TenantID   uuid.UUID
	UserID     uuid.UUID // zero when the account does not exist
	Reason     string    // "bad_password" (also used for unknown, invited, disabled); "bad_totp", "bad_recovery_code"
	Action     string    // audit action; empty means "login.failed"
}

// AuthRepository persists users, one-time tokens, sessions and lockout
// counters. Every mutating method records its own audit row in the same
// transaction (never with a secret in it).
type AuthRepository interface {
	// InviteUser inserts an invited user plus its invitation token, or, when
	// the same tenant already has that email still invited, replaces the
	// token (a resend). Any other existing owner of the email is
	// domain.ErrUserEmailTaken.
	InviteUser(ctx context.Context, u domain.User, tokenHash []byte, expiresAt time.Time) (domain.User, error)
	FindUserByEmail(ctx context.Context, email string) (domain.User, error)
	// UserByToken returns the user a still-valid one-time token of that kind
	// belongs to, without consuming it. domain.ErrInvalidToken otherwise.
	UserByToken(ctx context.Context, tokenHash []byte, kind string, now time.Time) (domain.User, error)
	GetUser(ctx context.Context, tenantID, id uuid.UUID) (domain.User, error)
	ListUsers(ctx context.Context, tenantID uuid.UUID) ([]domain.User, error)
	// AcceptInvitation atomically consumes the token, sets the password and
	// activates the user. domain.ErrInvalidToken when it is unknown, used or expired.
	AcceptInvitation(ctx context.Context, tokenHash []byte, passwordHash string, now time.Time) (domain.User, error)
	CreateResetToken(ctx context.Context, u domain.User, tokenHash []byte, expiresAt time.Time) error
	// ResetPassword consumes a reset token, sets the password and revokes
	// every session of the user. domain.ErrInvalidToken as above.
	ResetPassword(ctx context.Context, tokenHash []byte, passwordHash string, now time.Time) (domain.User, error)
	// SetUserRole / SetUserStatus keep at least one active owner
	// (domain.ErrLastOwner); disabling revokes the user's sessions.
	SetUserRole(ctx context.Context, tenantID, id uuid.UUID, role domain.Role) (domain.User, error)
	SetUserStatus(ctx context.Context, tenantID, id uuid.UUID, status string) (domain.User, error)

	CreateSession(ctx context.Context, s domain.Session) error
	FindSession(ctx context.Context, secretHash []byte) (domain.Session, error)
	TouchSession(ctx context.Context, id uuid.UUID, now time.Time) error
	ActivateSession(ctx context.Context, id uuid.UUID) error
	DeleteSession(ctx context.Context, s domain.Session) error

	// LockedUntil returns the latest locked_until among the given throttle
	// keys that is still in the future, or the zero time.
	LockedUntil(ctx context.Context, keys []string, now time.Time) (time.Time, error)
	RecordLoginFailure(ctx context.Context, f LoginFailure, now time.Time) error
	ClearAccountThrottle(ctx context.Context, accountKey string) error
}

// SecondFactor is the policy for roadmap 7.3: when Required says yes for a
// user, login creates the session as password_verified and the session only
// authorizes after CompleteSecondFactor. NewAuthService wires noSecondFactor;
// production calls WithTwoFactor, which installs AlwaysSecondFactor.
type SecondFactor interface {
	Required(ctx context.Context, u domain.User) bool
}

type noSecondFactor struct{}

func (noSecondFactor) Required(context.Context, domain.User) bool { return false }

// ---- Service ------------------------------------------------------------------

// AuthService implements the console-user use cases.
type AuthService struct {
	repo     AuthRepository
	tenants  TenantRepository
	issuer   *TokenIssuer
	mailer   Mailer
	second   SecondFactor
	tf       TwoFactorRepository // nil until WithTwoFactor
	box      *keycrypt.Cipher    // seals TOTP secrets; nil only in dev
	pk       PasskeyRepository   // nil until WithPasskeys
	wa       *webauthn.WebAuthn
	console  string          // base URL of the console, for links in emails
	accounts AccountReader   // nil: every tenant counts as approved (tests, legacy wiring)
	advancer AccountAdvancer // told when an authenticator is confirmed
	geo      geoip.Resolver  // nil: no country on login signals
	now      func() time.Time
	async    func(func()) // runs mail sends that must not be timed; tests run it inline
}

// NewAuthService wires the use cases. consoleURL is where the invitation and
// reset links point (e.g. https://console.example.com).
func NewAuthService(repo AuthRepository, tenants TenantRepository, issuer *TokenIssuer, mailer Mailer, consoleURL string) *AuthService {
	return &AuthService{
		repo: repo, tenants: tenants, issuer: issuer, mailer: mailer,
		second:  noSecondFactor{},
		console: strings.TrimRight(consoleURL, "/"),
		now:     func() time.Time { return time.Now().UTC() },
		async:   func(f func()) { go f() },
	}
}

// WithSecondFactor installs the 7.3 policy.
func (a *AuthService) WithSecondFactor(sf SecondFactor) *AuthService {
	a.second = sf
	return a
}

// WithGeo lets login signals carry the client's country (roadmap 7.8); the
// lookup is local and answers "unknown" on any doubt.
func (a *AuthService) WithGeo(r geoip.Resolver) *AuthService {
	a.geo = r
	return a
}

// AccountAdvancer moves a tenant's onboarding status forward once a new fact
// (an authenticator confirmed, a code verified) is in; *OnboardingService
// implements it.
type AccountAdvancer interface {
	Advance(ctx context.Context, tenantID uuid.UUID) error
}

// WithAccounts makes sessions carry the tenant's onboarding status (which
// decides the environment of the JWT they mint) and advances it when the user
// confirms their authenticator.
func (a *AuthService) WithAccounts(r AccountReader, adv AccountAdvancer) *AuthService {
	a.accounts, a.advancer = r, adv
	return a
}

// Authenticated is a resolved, active session.
type Authenticated struct {
	Session domain.Session
	User    domain.User
	Tenant  domain.Tenant
	Account domain.AccountStatus
}

// Environment is the environment this session's JWT is minted for: live only
// for a tenant without a TTL whose account was approved.
func (au Authenticated) Environment() string {
	if au.Tenant.ExpiresAt != nil || !au.Account.AllowsLive() {
		return domain.EnvironmentSandbox
	}
	return domain.EnvironmentLive
}

// ValidatePassword applies the password policy for the given email.
func ValidatePassword(password, email string) error {
	if err := domain.CheckPassword(password, email); err != nil {
		return ValidationError{Msg: err.Error()}
	}
	return nil
}

// ---- Login / sessions ------------------------------------------------------------------

// LoginResult carries the plaintext cookie value (shown to the browser once).
type LoginResult struct {
	Cookie  string
	Session domain.Session
	User    domain.User
}

// Login checks email + password and opens a session. The lockout runs FIRST:
// during a wait not even the correct password gets in, and the wait is
// computed from hashes of the email and the IP, so it looks the same whether
// or not the account exists. A wrong password, an unknown email, an invited
// or disabled account and a suspended tenant all answer ErrInvalidCredentials
// after the same amount of hashing work.
func (a *AuthService) Login(ctx context.Context, email, password, ip string) (LoginResult, error) {
	now := a.now()
	norm := strings.ToLower(strings.TrimSpace(email))
	accountKey := domain.ThrottleKey(domain.ThrottleScopeAccount, norm)
	ipKey := domain.ThrottleKey(domain.ThrottleScopeIP, ip)

	until, err := a.repo.LockedUntil(ctx, []string{accountKey, ipKey}, now)
	if err != nil {
		return LoginResult{}, fmt.Errorf("app: check lockout: %w", err)
	}
	if !until.IsZero() {
		return LoginResult{}, LockedOutError{RetryAfter: until.Sub(now)}
	}

	user, err := a.repo.FindUserByEmail(ctx, norm)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return LoginResult{}, fmt.Errorf("app: find user: %w", err)
	}
	ok := false
	if err == nil && user.Status == domain.UserStatusActive && user.PasswordHash != "" {
		ok = domain.VerifyPassword(password, user.PasswordHash)
		if ok {
			t, terr := a.tenants.GetTenant(ctx, user.TenantID)
			ok = terr == nil && t.Active()
		}
	} else {
		domain.BurnVerify(password)
	}
	if !ok {
		if err := a.repo.RecordLoginFailure(ctx, LoginFailure{
			AccountKey: accountKey, IPKey: ipKey,
			TenantID: user.TenantID, UserID: user.ID, Reason: "bad_password",
		}, now); err != nil {
			return LoginResult{}, fmt.Errorf("app: record login failure: %w", err)
		}
		return LoginResult{}, ErrInvalidCredentials
	}

	cookie, hash, err := domain.NewSecretToken()
	if err != nil {
		return LoginResult{}, err
	}
	csrf, _, err := domain.NewSecretToken()
	if err != nil {
		return LoginResult{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return LoginResult{}, fmt.Errorf("app: generate session id: %w", err)
	}
	state := domain.SessionActive
	if a.second.Required(ctx, user) {
		state = domain.SessionPasswordVerified
	}
	s := domain.Session{
		ID: id, TenantID: user.TenantID, UserID: user.ID, SecretHash: hash, CSRFSecret: csrf,
		State: state, CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(domain.SessionMaxAge),
	}
	if err := a.repo.CreateSession(userCtx(ctx, user.ID), s); err != nil {
		return LoginResult{}, fmt.Errorf("app: create session: %w", err)
	}
	// With a second factor pending the counter is NOT cleared here: otherwise
	// anyone holding the password could log in again after every 5 wrong codes
	// and never reach a lockout. It is cleared once the factor checks out.
	if state == domain.SessionActive {
		if err := a.repo.ClearAccountThrottle(ctx, accountKey); err != nil {
			slog.Warn("clear account throttle", "error", err)
		}
	}
	if a.geo != nil {
		if c, ok := a.geo.Country(ip); ok {
			slog.Info("login", "user", user.ID, "country", c)
		}
	}
	return LoginResult{Cookie: cookie, Session: s, User: user}, nil
}

// CompleteSecondFactor promotes a password_verified session to active, once the
// TOTP (or recovery) code checked out.
func (a *AuthService) CompleteSecondFactor(ctx context.Context, sessionID uuid.UUID) error {
	return a.repo.ActivateSession(ctx, sessionID)
}

// Authenticate resolves a session cookie into an ACTIVE session whose user
// and tenant are still active. It slides the idle timeout. Any failure is
// ErrInvalidCredentials; a session that is not active (second factor pending)
// never authenticates.
func (a *AuthService) Authenticate(ctx context.Context, cookie string) (Authenticated, error) {
	au, err := a.AuthenticatePending(ctx, cookie)
	if err != nil {
		return Authenticated{}, err
	}
	if au.Session.State != domain.SessionActive {
		return Authenticated{}, ErrInvalidCredentials
	}
	return au, nil
}

// AuthenticatePending is Authenticate without the state check: it also resolves
// a password_verified session. Only the second-factor endpoints use it.
func (a *AuthService) AuthenticatePending(ctx context.Context, cookie string) (Authenticated, error) {
	if cookie == "" {
		return Authenticated{}, ErrInvalidCredentials
	}
	now := a.now()
	s, err := a.repo.FindSession(ctx, domain.HashToken(cookie))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return Authenticated{}, ErrInvalidCredentials
		}
		return Authenticated{}, fmt.Errorf("app: find session: %w", err)
	}
	if !s.Live(now) {
		return Authenticated{}, ErrInvalidCredentials
	}
	u, err := a.repo.GetUser(ctx, s.TenantID, s.UserID)
	if err != nil || u.Status != domain.UserStatusActive {
		return Authenticated{}, ErrInvalidCredentials
	}
	t, err := a.tenants.GetTenant(ctx, s.TenantID)
	if err != nil || !t.Active() {
		return Authenticated{}, ErrInvalidCredentials
	}
	account := domain.AccountApproved
	if a.accounts != nil {
		if account, err = accountStatus(ctx, a.accounts, t.ID); err != nil {
			return Authenticated{}, fmt.Errorf("app: load account: %w", err)
		}
	}
	if now.Sub(s.LastSeenAt) > time.Minute { // not on every request
		if err := a.repo.TouchSession(ctx, s.ID, now); err != nil {
			slog.Warn("touch session", "error", err)
		}
	}
	return Authenticated{Session: s, User: u, Tenant: t, Account: account}, nil
}

// Logout ends the session behind the cookie. Unknown cookies are ignored.
func (a *AuthService) Logout(ctx context.Context, cookie string) error {
	if cookie == "" {
		return nil
	}
	s, err := a.repo.FindSession(ctx, domain.HashToken(cookie))
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("app: find session: %w", err)
	}
	return a.repo.DeleteSession(userCtx(ctx, s.UserID), s)
}

// MintToken issues the 15-minute JWT the console uses against the other
// services: the user's tenant, the role's scopes, and "sandbox" for tenants
// with a TTL (public sandbox) or an account not yet approved, "live" for the rest. Nothing else in the
// platform changes: the services validate it like any API-key token.
func (a *AuthService) MintToken(au Authenticated) (IssuedToken, error) {
	return a.issuer.IssueFor("user:"+au.User.ID.String(), au.Tenant.ID, au.Environment(), au.User.Role.Scopes())
}

func userCtx(ctx context.Context, id uuid.UUID) context.Context {
	return audit.WithActor(ctx, "user:"+id.String())
}

// ---- Users ------------------------------------------------------------------

// Invite lets an owner or admin invite someone to their tenant with a role.
func (a *AuthService) Invite(ctx context.Context, actor domain.User, email string, role domain.Role) (domain.User, error) {
	if !actor.Role.CanAssign(role) {
		return domain.User{}, ErrForbidden
	}
	return a.invite(userCtx(ctx, actor.ID), actor.TenantID, email, role)
}

// InviteOwner invites the first owner of a tenant (admin API and sandbox signup).
func (a *AuthService) InviteOwner(ctx context.Context, tenantID uuid.UUID, email string) (domain.User, error) {
	return a.invite(ctx, tenantID, email, domain.RoleOwner)
}

func (a *AuthService) invite(ctx context.Context, tenantID uuid.UUID, email string, role domain.Role) (domain.User, error) {
	tenant, err := a.tenants.GetTenant(ctx, tenantID)
	if err != nil {
		return domain.User{}, err
	}
	if !tenant.Active() {
		return domain.User{}, ValidationError{Msg: "the tenant is not active"}
	}
	inv, err := a.PrepareInvitation(tenant, email, role)
	if err != nil {
		return domain.User{}, err
	}
	u, err := a.repo.InviteUser(ctx, inv.User, inv.TokenHash, inv.ExpiresAt)
	if err != nil {
		return domain.User{}, err
	}
	if err := a.mailer.Send(ctx, inv.Mail); err != nil {
		return domain.User{}, fmt.Errorf("app: send invitation: %w", err)
	}
	return u, nil
}

// Invitation is an invited user, the hash of their one-time token and the
// email carrying the link, ready to be persisted (alone, or inside the
// sandbox signup transaction) and then sent.
type Invitation struct {
	User      domain.User
	TokenHash []byte
	ExpiresAt time.Time
	Mail      Mail
}

// PrepareInvitation validates the address and role and builds an Invitation.
// It touches no storage.
func (a *AuthService) PrepareInvitation(tenant domain.Tenant, email string, role domain.Role) (Invitation, error) {
	norm, ok := domain.NormalizeEmail(email)
	if !ok {
		return Invitation{}, ValidationError{Msg: "email must be a plain valid address (max 320 characters)"}
	}
	if !role.Valid() {
		return Invitation{}, ValidationError{Msg: "role must be one of owner, admin, operator, viewer, auditor"}
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Invitation{}, fmt.Errorf("app: generate user id: %w", err)
	}
	token, hash, err := domain.NewSecretToken()
	if err != nil {
		return Invitation{}, err
	}
	now := a.now()
	return Invitation{
		User:      domain.User{ID: id, TenantID: tenant.ID, Email: norm, Role: role, Status: domain.UserStatusInvited, CreatedAt: now},
		TokenHash: hash,
		ExpiresAt: now.Add(domain.InviteTTL),
		Mail: Mail{
			To:      norm,
			Subject: "You are invited to " + tenant.Name + " on LedgerCore",
			Body: fmt.Sprintf("You have been invited to %s as %s.\nSet your password (the link works once and expires in %d days):\n%s\n",
				tenant.Name, role, int(domain.InviteTTL.Hours()/24), a.link("/invite", token)),
		},
	}, nil
}

func (a *AuthService) link(path, token string) string {
	return a.console + path + "?token=" + url.QueryEscape(token)
}

// AcceptInvitation sets the password of an invited user and activates them.
// The token is peeked first (the policy needs the user's email); the store
// then consumes it atomically, so two concurrent accepts cannot both win.
func (a *AuthService) AcceptInvitation(ctx context.Context, token, password string) (domain.User, error) {
	peek, err := a.repo.UserByToken(ctx, domain.HashToken(token), domain.TokenKindInvite, a.now())
	if err != nil {
		return domain.User{}, err
	}
	if err := ValidatePassword(password, peek.Email); err != nil {
		return domain.User{}, err
	}
	hash, err := domain.HashPassword(password)
	if err != nil {
		return domain.User{}, err
	}
	return a.repo.AcceptInvitation(ctx, domain.HashToken(token), hash, a.now())
}

// RequestPasswordReset emails a one-time reset link when an ACTIVE user has
// that address. It answers the same (nil) in every case, and the mail goes out
// in the background so the response time does not tell either.
func (a *AuthService) RequestPasswordReset(ctx context.Context, email string) error {
	norm, ok := domain.NormalizeEmail(email)
	if !ok {
		return nil
	}
	u, err := a.repo.FindUserByEmail(ctx, norm)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && u.Status == domain.UserStatusDisabled) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("app: find user: %w", err)
	}
	if u.Status == domain.UserStatusInvited {
		// Never accepted: "forgot password" resends the invitation, the only
		// way back in for a first owner whose email got lost.
		tenant, err := a.tenants.GetTenant(ctx, u.TenantID)
		if err != nil || !tenant.Active() {
			return nil
		}
		inv, err := a.PrepareInvitation(tenant, u.Email, u.Role)
		if err != nil {
			return nil
		}
		if _, err := a.repo.InviteUser(ctx, inv.User, inv.TokenHash, inv.ExpiresAt); err != nil {
			return fmt.Errorf("app: resend invitation: %w", err)
		}
		a.sendInBackground(ctx, inv.Mail)
		return nil
	}
	token, hash, err := domain.NewSecretToken()
	if err != nil {
		return err
	}
	if err := a.repo.CreateResetToken(ctx, u, hash, a.now().Add(domain.ResetTTL)); err != nil {
		return fmt.Errorf("app: create reset token: %w", err)
	}
	mail := Mail{
		To:      u.Email,
		Subject: "Reset your LedgerCore password",
		Body: fmt.Sprintf("Someone asked to reset your password. If it was you, use this link (it works once and expires in 1 hour):\n%s\nIf it was not you, ignore this message.\n",
			a.link("/reset-password", token)),
	}
	a.sendInBackground(ctx, mail)
	return nil
}

func (a *AuthService) sendInBackground(ctx context.Context, m Mail) {
	bg := context.WithoutCancel(ctx)
	a.async(func() {
		if err := a.mailer.Send(bg, m); err != nil {
			slog.Error("send mail", "subject", m.Subject, "error", err)
		}
	})
}

// ResetPassword sets a new password with a reset token and revokes every
// session of that user.
func (a *AuthService) ResetPassword(ctx context.Context, token, password string) error {
	peek, err := a.repo.UserByToken(ctx, domain.HashToken(token), domain.TokenKindReset, a.now())
	if err != nil {
		return err
	}
	if err := ValidatePassword(password, peek.Email); err != nil {
		return err
	}
	hash, err := domain.HashPassword(password)
	if err != nil {
		return err
	}
	_, err = a.repo.ResetPassword(ctx, domain.HashToken(token), hash, a.now())
	return err
}

// ListUsers returns the tenant's users. Owners and admins only.
func (a *AuthService) ListUsers(ctx context.Context, actor domain.User) ([]domain.User, error) {
	if !actor.Role.CanManageUsers() {
		return nil, ErrForbidden
	}
	return a.repo.ListUsers(ctx, actor.TenantID)
}

// ChangeRole moves a user to another role. The actor must be allowed to
// assign both the current and the new role (so an admin cannot touch an owner
// or another admin).
func (a *AuthService) ChangeRole(ctx context.Context, actor domain.User, id uuid.UUID, role domain.Role) (domain.User, error) {
	if !role.Valid() {
		return domain.User{}, ValidationError{Msg: "role must be one of owner, admin, operator, viewer, auditor"}
	}
	target, err := a.repo.GetUser(ctx, actor.TenantID, id)
	if err != nil {
		return domain.User{}, err
	}
	if !actor.Role.CanAssign(target.Role) || !actor.Role.CanAssign(role) {
		return domain.User{}, ErrForbidden
	}
	return a.repo.SetUserRole(userCtx(ctx, actor.ID), actor.TenantID, id, role)
}

// SetStatus enables or disables a user (never yourself; never an invited
// account, which is cancelled by disabling too).
func (a *AuthService) SetStatus(ctx context.Context, actor domain.User, id uuid.UUID, status string) (domain.User, error) {
	if status != domain.UserStatusActive && status != domain.UserStatusDisabled {
		return domain.User{}, ValidationError{Msg: "status must be active or disabled"}
	}
	if id == actor.ID {
		return domain.User{}, ErrForbidden
	}
	target, err := a.repo.GetUser(ctx, actor.TenantID, id)
	if err != nil {
		return domain.User{}, err
	}
	if !actor.Role.CanAssign(target.Role) {
		return domain.User{}, ErrForbidden
	}
	if status == domain.UserStatusActive && target.PasswordHash == "" {
		return domain.User{}, ValidationError{Msg: "the user has not accepted the invitation yet; invite them again instead"}
	}
	return a.repo.SetUserStatus(userCtx(ctx, actor.ID), actor.TenantID, id, status)
}
