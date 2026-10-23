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
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

func (e *credEnv) createWithIPs(t *testing.T, env, mode string, cidrs ...string) (domain.APICredential, string) {
	t.Helper()
	c, secret, err := e.svc.Create(context.Background(), e.tenant.ID, "admin", CredentialInput{
		Environment: env, Name: "backend", Scopes: []string{"ledger:read"}, AllowedCIDRs: cidrs, IPMode: mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, secret
}

func (e *credEnv) fromIP(c domain.APICredential, secret, ip string) reqsig.VerifyRequest {
	return e.signed(c, secret, func(v *reqsig.VerifyRequest) { v.ClientIP = ip })
}

func TestIPModeDefaults(t *testing.T) {
	e := newCredEnv(t)
	for name, tc := range map[string]struct {
		env, mode string
		cidrs     []string
		want      string
	}{
		"live with a list is born enforcing": {"live", "", []string{"203.0.113.0/24"}, domain.IPModeEnforce},
		"live without a list observes":       {"live", "", nil, domain.IPModeObserve},
		"sandbox with a list observes":       {"sandbox", "", []string{"203.0.113.0/24"}, domain.IPModeObserve},
		"live can ask to observe first":      {"live", "observe", []string{"203.0.113.0/24"}, domain.IPModeObserve},
		"sandbox can ask to enforce":         {"sandbox", "enforce", []string{"2001:db8::/32"}, domain.IPModeEnforce},
	} {
		c, _ := e.createWithIPs(t, tc.env, tc.mode, tc.cidrs...)
		if c.IPMode != tc.want {
			t.Errorf("%s: mode = %q, want %q", name, c.IPMode, tc.want)
		}
	}
	for name, in := range map[string]CredentialInput{
		"enforce needs a list": {Environment: "live", Name: "x", Scopes: []string{"ledger:read"}, IPMode: "enforce"},
		"unknown mode":         {Environment: "live", Name: "x", Scopes: []string{"ledger:read"}, IPMode: "block", AllowedCIDRs: []string{"1.2.3.4"}},
		"malformed cidr":       {Environment: "live", Name: "x", Scopes: []string{"ledger:read"}, AllowedCIDRs: []string{"1.2.3.4/40"}},
		"the whole internet":   {Environment: "live", Name: "x", Scopes: []string{"ledger:read"}, AllowedCIDRs: []string{"0.0.0.0/0"}},
	} {
		_, _, err := e.svc.Create(context.Background(), e.tenant.ID, "admin", in)
		var ve ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: err = %v, want ValidationError", name, err)
		}
	}
}

func TestEnforceRefusesAnAddressOutsideTheList(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.createWithIPs(t, "live", "", "203.0.113.0/24", "2001:db8:ab::/48")
	ctx := context.Background()

	for _, ip := range []string{"203.0.113.50", "2001:db8:ab::7", "::ffff:203.0.113.9"} {
		if _, err := e.svc.Verify(ctx, e.fromIP(c, secret, ip)); err != nil {
			t.Errorf("%s inside the list: %v", ip, err)
		}
	}
	for _, ip := range []string{"198.51.100.1", "2001:db8:ac::1", "", "not-an-ip"} {
		_, err := e.svc.Verify(ctx, e.fromIP(c, secret, ip))
		wantSigErr(t, err, httpx.CodeIPNotAllowed, http.StatusForbidden)
	}
	if len(e.repo.ipEvents) == 0 || e.repo.ipEvents["rejected 198.51.100.1"] != 1 || e.repo.ipEvents["rejected unknown"] != 2 {
		t.Errorf("rejections not recorded: %v", e.repo.ipEvents)
	}
	for k := range e.repo.ipEvents {
		if len(k) > 8 && k[:8] == "observed" {
			t.Errorf("enforce recorded an observation: %s", k)
		}
	}
}

func TestObserveLetsItPassButCounts(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.createWithIPs(t, "live", "observe", "203.0.113.0/24")
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := e.svc.Verify(ctx, e.fromIP(c, secret, "198.51.100.1")); err != nil {
			t.Fatalf("observe must not refuse: %v", err)
		}
	}
	if _, err := e.svc.Verify(ctx, e.fromIP(c, secret, "203.0.113.4")); err != nil {
		t.Fatal(err)
	}
	if e.repo.ipEvents["observed 198.51.100.1"] != 3 || len(e.repo.ipEvents) != 1 {
		t.Errorf("events = %v, want only 3x observed 198.51.100.1", e.repo.ipEvents)
	}
}

