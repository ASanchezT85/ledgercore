// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// fakeAccount is an AccountReader with a settable status.
type fakeAccount struct{ status domain.AccountStatus }

func (f *fakeAccount) AccountStatus(context.Context, uuid.UUID) (domain.AccountStatus, error) {
	if f.status == "" {
		return "", domain.ErrNotFound
	}
	return f.status, nil
}

// Decision D1: sandbox credentials once the account is verified, live ones only
// when the back office approved it; and an approval that is later withdrawn
// stops live signatures too.
func TestCredentialsFollowTheAccountStatus(t *testing.T) {
	ctx := context.Background()
	in := func(env string) CredentialInput {
		return CredentialInput{Environment: env, Name: "k", Scopes: []string{"ledger:read"}}
	}
	for _, c := range []struct {
		status        domain.AccountStatus
		sandbox, live error
	}{
		{"", domain.ErrAccountNotVerified, domain.ErrAccountNotApproved}, // no record: fail closed
		{domain.AccountRegistered, domain.ErrAccountNotVerified, domain.ErrAccountNotApproved},
		{domain.AccountMFAEnrolled, domain.ErrAccountNotVerified, domain.ErrAccountNotApproved},
		{domain.AccountSandbox, nil, domain.ErrAccountNotApproved},
		{domain.AccountUnderReview, nil, domain.ErrAccountNotApproved},
		{domain.AccountRejected, nil, domain.ErrAccountNotApproved},
		{domain.AccountSuspended, domain.ErrAccountNotVerified, domain.ErrAccountNotApproved},
		{domain.AccountApproved, nil, nil},
	} {
		e := newCredEnv(t)
		e.svc.WithAccounts(&fakeAccount{status: c.status})
		if _, _, err := e.svc.Create(ctx, e.tenant.ID, "a", in("sandbox")); !errors.Is(err, c.sandbox) {
			t.Errorf("%q sandbox: %v, want %v", c.status, err, c.sandbox)
		}
		if _, _, err := e.svc.Create(ctx, e.tenant.ID, "a", in("live")); !errors.Is(err, c.live) {
			t.Errorf("%q live: %v, want %v", c.status, err, c.live)
		}
	}

	e := newCredEnv(t)
	acct := &fakeAccount{status: domain.AccountApproved}
	e.svc.WithAccounts(acct)
	live, secret := e.create(t, "live")
	if _, err := e.svc.Verify(ctx, e.signed(live, secret, nil)); err != nil {
		t.Fatalf("approved account: %v", err)
	}
	acct.status = domain.AccountSuspended
	_, err := e.svc.Verify(ctx, e.signed(live, secret, nil))
	wantSigErr(t, err, httpx.CodeForbidden, http.StatusForbidden)
	if _, _, err := e.svc.Rotate(ctx, e.tenant.ID, live.ID, "a", 0, 0); !errors.Is(err, domain.ErrAccountNotApproved) {
		t.Errorf("rotating a live credential of a suspended account: %v", err)
	}
}
