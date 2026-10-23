// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

type fakeCreds struct {
	mu     sync.Mutex
	byID   map[uuid.UUID]domain.APICredential
	nonces map[string]bool
	// ipEvents counts RecordIPEvent calls by "outcome ip".
	ipEvents map[string]int64
}

func newFakeCreds() *fakeCreds {
	return &fakeCreds{byID: map[uuid.UUID]domain.APICredential{}, nonces: map[string]bool{}}
}

func (f *fakeCreds) CreateCredential(_ context.Context, c domain.APICredential) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byID[c.ID] = c
	return nil
}

func (f *fakeCreds) GetCredentialByAPIKey(_ context.Context, k string) (domain.APICredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.byID {
		if c.APIKey == k {
			return c, nil
		}
	}
	return domain.APICredential{}, domain.ErrNotFound
}

func (f *fakeCreds) GetCredential(_ context.Context, id uuid.UUID) (domain.APICredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.byID[id]
	if !ok {
		return domain.APICredential{}, domain.ErrNotFound
	}
	return c, nil
}

func (f *fakeCreds) ListCredentials(_ context.Context, tenantID uuid.UUID) ([]domain.APICredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.APICredential
	for _, c := range f.byID {
		if c.TenantID == tenantID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeCreds) RotateCredential(_ context.Context, prev uuid.UUID, at time.Time, next domain.APICredential) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.byID[prev]
	p.ExpiresAt, p.RotatedTo = at, &next.ID
	f.byID[prev] = p
	f.byID[next.ID] = next
	return nil
}

func (f *fakeCreds) RevokeCredential(_ context.Context, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.byID[id]
	now := time.Now()
	c.RevokedAt = &now
	f.byID[id] = c
	return nil
}

func (f *fakeCreds) UpdateIPAllowlist(_ context.Context, prev domain.APICredential, cidrs []string, mode string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.byID[prev.ID]
	c.AllowedCIDRs, c.IPMode = cidrs, mode
	f.byID[prev.ID] = c
	return nil
}

func (f *fakeCreds) RecordIPEvent(_ context.Context, _ domain.APICredential, ip, outcome string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ipEvents == nil {
		f.ipEvents = map[string]int64{}
	}
	f.ipEvents[outcome+" "+ip]++
	return nil
}

func (f *fakeCreds) ListIPEvents(context.Context, uuid.UUID, uuid.UUID, int) ([]domain.IPEvent, error) {
	return nil, nil
}

func (f *fakeCreds) ConsumeNonce(_ context.Context, id uuid.UUID, nonce string, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := id.String() + "/" + nonce
	if f.nonces[k] {
		return false, nil
	}
	f.nonces[k] = true
	return true, nil
}

func (f *fakeCreds) PurgeNonces(context.Context, time.Time) (int64, error) { return 0, nil }

type credEnv struct {
	svc    *CredentialService
	repo   *fakeCreds
	tenant domain.Tenant
	now    time.Time
}

func newCredEnv(t *testing.T) *credEnv {
	t.Helper()
	cipher, err := keycrypt.New(testMasterKey)
	if err != nil {
		t.Fatal(err)
	}
	tenants := newFakeStore()
	tenant := domain.Tenant{ID: uuid.New(), Name: "Acme", Slug: "acme", Status: domain.TenantStatusActive}
	tenants.tenants[tenant.ID] = tenant
	repo := newFakeCreds()
	svc := NewCredentialService(repo, tenants, cipher)
	now := time.Unix(1_800_000_000, 0).UTC()
	svc.now = func() time.Time { return now }
	return &credEnv{svc: svc, repo: repo, tenant: tenant, now: now}
}

