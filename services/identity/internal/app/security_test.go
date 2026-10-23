// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

type fakeSecurity struct {
	rejections []Rejection
	notes      []string
}

func (f *fakeSecurity) RecordRejection(_ context.Context, r Rejection) error {
	f.rejections = append(f.rejections, r)
	return nil
}
func (f *fakeSecurity) NoteCredentialIP(_ context.Context, c domain.APICredential, ip string) error {
	f.notes = append(f.notes, c.ID.String()+"|"+ip)
	return nil
}
func (f *fakeSecurity) ListSecurityAlerts(context.Context, uuid.UUID, int) ([]domain.SecurityAlert, error) {
	return nil, nil
}
func (f *fakeSecurity) PurgeRejectionCounters(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func TestVerifyReportsRefusalsAndNewAddresses(t *testing.T) {
	e := newCredEnv(t)
	sec := &fakeSecurity{}
	e.svc.WithSecurity(sec)
	c, secret := e.create(t, "live")
	ctx := context.Background()
	withIP := func(ip string) func(*reqsig.VerifyRequest) {
		return func(v *reqsig.VerifyRequest) { v.ClientIP = ip }
	}

	// Accepted: the first request from an address is noted, the next ones are not.
	for i := 0; i < 3; i++ {
		if _, err := e.svc.Verify(ctx, e.signed(c, secret, withIP("203.0.113.5"))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.Verify(ctx, e.signed(c, secret, withIP("203.0.113.6"))); err != nil {
		t.Fatal(err)
	}
	if len(sec.notes) != 2 {
		t.Fatalf("noted %v, want one per distinct address", sec.notes)
	}

	// A wrong signature for a known key is attributed to the credential.
	_, err := e.svc.Verify(ctx, e.signed(c, "as_live_WRONGSECRETWRONGSECRETWRONGSECRETWRONGSECRET", withIP("198.51.100.9")))
	wantSigErr(t, err, httpx.CodeSignatureInvalid, http.StatusUnauthorized)
	if len(sec.rejections) != 1 || sec.rejections[0].Credential == nil || sec.rejections[0].Credential.ID != c.ID ||
		sec.rejections[0].ClientIP != "198.51.100.9" || sec.rejections[0].Code != httpx.CodeSignatureInvalid {
		t.Fatalf("rejections = %+v", sec.rejections)
	}

	// An unknown key id is recorded without a credential.
	_, err = e.svc.Verify(ctx, e.signed(c, secret, func(v *reqsig.VerifyRequest) {
		v.APIKey, v.ClientIP = "ak_live_NOSUCHKEYNOSUCHKEY01", "198.51.100.9"
	}))
	wantSigErr(t, err, httpx.CodeSignatureInvalid, http.StatusUnauthorized)
	if len(sec.rejections) != 2 || sec.rejections[1].Credential != nil || sec.rejections[1].KeyID != "ak_live_NOSUCHKEYNOSUCHKEY01" {
		t.Fatalf("rejections = %+v", sec.rejections)
	}

	// An outage of the service is not a refusal.
	e.svc.cipher = nil
	_, _ = e.svc.Verify(ctx, e.signed(c, secret, nil))
	if len(sec.rejections) != 2 {
		t.Fatalf("a 503 was recorded as a rejection: %+v", sec.rejections)
	}
}
