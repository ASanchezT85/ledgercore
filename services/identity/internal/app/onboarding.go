// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// CodeThrottledError: a new code was asked for too soon or too often. The HTTP
// adapter maps it to 429 with Retry-After.
type CodeThrottledError struct{ RetryAfter time.Duration }

func (e CodeThrottledError) Error() string { return "too many verification codes requested" }

// errBadCode is the single answer for a wrong, expired, used or exhausted code.
var errBadCode = ValidationError{Msg: "the code is incorrect, expired or already used; request a new one if needed"}

// Registration is everything persisted when an account signs up, atomically:
// the tenant, its owner (already active, with a password), the onboarding
// record and the first email code.
type Registration struct {
	Tenant  domain.Tenant
	Owner   domain.User
	Profile domain.AccountProfile
	Code    domain.VerificationCode
}

// AccountReader gives the onboarding status of a tenant. A tenant without a
// record answers domain.ErrNotFound, which every caller treats as "not allowed".
type AccountReader interface {
	AccountStatus(ctx context.Context, tenantID uuid.UUID) (domain.AccountStatus, error)
}

// accountStatus is AccountStatus with "no record" folded into the empty status,
// which allows nothing.
func accountStatus(ctx context.Context, r AccountReader, tenantID uuid.UUID) (domain.AccountStatus, error) {
	st, err := r.AccountStatus(ctx, tenantID)
	if errors.Is(err, domain.ErrNotFound) {
		return "", nil
	}
	return st, err
}

// OnboardingRepository persists accounts and verification codes. Every
// mutating method records its audit rows in the same transaction.
type OnboardingRepository interface {
	AccountReader
	RegisterAccount(ctx context.Context, r Registration) error
	GetAccount(ctx context.Context, tenantID uuid.UUID) (domain.Account, error)
	FindUserByEmail(ctx context.Context, email string) (domain.User, error)
	// IssueCode revokes the channel's earlier codes and stores vc, unless one
	// was issued less than domain.ResendCooldown ago or domain.MaxCodesPerHour
	// were issued in the last hour (CodeThrottledError).
	IssueCode(ctx context.Context, vc domain.VerificationCode, now time.Time) error
	// VerifyCode checks code against the newest live code of the channel. A
	// wrong guess is counted (it commits); after domain.CodeMaxAttempts the
	// code is dead. On success it consumes the code and stamps the channel as
	// verified on the account.
	VerifyCode(ctx context.Context, tenantID, userID uuid.UUID, channel, code string, now time.Time) (bool, error)
	// AdvanceAccount walks the account along the state machine as far as its
	// verified facts allow, auditing every step, and returns the final status.
	AdvanceAccount(ctx context.Context, tenantID uuid.UUID) (domain.AccountStatus, error)
	// TransitionAccount moves from → to (domain.ErrInvalidTransition when the
	// account is not in from) and records reason; for approved⇄suspended it
	// also flips the tenant's own status.
	TransitionAccount(ctx context.Context, tenantID uuid.UUID, from, to domain.AccountStatus, reason string, now time.Time) error
}

// OnboardingService implements signup, the email and phone verifications and
// the request for review (roadmap 7.4).
type OnboardingService struct {
	repo   OnboardingRepository
	mailer Mailer
	sms    SMSSender
	now    func() time.Time
	async  func(func()) // sends that must not delay the response; tests run it inline
}

// NewOnboardingService wires the use cases.
func NewOnboardingService(repo OnboardingRepository, mailer Mailer, sms SMSSender) *OnboardingService {
	return &OnboardingService{
		repo: repo, mailer: mailer, sms: sms,
		now:   func() time.Time { return time.Now().UTC() },
		async: func(f func()) { go f() },
	}
}

// AccountStatus implements AccountReader.
func (o *OnboardingService) AccountStatus(ctx context.Context, tenantID uuid.UUID) (domain.AccountStatus, error) {
	return o.repo.AccountStatus(ctx, tenantID)
}

// RegisterInput is the signup form.
type RegisterInput struct {
	Email    string
	Password string
	Profile  domain.AccountProfile
}

