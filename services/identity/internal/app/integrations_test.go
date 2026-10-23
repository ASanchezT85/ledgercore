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

type fakeIntegrationRepo struct {
	rows  map[string]string
	reads int
}

func (f *fakeIntegrationRepo) ListIntegrationSecrets(context.Context) ([]IntegrationSecret, error) {
	var out []IntegrationSecret
	for k := range f.rows {
		p := strings.Split(k, "/")
		out = append(out, IntegrationSecret{Provider: p[0], Environment: p[1], Name: p[2], RotatedAt: time.Unix(1, 0), RotatedBy: "user:x"})
	}
	return out, nil
}
func (f *fakeIntegrationRepo) GetIntegrationSecret(_ context.Context, p, e, n string) (string, error) {
	f.reads++
	if v, ok := f.rows[p+"/"+e+"/"+n]; ok {
		return v, nil
	}
	return "", domain.ErrNotFound
}
func (f *fakeIntegrationRepo) PutIntegrationSecret(_ context.Context, p, e, n, sealed string, _ time.Time) (bool, error) {
	_, existed := f.rows[p+"/"+e+"/"+n]
	f.rows[p+"/"+e+"/"+n] = sealed
	return !existed, nil
}
func (f *fakeIntegrationRepo) DeleteIntegrationSecret(_ context.Context, p, e, n string) error {
	if _, ok := f.rows[p+"/"+e+"/"+n]; !ok {
		return domain.ErrNotFound
	}
	delete(f.rows, p+"/"+e+"/"+n)
	return nil
}

func operatorAuth() Authenticated {
	return Authenticated{User: domain.User{Role: domain.RolePlatformOperator}, Tenant: domain.Tenant{ID: domain.PlatformTenantID}}
}

func TestIntegrationResolverAndStatus(t *testing.T) {
	ctx := context.Background()
	repo := &fakeIntegrationRepo{rows: map[string]string{}}
	env := map[string]string{"LEDGERCORE_IPINFO_TOKEN": "from-env"}
	s := NewIntegrationService(repo, newTestCipher(t), "live", func(k string) string { return env[k] })
	clock := time.Unix(1000, 0)
	s.now = func() time.Time { return clock }
	op := operatorAuth()

	// .env is the fallback, only for the environment the process serves.
	if v, src, ok, err := s.Resolve(ctx, "ipinfo", "live", "token"); err != nil || !ok || v != "from-env" || src != SourceEnvironment {
		t.Fatalf("env fallback: %q %q %v %v", v, src, ok, err)
	}
	if _, _, ok, _ := s.Resolve(ctx, "ipinfo", "sandbox", "token"); ok {
		t.Error("a sandbox lookup fell back to the live variable")
	}

	// The database wins, is sealed at rest and is cached for the TTL.
	if created, err := s.Set(ctx, op, "ipinfo", "live", "token", "from-db"); err != nil || !created {
		t.Fatalf("set: %v %v", created, err)
	}
	if sealed := repo.rows["ipinfo/live/token"]; !strings.HasPrefix(sealed, "enc:v1:") || strings.Contains(sealed, "from-db") {
		t.Fatalf("not sealed: %q", sealed)
	}
	v, src, _, _ := s.Resolve(ctx, "ipinfo", "live", "token")
	if v != "from-db" || src != SourceDatabase {
		t.Fatalf("resolve after set: %q %q", v, src)
	}
	reads := repo.reads
	s.Resolve(ctx, "ipinfo", "live", "token")
	if repo.reads != reads {
		t.Error("a second resolve inside the TTL hit the database")
	}

	// Rotation invalidates at once; a change made elsewhere shows after the TTL.
	if created, _ := s.Set(ctx, op, "ipinfo", "live", "token", "rotated"); created {
		t.Error("a rotation reported created")
	}
	if v, _, _, _ := s.Resolve(ctx, "ipinfo", "live", "token"); v != "rotated" {
		t.Errorf("stale value after rotate: %q", v)
	}
	sealedElsewhere, _ := s.cipher.Encrypt("elsewhere", integrationAAD("ipinfo", "live", "token"))
	repo.rows["ipinfo/live/token"] = sealedElsewhere
	if v, _, _, _ := s.Resolve(ctx, "ipinfo", "live", "token"); v != "rotated" {
		t.Error("the cache did not hold")
	}
	clock = clock.Add(IntegrationCacheTTL + time.Second)
	if v, _, _, _ := s.Resolve(ctx, "ipinfo", "live", "token"); v != "elsewhere" {
		t.Errorf("value after TTL: %q", v)
	}

	// A sealed value moved to another key does not open (AAD).
	repo.rows["sms/live/auth_token"] = sealedElsewhere
	if _, _, _, err := s.Resolve(ctx, "sms", "live", "auth_token"); err == nil {
		t.Error("a value sealed for another key was opened")
	}

	// Delete brings the fallback back.
	if err := s.Delete(ctx, op, "ipinfo", "live", "token"); err != nil {
		t.Fatal(err)
	}
	if v, src, _, _ := s.Resolve(ctx, "ipinfo", "live", "token"); v != "from-env" || src != SourceEnvironment {
		t.Errorf("after delete: %q %q", v, src)
	}

	// Status: readiness per contract and no value anywhere.
	list, err := s.Status(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	ready := map[string]bool{}
	for _, st := range list {
		ready[st.Provider+"/"+st.Environment] = st.Ready
		for _, k := range st.Keys {
			if strings.Contains(k.Source+k.RotatedBy+k.Name, "from-env") {
				t.Error("status leaks a value")
			}
		}
	}
	if !ready["ipinfo/live"] || ready["ipinfo/sandbox"] || ready["smtp/live"] || len(list) != 2*len(domain.IntegrationContracts) {
		t.Errorf("readiness: %v", ready)
	}
}

func TestIntegrationGuards(t *testing.T) {
	ctx := context.Background()
	repo := &fakeIntegrationRepo{rows: map[string]string{}}
	s := NewIntegrationService(repo, newTestCipher(t), "live", func(string) string { return "" })
	tenantOwner := Authenticated{User: domain.User{Role: domain.RoleOwner}, Tenant: domain.Tenant{ID: uuid.New()}}
	if _, err := s.Set(ctx, tenantOwner, "smtp", "live", "host", "x"); !errors.Is(err, ErrForbidden) {
		t.Errorf("tenant owner set: %v", err)
	}
	if _, err := s.Status(ctx, tenantOwner); !errors.Is(err, ErrForbidden) {
		t.Errorf("tenant owner status: %v", err)
	}
	op := operatorAuth()
	for _, c := range [][4]string{{"nope", "live", "host", "x"}, {"smtp", "prod", "host", "x"}, {"smtp", "live", "bogus", "x"}, {"smtp", "live", "host", ""}} {
		var verr ValidationError
		if _, err := s.Set(ctx, op, c[0], c[1], c[2], c[3]); !errors.As(err, &verr) {
			t.Errorf("Set(%v): %v", c, err)
		}
	}
	noKey := NewIntegrationService(repo, nil, "live", func(string) string { return "" })
	if _, err := noKey.Set(ctx, op, "smtp", "live", "host", "x"); !errors.Is(err, ErrIntegrationsDisabled) {
		t.Errorf("without a master key: %v", err)
	}
	if err := s.Delete(ctx, op, "smtp", "live", "host"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("delete of a missing key: %v", err)
	}
}
