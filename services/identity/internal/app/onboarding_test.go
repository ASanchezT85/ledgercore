// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// stubOnboardingRepo records what Register would persist.
type stubOnboardingRepo struct {
	OnboardingRepository
	registered  []Registration
	registerErr error
}

func (s *stubOnboardingRepo) RegisterAccount(_ context.Context, r Registration) error {
	if s.registerErr != nil {
		return s.registerErr
	}
	s.registered = append(s.registered, r)
	return nil
}

func validRegistration() RegisterInput {
	return RegisterInput{
		Email: " Founder@Example.com ", Password: "tangerine-cathedral-42",
		Profile: domain.AccountProfile{
			Kind: domain.KindPerson, LegalName: "Ana Pérez", TaxID: "12.345.678-5", Country: "CL", Region: "RM", City: "Santiago",
			AddressLine: "Los Leones 99", PostalCode: "7500000", Phone: "+56912345678",
		},
	}
}

func newOnboarding(repo OnboardingRepository) (*OnboardingService, *captureMailer) {
	m := &captureMailer{}
	o := NewOnboardingService(repo, m, LogSMS{})
	o.async = func(f func()) { f() }
	return o, m
}

func TestRegisterBuildsAnOwnerWithAHashedPasswordAndAMailedCode(t *testing.T) {
	repo := &stubOnboardingRepo{}
	o, mail := newOnboarding(repo)
	res, err := o.Register(context.Background(), validRegistration())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != domain.AccountRegistered || len(repo.registered) != 1 {
		t.Fatalf("result %+v, registered %d", res, len(repo.registered))
	}
	r := repo.registered[0]
	if r.Owner.Email != "founder@example.com" || r.Owner.Role != domain.RoleOwner || r.Owner.Status != domain.UserStatusActive {
		t.Errorf("owner: %+v", r.Owner)
	}
	if !strings.HasPrefix(r.Owner.PasswordHash, "$argon2id$") || strings.Contains(r.Owner.PasswordHash, "tangerine") {
		t.Error("the password is not stored as an argon2id hash")
	}
	if r.Tenant.ExpiresAt != nil || r.Tenant.Status != domain.TenantStatusActive || r.Tenant.Name != "Ana Pérez" {
		t.Errorf("tenant: %+v", r.Tenant)
	}
	if r.Code.Channel != domain.ChannelEmail || r.Code.UserID != r.Owner.ID || r.Code.TenantID != r.Tenant.ID {
		t.Errorf("code row: %+v", r.Code)
	}
	if len(mail.sent) != 1 || mail.sent[0].To != "founder@example.com" {
		t.Fatalf("mail: %+v", mail.sent)
	}
	// The mailed code is the one the stored hash belongs to.
	var code string
	for _, f := range strings.Fields(mail.sent[0].Body) {
		if c := strings.TrimSuffix(f, "."); len(c) == 6 && strings.Trim(c, "0123456789") == "" {
			code = c
		}
	}
	if !domain.CodeMatches(r.Code.ID, code, r.Code.SecretHash) {
		t.Errorf("the mailed code %q does not match the stored hash", code)
	}
}

func TestRegisterRefusesBadInputBeforeTouchingStorage(t *testing.T) {
	for name, mutate := range map[string]func(*RegisterInput){
		"email":    func(in *RegisterInput) { in.Email = "not an email" },
		"password": func(in *RegisterInput) { in.Password = "short" },
		"country":  func(in *RegisterInput) { in.Profile.Country = "XX" },
		"phone":    func(in *RegisterInput) { in.Profile.Phone = "12345" },
		"pw=email": func(in *RegisterInput) { in.Password = "founder@example.com" },
	} {
		repo := &stubOnboardingRepo{}
		o, mail := newOnboarding(repo)
		in := validRegistration()
		mutate(&in)
		_, err := o.Register(context.Background(), in)
		var verr ValidationError
		if !errors.As(err, &verr) || len(repo.registered) != 0 || len(mail.sent) != 0 {
			t.Errorf("%s: err=%v registered=%d mails=%d", name, err, len(repo.registered), len(mail.sent))
		}
	}
}

func TestRegisterDuplicateEmailMailsNothing(t *testing.T) {
	repo := &stubOnboardingRepo{registerErr: domain.ErrUserEmailTaken}
	o, mail := newOnboarding(repo)
	if _, err := o.Register(context.Background(), validRegistration()); !errors.Is(err, domain.ErrUserEmailTaken) || len(mail.sent) != 0 {
		t.Errorf("err=%v mails=%d", err, len(mail.sent))
	}
}

// reviewRepo serves one account and records the transition asked for.
type reviewRepo struct {
	OnboardingRepository
	acct     domain.Account
	from, to domain.AccountStatus
}

func (r *reviewRepo) GetAccount(context.Context, uuid.UUID) (domain.Account, error) {
	return r.acct, nil
}
func (r *reviewRepo) TransitionAccount(_ context.Context, _ uuid.UUID, from, to domain.AccountStatus, _ string, _ time.Time) error {
	r.from, r.to = from, to
	return nil
}

func TestRequestReview(t *testing.T) {
	au := func(role domain.Role) Authenticated {
		return Authenticated{User: domain.User{ID: uuid.New(), Role: role}, Tenant: domain.Tenant{ID: uuid.New()}}
	}
	withProfile := domain.AccountProfile{Kind: domain.KindCompany}
	noData := ValidationError{Msg: "this account has no company or person data to review"}
	cases := []struct {
		name string
		role domain.Role
		acct domain.Account
		want error
		to   domain.AccountStatus
	}{
		{"sandbox owner", domain.RoleOwner, domain.Account{Status: domain.AccountSandbox, Profile: withProfile}, nil, domain.AccountUnderReview},
		{"rejected owner tries again", domain.RoleOwner, domain.Account{Status: domain.AccountRejected, Profile: withProfile}, nil, domain.AccountUnderReview},
		{"an admin cannot", domain.RoleAdmin, domain.Account{Status: domain.AccountSandbox, Profile: withProfile}, ErrForbidden, ""},
		{"too early", domain.RoleOwner, domain.Account{Status: domain.AccountMFAEnrolled, Profile: withProfile}, domain.ErrInvalidTransition, ""},
		{"already approved", domain.RoleOwner, domain.Account{Status: domain.AccountApproved, Profile: withProfile}, domain.ErrInvalidTransition, ""},
		{"no signup data (legacy tenant)", domain.RoleOwner, domain.Account{Status: domain.AccountSandbox}, noData, ""},
	}
	for _, c := range cases {
		repo := &reviewRepo{acct: c.acct}
		o, _ := newOnboarding(repo)
		err := o.RequestReview(context.Background(), au(c.role))
		if err != c.want && !errors.Is(err, c.want) {
			t.Errorf("%s: err=%v, want %v", c.name, err, c.want)
		}
		if repo.to != c.to {
			t.Errorf("%s: transitioned to %q, want %q", c.name, repo.to, c.to)
		}
	}
}