// Registered is the answer to a signup.
type Registered struct {
	TenantID uuid.UUID
	Status   domain.AccountStatus
}

// Register validates the form on the server and creates the tenant, its owner
// and the first email code in one transaction, then mails the code. The owner
// can sign in at once (and must enrol a second factor, as everyone), but the
// account stays at "registered" until the email is verified.
func (o *OnboardingService) Register(ctx context.Context, in RegisterInput) (Registered, error) {
	email, ok := domain.NormalizeEmail(in.Email)
	if !ok {
		return Registered{}, ValidationError{Msg: "email must be a plain valid address (max 320 characters)"}
	}
	profile, err := in.Profile.Normalize()
	if err != nil {
		return Registered{}, ValidationError{Msg: err.Error()}
	}
	if err := ValidatePassword(in.Password, email); err != nil {
		return Registered{}, err
	}
	hash, err := domain.HashPassword(in.Password)
	if err != nil {
		return Registered{}, err
	}
	tenantID, err := uuid.NewV7()
	if err != nil {
		return Registered{}, fmt.Errorf("app: generate tenant id: %w", err)
	}
	userID, err := uuid.NewV7()
	if err != nil {
		return Registered{}, fmt.Errorf("app: generate user id: %w", err)
	}
	now := o.now()
	plain, code, err := domain.NewVerificationCode(tenantID, userID, domain.ChannelEmail, now)
	if err != nil {
		return Registered{}, err
	}
	err = o.repo.RegisterAccount(ctx, Registration{
		Tenant: domain.Tenant{
			ID: tenantID, Name: profile.LegalName, Slug: tenantSlug(profile.LegalName, tenantID),
			Status: domain.TenantStatusActive, CreatedAt: now,
		},
		Owner: domain.User{
			ID: userID, TenantID: tenantID, Email: email, PasswordHash: hash,
			Role: domain.RoleOwner, Status: domain.UserStatusActive, CreatedAt: now, ActivatedAt: &now,
		},
		Profile: profile,
		Code:    code,
	})
	if err != nil {
		return Registered{}, err
	}
	o.sendEmailCode(ctx, email, plain)
	return Registered{TenantID: tenantID, Status: domain.AccountRegistered}, nil
}

func (o *OnboardingService) sendEmailCode(ctx context.Context, to, code string) {
	m := Mail{
		To:      to,
		Subject: "Your LedgerCore verification code",
		Body: fmt.Sprintf("Your verification code is %s.\nIt expires in %d minutes. If you did not create a LedgerCore account, ignore this message.\n",
			code, int(domain.CodeTTL.Minutes())),
	}
	bg := context.WithoutCancel(ctx)
	o.async(func() {
		if err := o.mailer.Send(bg, m); err != nil {
			slog.Error("send verification email", "error", err)
		}
	})
}

// ResendEmailCode mails a new code to a registered account whose email is not
// verified yet. It answers nil whether or not the address belongs to such an
// account and whether or not the rate limit refused, so it reveals nothing.
func (o *OnboardingService) ResendEmailCode(ctx context.Context, email string) error {
	norm, ok := domain.NormalizeEmail(email)
	if !ok {
		return nil
	}
	u, err := o.repo.FindUserByEmail(ctx, norm)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("app: find user: %w", err)
	}
	acct, err := o.repo.GetAccount(ctx, u.TenantID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && acct.EmailVerifiedAt != nil) {
		return nil
	}
	if err != nil {
		return err
	}
	plain, vc, err := domain.NewVerificationCode(u.TenantID, u.ID, domain.ChannelEmail, o.now())
	if err != nil {
		return err
	}
	if err := o.repo.IssueCode(ctx, vc, o.now()); err != nil {
		var throttled CodeThrottledError
		if errors.As(err, &throttled) {
			return nil
		}
		return err
	}
	o.sendEmailCode(ctx, u.Email, plain)
	return nil
}