func TestNoListMeansAnyAddress(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "live")
	for _, ip := range []string{"", "198.51.100.1", "garbage"} {
		if _, err := e.svc.Verify(context.Background(), e.fromIP(c, secret, ip)); err != nil {
			t.Errorf("no list, ip %q: %v", ip, err)
		}
	}
	if len(e.repo.ipEvents) != 0 {
		t.Errorf("recorded events without a list: %v", e.repo.ipEvents)
	}
}

// The IP verdict is only given to a caller that proved the secret: a wrong
// signature from a foreign address stays signature_invalid, so the allow-list
// is not an oracle for a key id.
func TestIPVerdictNeedsAValidSignature(t *testing.T) {
	e := newCredEnv(t)
	c, _ := e.createWithIPs(t, "live", "", "203.0.113.0/24")
	_, err := e.svc.Verify(context.Background(), e.fromIP(c, "as_live_wrong_secret_wrong_secret_wrong_secret_wrong", "198.51.100.1"))
	wantSigErr(t, err, httpx.CodeSignatureInvalid, http.StatusUnauthorized)
	if len(e.repo.ipEvents) != 0 {
		t.Errorf("an unauthenticated caller wrote events: %v", e.repo.ipEvents)
	}
}

func TestUpdateIPAllowlist(t *testing.T) {
	e := newCredEnv(t)
	ctx := context.Background()
	c, secret := e.create(t, "live")
	list := func(s ...string) *[]string { return &s }

	// Nothing to enforce yet.
	if _, err := e.svc.UpdateIPAllowlist(ctx, e.tenant.ID, c.ID, nil, "enforce"); err == nil {
		t.Error("enforce on an empty list was accepted")
	}
	got, err := e.svc.UpdateIPAllowlist(ctx, e.tenant.ID, c.ID, list("203.0.113.0/24"), "enforce")
	if err != nil || got.IPMode != "enforce" || len(got.AllowedCIDRs) != 1 {
		t.Fatalf("update: %+v, %v", got, err)
	}
	_, err = e.svc.Verify(ctx, e.fromIP(c, secret, "198.51.100.1"))
	wantSigErr(t, err, httpx.CodeIPNotAllowed, http.StatusForbidden)

	// A mode alone keeps the list; a list alone keeps the mode.
	if got, err = e.svc.UpdateIPAllowlist(ctx, e.tenant.ID, c.ID, nil, "observe"); err != nil || got.IPMode != "observe" || len(got.AllowedCIDRs) != 1 {
		t.Fatalf("mode only: %+v, %v", got, err)
	}
	if _, err := e.svc.Verify(ctx, e.fromIP(c, secret, "198.51.100.1")); err != nil {
		t.Errorf("observe after switching: %v", err)
	}
	if got, err = e.svc.UpdateIPAllowlist(ctx, e.tenant.ID, c.ID, list("198.51.100.0/24"), ""); err != nil || got.IPMode != "observe" {
		t.Fatalf("list only: %+v, %v", got, err)
	}

	// Emptying the list drops enforce on its own.
	if _, err = e.svc.UpdateIPAllowlist(ctx, e.tenant.ID, c.ID, list("203.0.113.0/24"), "enforce"); err != nil {
		t.Fatal(err)
	}
	if got, err = e.svc.UpdateIPAllowlist(ctx, e.tenant.ID, c.ID, list(), ""); err != nil || got.IPMode != "observe" || len(got.AllowedCIDRs) != 0 {
		t.Fatalf("clear: %+v, %v", got, err)
	}

	// Tenant scoping and revoked credentials.
	if _, err := e.svc.UpdateIPAllowlist(ctx, uuid.New(), c.ID, list("1.2.3.4"), ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("cross-tenant update: %v", err)
	}
	if _, err := e.svc.ListIPEvents(ctx, uuid.New(), c.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("cross-tenant events: %v", err)
	}
	if err := e.svc.Revoke(ctx, e.tenant.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.UpdateIPAllowlist(ctx, e.tenant.ID, c.ID, list("1.2.3.4"), ""); err == nil {
		t.Error("edited a revoked credential")
	}
}

func TestRotationKeepsTheAllowlist(t *testing.T) {
	e := newCredEnv(t)
	c, _ := e.createWithIPs(t, "live", "", "203.0.113.0/24")
	next, _, err := e.svc.Rotate(context.Background(), e.tenant.ID, c.ID, "u", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if next.IPMode != domain.IPModeEnforce || len(next.AllowedCIDRs) != 1 || next.AllowedCIDRs[0] != "203.0.113.0/24" {
		t.Errorf("successor lost the policy: %+v", next)
	}
}