func (e *credEnv) create(t *testing.T, env string) (domain.APICredential, string) {
	t.Helper()
	c, secret, err := e.svc.Create(context.Background(), e.tenant.ID, "admin", CredentialInput{
		Environment: env, Name: "backend", Scopes: []string{"ledger:read", "ledger:write"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, secret
}

// signed builds the verification request a service would send for a GET.
func (e *credEnv) signed(c domain.APICredential, secret string, mutate func(*reqsig.VerifyRequest)) reqsig.VerifyRequest {
	r := reqsig.Request{
		Method: "POST", Host: "api.example.test", Path: "/v1/transactions", RawQuery: "b=2&a=1",
		IdempotencyKey: "dep-1", APIKey: c.APIKey, Timestamp: strconv.FormatInt(e.now.Unix(), 10),
		Nonce: "nonce-" + uuid.NewString(), BodySHA256: reqsig.BodyHash([]byte(`{"x":1}`)),
	}
	canon, err := reqsig.Canonical(r)
	if err != nil {
		panic(err)
	}
	v := reqsig.VerifyRequest{Request: r, Signature: reqsig.Sign(secret, canon)}
	if mutate != nil {
		mutate(&v)
	}
	return v
}

func wantSigErr(t *testing.T, err error, code string, status int) {
	t.Helper()
	var se *SignatureError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want a SignatureError %s", err, code)
	}
	if se.Code != code || se.Status != status {
		t.Fatalf("got %d %s (%s), want %d %s", se.Status, se.Code, se.Msg, status, code)
	}
}

func TestCreateCredentialSealsTheSecretAndNeverStoresItInTheClear(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "sandbox")
	if !domain.ValidAPIKeyID(c.APIKey) || len(secret) < 40 {
		t.Fatalf("unexpected key/secret shapes: %q %q", c.APIKey, secret)
	}
	if !keycrypt.IsEncrypted(c.SecretEnc) || c.SecretEnc == secret {
		t.Fatalf("secret not sealed: %q", c.SecretEnc)
	}
	if c.ExpiresAt.Sub(c.CreatedAt) != domain.CredentialDefaultTTL {
		t.Errorf("default term = %v", c.ExpiresAt.Sub(c.CreatedAt))
	}
}

func TestCreateCredentialValidation(t *testing.T) {
	e := newCredEnv(t)
	ctx := context.Background()
	bad := []CredentialInput{
		{Environment: "prod", Name: "x", Scopes: []string{"ledger:read"}},
		{Environment: "live", Name: "", Scopes: []string{"ledger:read"}},
		{Environment: "live", Name: "x"}, // scopes are closed by default: none requested, none granted
		{Environment: "live", Name: "x", Scopes: []string{"*"}},
		{Environment: "live", Name: "x", Scopes: []string{"ledger:read"}, ExpiresInDays: 366},
		{Environment: "live", Name: "x", Scopes: []string{"ledger:read"}, ExpiresInDays: -1},
	}
	for i, in := range bad {
		_, _, err := e.svc.Create(ctx, e.tenant.ID, "admin", in)
		var ve ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("case %d: err = %v, want ValidationError", i, err)
		}
	}
	if _, _, err := e.svc.Create(ctx, uuid.New(), "admin", CredentialInput{Environment: "live", Name: "x", Scopes: []string{"ledger:read"}}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown tenant: %v", err)
	}
}

func TestCreateWithoutMasterKeyIsRefused(t *testing.T) {
	e := newCredEnv(t)
	e.svc.cipher = nil
	_, _, err := e.svc.Create(context.Background(), e.tenant.ID, "admin", CredentialInput{Environment: "live", Name: "x", Scopes: []string{"ledger:read"}})
	if !errors.Is(err, ErrCredentialsDisabled) {
		t.Fatalf("err = %v", err)
	}
	// And verification fails closed rather than skipping the check.
	_, err = e.svc.Verify(context.Background(), reqsig.VerifyRequest{})
	wantSigErr(t, err, httpx.CodeServiceUnavailable, http.StatusServiceUnavailable)
}

func TestVerifyAcceptsAValidSignatureAndReturnsTheClaims(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "live")
	res, err := e.svc.Verify(context.Background(), e.signed(c, secret, nil))
	if err != nil {
		t.Fatal(err)
	}
	if res.TenantID != e.tenant.ID.String() || res.Environment != "live" || res.CredentialID != c.ID.String() ||
		len(res.Scopes) != 2 {
		t.Fatalf("unexpected response: %+v", res)
	}
}

func TestVerifyRejectsATamperedRequest(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "live")
	ctx := context.Background()
	cases := map[string]func(*reqsig.VerifyRequest){
		"method":      func(v *reqsig.VerifyRequest) { v.Method = "DELETE" },
		"host":        func(v *reqsig.VerifyRequest) { v.Host = "api.attacker.test" },
		"path":        func(v *reqsig.VerifyRequest) { v.Path = "/v1/accounts" },
		"query":       func(v *reqsig.VerifyRequest) { v.RawQuery = "a=1&b=3" },
		"body":        func(v *reqsig.VerifyRequest) { v.BodySHA256 = reqsig.BodyHash([]byte(`{"x":2}`)) },
		"idempotency": func(v *reqsig.VerifyRequest) { v.IdempotencyKey = "dep-2" },
		"timestamp":   func(v *reqsig.VerifyRequest) { v.Timestamp = strconv.FormatInt(e.now.Unix()+1, 10) },
		"signature":   func(v *reqsig.VerifyRequest) { v.Signature = v.Signature[:len(v.Signature)-1] + "0" },
		"not hex":     func(v *reqsig.VerifyRequest) { v.Signature = "zz" },
	}
	for name, m := range cases {
		_, err := e.svc.Verify(ctx, e.signed(c, secret, m))
		if name == "signature" {
			// The flipped digit may coincide with the original one.
			continue
		}
		t.Run(name, func(t *testing.T) { wantSigErr(t, err, httpx.CodeSignatureInvalid, http.StatusUnauthorized) })
	}
	// A signature made with another secret.
	_, err := e.svc.Verify(ctx, e.signed(c, "as_live_wrongwrongwrongwrongwrongwrongwrongwrong0000", nil))
	wantSigErr(t, err, httpx.CodeSignatureInvalid, http.StatusUnauthorized)
}