// VerifyEmail checks the code mailed at signup. Every failure — unknown
// address, wrong code, expired, exhausted — gives the same answer.
func (o *OnboardingService) VerifyEmail(ctx context.Context, email, code string) error {
	norm, ok := domain.NormalizeEmail(email)
	if !ok {
		return errBadCode
	}
	u, err := o.repo.FindUserByEmail(ctx, norm)
	if errors.Is(err, domain.ErrNotFound) {
		return errBadCode
	}
	if err != nil {
		return fmt.Errorf("app: find user: %w", err)
	}
	if len(code) != 6 {
		return errBadCode
	}
	ok, err = o.repo.VerifyCode(ctx, u.TenantID, u.ID, domain.ChannelEmail, code, o.now())
	if err != nil {
		return err
	}
	if !ok {
		return errBadCode
	}
	return o.Advance(ctx, u.TenantID)
}

// Advance moves the account along the state machine as far as its verified
// facts allow. Safe to call at any time; it is a no-op when nothing changed.
func (o *OnboardingService) Advance(ctx context.Context, tenantID uuid.UUID) error {
	_, err := o.repo.AdvanceAccount(ctx, tenantID)
	return err
}

// requireOwner: the onboarding steps belong to the account owner.
func requireOwner(u domain.User) error {
	if u.Role != domain.RoleOwner {
		return ErrForbidden
	}
	return nil
}

// Account returns the tenant's onboarding record for the console.
func (o *OnboardingService) Account(ctx context.Context, au Authenticated) (domain.Account, error) {
	return o.repo.GetAccount(ctx, au.Tenant.ID)
}

// SendPhoneCode texts a code to the phone given at signup. Owners only.
func (o *OnboardingService) SendPhoneCode(ctx context.Context, au Authenticated) error {
	if err := requireOwner(au.User); err != nil {
		return err
	}
	acct, err := o.repo.GetAccount(ctx, au.Tenant.ID)
	if err != nil {
		return err
	}
	if acct.Profile.Phone == "" {
		return ValidationError{Msg: "this account has no phone number to verify"}
	}
	if acct.PhoneVerifiedAt != nil {
		return ValidationError{Msg: "the phone is already verified"}
	}
	now := o.now()
	plain, vc, err := domain.NewVerificationCode(au.Tenant.ID, au.User.ID, domain.ChannelPhone, now)
	if err != nil {
		return err
	}
	if err := o.repo.IssueCode(ctx, vc, now); err != nil {
		return err
	}
	msg := SMS{To: acct.Profile.Phone, Body: fmt.Sprintf("LedgerCore verification code: %s (expires in %d minutes)", plain, int(domain.CodeTTL.Minutes()))}
	bg := context.WithoutCancel(ctx)
	o.async(func() {
		if err := o.sms.Send(bg, msg); err != nil {
			slog.Error("send verification sms", "error", err)
		}
	})
	return nil
}

// VerifyPhone checks the code texted by SendPhoneCode. Owners only.
func (o *OnboardingService) VerifyPhone(ctx context.Context, au Authenticated, code string) error {
	if err := requireOwner(au.User); err != nil {
		return err
	}
	if len(code) != 6 {
		return errBadCode
	}
	ok, err := o.repo.VerifyCode(ctx, au.Tenant.ID, au.User.ID, domain.ChannelPhone, code, o.now())
	if err != nil {
		return err
	}
	if !ok {
		return errBadCode
	}
	return o.Advance(ctx, au.Tenant.ID)
}

// RequestReview sends a sandbox account (or a rejected one, to try again) to
// the back office. Owners only; the account must have filled the signup form.
func (o *OnboardingService) RequestReview(ctx context.Context, au Authenticated) error {
	if err := requireOwner(au.User); err != nil {
		return err
	}
	acct, err := o.repo.GetAccount(ctx, au.Tenant.ID)
	if err != nil {
		return err
	}
	if acct.Profile.Kind == "" {
		return ValidationError{Msg: "this account has no company or person data to review"}
	}
	if acct.Status != domain.AccountSandbox && acct.Status != domain.AccountRejected {
		return domain.ErrInvalidTransition
	}
	return o.repo.TransitionAccount(userCtx(ctx, au.User.ID), au.Tenant.ID, acct.Status, domain.AccountUnderReview, "", o.now())
}
