// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

type slugRepo struct{ slugs map[string]bool }

func (r *slugRepo) ProvisionSandboxTenant(_ context.Context, _ string, t domain.Tenant, _ domain.APIKey, _ *Invitation, _ int) error {
	if r.slugs[t.Slug] {
		return domain.ErrSlugConflict
	}
	r.slugs[t.Slug] = true
	return nil
}
func (*slugRepo) ExpiredSandboxTenants(context.Context, time.Time) ([]domain.Tenant, error) {
	return nil, nil
}
func (*slugRepo) MarkTenantPurging(context.Context, events.Envelope) error { return nil }
func (*slugRepo) PurgeableTenants(context.Context, time.Time) ([]uuid.UUID, error) {
	return nil, nil
}
func (*slugRepo) FinalizeTenantPurge(context.Context, uuid.UUID) (int64, error) { return 0, nil }

// Same company name back to back (same millisecond prefix of the UUIDv7)
// must still get distinct slugs.
func TestSandboxSignupSameNameDistinctSlugs(t *testing.T) {
	svc := NewSandboxService(&slugRepo{slugs: map[string]bool{}}, 0)
	for i, email := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		if _, err := svc.Signup(context.Background(), email, "Acme Payments"); err != nil {
			t.Fatalf("signup %d: %v", i, err)
		}
	}
}