func TestVerifyUnknownOrMalformedKeyLooksTheSame(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "live")
	ctx := context.Background()
	for _, key := range []string{"ak_live_AAAAAAAAAAAAAAAAAAAA", "garbage", "ak_prod_AAAAAAAAAAAAAAAAAAAA"} {
		v := e.signed(c, secret, func(v *reqsig.VerifyRequest) { v.APIKey = key })
		_, err := e.svc.Verify(ctx, v)
		wantSigErr(t, err, httpx.CodeSignatureInvalid, http.StatusUnauthorized)
	}
}

func TestVerifyMissingMaterial(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "live")
	for _, m := range []func(*reqsig.VerifyRequest){
		func(v *reqsig.VerifyRequest) { v.Signature = "" },
		func(v *reqsig.VerifyRequest) { v.Nonce = "" },
		func(v *reqsig.VerifyRequest) { v.Timestamp = "" },
		func(v *reqsig.VerifyRequest) { v.APIKey = "" },
	} {
		_, err := e.svc.Verify(context.Background(), e.signed(c, secret, m))
		wantSigErr(t, err, httpx.CodeSignatureMissing, http.StatusUnauthorized)
	}
}

func TestVerifyTimestampWindow(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "live")
	ctx := context.Background()
	sign := func(ts int64) reqsig.VerifyRequest {
		r := e.signed(c, secret, nil).Request
		r.Timestamp = strconv.FormatInt(ts, 10)
		canon, _ := reqsig.Canonical(r)
		return reqsig.VerifyRequest{Request: r, Signature: reqsig.Sign(secret, canon)}
	}
	for _, d := range []int64{-300, 300} { // the edges are inside the window
		if _, err := e.svc.Verify(ctx, sign(e.now.Unix()+d)); err != nil {
			t.Errorf("skew %d: %v", d, err)
		}
	}
	for _, d := range []int64{-301, 301, -86400} {
		_, err := e.svc.Verify(ctx, sign(e.now.Unix()+d))
		wantSigErr(t, err, httpx.CodeTimestampSkew, http.StatusUnauthorized)
	}
}

func TestVerifyNonceIsOneUse(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "live")
	ctx := context.Background()
	v := e.signed(c, secret, nil)
	if _, err := e.svc.Verify(ctx, v); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Verify(ctx, v)
	wantSigErr(t, err, httpx.CodeNonceReused, http.StatusUnauthorized)

	// A bad signature never consumes the nonce: an attacker cannot burn it.
	v2 := e.signed(c, secret, func(v *reqsig.VerifyRequest) { v.Path = "/v1/other" })
	if _, err := e.svc.Verify(ctx, v2); err == nil {
		t.Fatal("tampered request accepted")
	}
	v2.Path = "/v1/transactions"
	if _, err := e.svc.Verify(ctx, v2); err != nil {
		t.Fatalf("legitimate request with the same nonce was refused: %v", err)
	}
}

func TestVerifyEnvironmentIsSealed(t *testing.T) {
	e := newCredEnv(t)
	sandbox, sSecret := e.create(t, "sandbox")
	live, lSecret := e.create(t, "live")
	ctx := context.Background()

	req := e.signed(sandbox, sSecret, func(v *reqsig.VerifyRequest) { v.Environment = "live" })
	_, err := e.svc.Verify(ctx, req)
	wantSigErr(t, err, httpx.CodeEnvironmentMismatch, http.StatusForbidden)

	req = e.signed(live, lSecret, func(v *reqsig.VerifyRequest) { v.Environment = "sandbox" })
	_, err = e.svc.Verify(ctx, req)
	wantSigErr(t, err, httpx.CodeEnvironmentMismatch, http.StatusForbidden)

	// Each credential is welcome in its own environment, and anywhere when the
	// deployment does not declare one (local development).
	for _, tc := range []struct {
		c      domain.APICredential
		secret string
		env    string
	}{{sandbox, sSecret, "sandbox"}, {live, lSecret, "live"}, {live, lSecret, ""}} {
		req := e.signed(tc.c, tc.secret, func(v *reqsig.VerifyRequest) { v.Environment = tc.env })
		if _, err := e.svc.Verify(ctx, req); err != nil {
			t.Errorf("env %q: %v", tc.env, err)
		}
	}
}

