// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

type deskRepo struct {
	BackOfficeRepository
	status   domain.AccountStatus
	moves    []string
	actor    string
	listed   domain.AccountStatus
	listedOK bool
}

func (d *deskRepo) GetAccountSummary(context.Context, uuid.UUID) (AccountSummary, error) {
	return AccountSummary{Account: domain.Account{Status: d.status}}, nil
}
func (d *deskRepo) ListAccounts(_ context.Context, st domain.AccountStatus, _ int) ([]AccountSummary, error) {
	d.listed, d.listedOK = st, true
	return nil, nil
}
func (d *deskRepo) AccountHistory(context.Context, uuid.UUID) ([]AccountEvent, error) {
	return nil, nil
}
func (d *deskRepo) TransitionAccount(ctx context.Context, _ uuid.UUID, from, to domain.AccountStatus, reason string, _ time.Time) error {
	if from != d.status {
		return domain.ErrInvalidTransition
	}
	d.moves = append(d.moves, string(from)+">"+string(to)+":"+reason)
	d.actor = audit.ActorFromContext(ctx)
	d.status = to
	return nil
}

func operatorSession() Authenticated {
	return Authenticated{
		User:   domain.User{ID: uuid.New(), Role: domain.RolePlatformOperator, TenantID: domain.PlatformTenantID},
		Tenant: domain.Tenant{ID: domain.PlatformTenantID},
	}
}

func TestOnlyPlatformOperatorsUseTheDesk(t *testing.T) {
	ctx := context.Background()
	tenant := uuid.New()
	sessions := map[string]Authenticated{}
	for _, r := range domain.Roles { // every tenant role, owner included
		sessions[string(r)] = Authenticated{User: domain.User{ID: uuid.New(), Role: r, TenantID: tenant}, Tenant: domain.Tenant{ID: tenant}}
	}
	// A platform_operator role smuggled into another tenant is refused too.
	sessions["operator-elsewhere"] = Authenticated{User: domain.User{ID: uuid.New(), Role: domain.RolePlatformOperator, TenantID: tenant}, Tenant: domain.Tenant{ID: tenant}}

	for name, au := range sessions {
		repo := &deskRepo{status: domain.AccountUnderReview}
		b := NewBackOfficeService(repo)
		if _, err := b.Queue(ctx, au, "", 0); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: Queue: %v", name, err)
		}
		if _, _, err := b.Detail(ctx, au, tenant); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: Detail: %v", name, err)
		}
		if _, err := b.Decide(ctx, au, tenant, domain.DecisionApprove, "reason"); !errors.Is(err, ErrForbidden) || len(repo.moves) != 0 {
			t.Errorf("%s: Decide: %v, moves %v", name, err, repo.moves)
		}
	}
}

func TestPlatformOperatorIsNotATenantRole(t *testing.T) {
	for _, actor := range domain.Roles {
		if actor.CanAssign(domain.RolePlatformOperator) {
			t.Errorf("%s may grant platform staff", actor)
		}
	}
	if got := domain.RolePlatformOperator.Scopes(); got == nil || len(got) != 0 {
		t.Errorf("a platform operator holds scopes on tenant data: %v", got)
	}
	if domain.RolePlatformOperator.CanManageUsers() || domain.RolePlatformOperator.CanManageCredentials() {
		t.Error("a platform operator manages tenant users or credentials")
	}
}

func TestDecide(t *testing.T) {
	ctx := context.Background()
	au := operatorSession()
	id := uuid.New()
	newDesk := func(st domain.AccountStatus) (*BackOfficeService, *deskRepo) {
		r := &deskRepo{status: st}
		return NewBackOfficeService(r), r
	}

	b, r := newDesk(domain.AccountUnderReview)
	if _, err := b.Decide(ctx, au, id, domain.DecisionApprove, "  registry checked  "); err != nil {
		t.Fatal(err)
	}
	if len(r.moves) != 1 || r.moves[0] != "under_review>approved:registry checked" || r.actor != "user:"+au.User.ID.String() {
		t.Errorf("moves %v, actor %q", r.moves, r.actor)
	}

	for _, c := range []struct {
		name, decision, reason string
		status                 domain.AccountStatus
		want                   error
	}{
		{"no reason", domain.DecisionApprove, "", domain.AccountUnderReview, ValidationError{}},
		{"blank reason", domain.DecisionReject, " \n", domain.AccountUnderReview, ValidationError{}},
		{"unknown decision", "delete", "x", domain.AccountUnderReview, ValidationError{}},
		{"approve a sandbox account (no review asked)", domain.DecisionApprove, "x", domain.AccountSandbox, domain.ErrInvalidTransition},
		{"reject an approved account", domain.DecisionReject, "x", domain.AccountApproved, domain.ErrInvalidTransition},
		{"suspend a rejected account", domain.DecisionSuspend, "x", domain.AccountRejected, domain.ErrInvalidTransition},
		{"reinstate an approved account", domain.DecisionReinstate, "x", domain.AccountApproved, domain.ErrInvalidTransition},
	} {
		b, r := newDesk(c.status)
		_, err := b.Decide(ctx, au, id, c.decision, c.reason)
		var verr ValidationError
		if _, isVal := c.want.(ValidationError); isVal {
			if !errors.As(err, &verr) {
				t.Errorf("%s: %v", c.name, err)
			}
		} else if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
		if len(r.moves) != 0 {
			t.Errorf("%s moved the account: %v", c.name, r.moves)
		}
	}

	b, _ = newDesk(domain.AccountApproved)
	if _, err := b.Decide(ctx, au, domain.PlatformTenantID, domain.DecisionSuspend, "x"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("deciding on the platform tenant: %v", err)
	}
}

func TestQueueDefaultsAndLimits(t *testing.T) {
	ctx := context.Background()
	au := operatorSession()
	r := &deskRepo{}
	b := NewBackOfficeService(r)
	if _, err := b.Queue(ctx, au, "", 0); err != nil || r.listed != domain.AccountUnderReview {
		t.Errorf("default queue lists %q (%v)", r.listed, err)
	}
	if _, err := b.Queue(ctx, au, "all", 5); err != nil || r.listed != "" {
		t.Errorf("status=all lists %q (%v)", r.listed, err)
	}
	for _, c := range []struct {
		st    domain.AccountStatus
		limit int
	}{{"bogus", 0}, {"", -1}, {"", MaxQueueLimit + 1}} {
		var verr ValidationError
		if _, err := b.Queue(ctx, au, c.st, c.limit); !errors.As(err, &verr) {
			t.Errorf("Queue(%q, %d): %v", c.st, c.limit, err)
		}
	}
}