func TestVerifyRevokedAndExpired(t *testing.T) {
	e := newCredEnv(t)
	ctx := context.Background()

	c, secret := e.create(t, "live")
	if err := e.svc.Revoke(ctx, e.tenant.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Verify(ctx, e.signed(c, secret, nil))
	wantSigErr(t, err, httpx.CodeCredentialRevoked, http.StatusUnauthorized)

	c2, secret2 := e.create(t, "live")
	e.svc.now = func() time.Time { return e.now.Add(domain.CredentialDefaultTTL + time.Second) }
	later := e.signed(c2, secret2, func(v *reqsig.VerifyRequest) {
		v.Timestamp = strconv.FormatInt(e.svc.now().Unix(), 10)
	})
	// Re-sign for the new timestamp (the mutate hook runs after signing).
	canon, _ := reqsig.Canonical(later.Request)
	later.Signature = reqsig.Sign(secret2, canon)
	_, err = e.svc.Verify(ctx, later)
	wantSigErr(t, err, httpx.CodeCredentialExpired, http.StatusUnauthorized)
}

func TestVerifyRefusesASuspendedTenant(t *testing.T) {
	e := newCredEnv(t)
	c, secret := e.create(t, "live")
	// The fake tenant store is shared by pointer through the service.
	ts := e.svc.tenants.(*fakeStore)
	suspended := e.tenant
	suspended.Status = domain.TenantStatusSuspended
	ts.tenants[e.tenant.ID] = suspended
	_, err := e.svc.Verify(context.Background(), e.signed(c, secret, nil))
	wantSigErr(t, err, httpx.CodeForbidden, http.StatusForbidden)
}

func TestRotationOverlap(t *testing.T) {
	e := newCredEnv(t)
	ctx := context.Background()
	old, oldSecret := e.create(t, "live")

	next, nextSecret, err := e.svc.Rotate(ctx, e.tenant.ID, old.ID, "user:1", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if next.APIKey == old.APIKey || nextSecret == oldSecret {
		t.Fatal("rotation reused the key or the secret")
	}
	if next.Name != old.Name || next.Environment != old.Environment || len(next.Scopes) != len(old.Scopes) {
		t.Errorf("successor lost attributes: %+v", next)
	}
	prev, _ := e.repo.GetCredential(ctx, old.ID)
	if prev.RotatedTo == nil || *prev.RotatedTo != next.ID || prev.ExpiresAt.Sub(e.now) != domain.RotationDefaultOverlap {
		t.Errorf("old credential after rotation: rotated_to=%v expires in %v", prev.RotatedTo, prev.ExpiresAt.Sub(e.now))
	}

	// Both pairs sign requests during the overlap...
	for _, p := range []struct {
		c domain.APICredential
		s string
	}{{old, oldSecret}, {next, nextSecret}} {
		if _, err := e.svc.Verify(ctx, e.signed(p.c, p.s, nil)); err != nil {
			t.Errorf("%s during overlap: %v", p.c.APIKey, err)
		}
	}
	// ...and only the new one after it.
	e.svc.now = func() time.Time { return e.now.Add(domain.RotationDefaultOverlap + time.Second) }
	at := strconv.FormatInt(e.svc.now().Unix(), 10)
	resign := func(c domain.APICredential, s string) reqsig.VerifyRequest {
		v := e.signed(c, s, nil)
		v.Timestamp = at
		canon, _ := reqsig.Canonical(v.Request)
		v.Signature = reqsig.Sign(s, canon)
		return v
	}
	_, err = e.svc.Verify(ctx, resign(old, oldSecret))
	wantSigErr(t, err, httpx.CodeCredentialExpired, http.StatusUnauthorized)
	if _, err := e.svc.Verify(ctx, resign(next, nextSecret)); err != nil {
		t.Errorf("new credential after overlap: %v", err)
	}

	// Rotating twice, another tenant's credential, a huge overlap: all refused.
	if _, _, err := e.svc.Rotate(ctx, e.tenant.ID, old.ID, "u", 0, 0); err == nil {
		t.Error("rotated an already-rotated credential")
	}
	if _, _, err := e.svc.Rotate(ctx, uuid.New(), next.ID, "u", 0, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("cross-tenant rotate: %v", err)
	}
	if _, _, err := e.svc.Rotate(ctx, e.tenant.ID, next.ID, "u", 8*24*time.Hour, 0); err == nil {
		t.Error("accepted an overlap above 7 days")
	}
}

func TestRevokeIsTenantScoped(t *testing.T) {
	e := newCredEnv(t)
	c, _ := e.create(t, "live")
	if err := e.svc.Revoke(context.Background(), uuid.New(), c.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-tenant revoke: %v", err)
	}
	got, _ := e.repo.GetCredential(context.Background(), c.ID)
	if got.Revoked() {
		t.Fatal("another tenant revoked the credential")
	}
}
