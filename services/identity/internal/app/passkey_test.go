// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/testauthn"
)

const (
	testRPID   = "localhost"
	testOrigin = "http://localhost:3000"
)

// ---- Fake repository ---------------------------------------------------------

type fakePasskeys struct {
	mu        sync.Mutex
	keys      map[uuid.UUID][]domain.Passkey // user -> live passkeys
	ceremony  map[uuid.UUID][]byte
	audited   []string
	revokedBy []uuid.UUID
}

func newFakePasskeys() *fakePasskeys {
	return &fakePasskeys{keys: map[uuid.UUID][]domain.Passkey{}, ceremony: map[uuid.UUID][]byte{}}
}

func (f *fakePasskeys) ListPasskeys(_ context.Context, _, u uuid.UUID) ([]domain.Passkey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.Passkey(nil), f.keys[u]...), nil
}

func (f *fakePasskeys) SaveCeremony(_ context.Context, _, _ uuid.UUID, _ string, data []byte, _ time.Time) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := uuid.New()
	f.ceremony[id] = data
	return id, nil
}

func (f *fakePasskeys) TakeCeremony(_ context.Context, _, _, id uuid.UUID, _ string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.ceremony[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	delete(f.ceremony, id)
	return d, nil
}

func (f *fakePasskeys) AddPasskey(_ context.Context, _, u uuid.UUID, credID, cred []byte, name string) (domain.Passkey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := domain.Passkey{ID: uuid.New(), CredentialID: credID, Credential: cred, Name: name}
	f.keys[u] = append(f.keys[u], p)
	f.audited = append(f.audited, "2fa.passkey_added")
	return p, nil
}

func (f *fakePasskeys) RevokePasskey(_ context.Context, _, u, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, p := range f.keys[u] {
		if p.ID == id {
			f.keys[u] = append(f.keys[u][:i:i], f.keys[u][i+1:]...)
			f.audited = append(f.audited, "2fa.passkey_revoked")
			return nil
		}
	}
	return domain.ErrNotFound
}

func (f *fakePasskeys) TouchPasskey(_ context.Context, _, u uuid.UUID, credID, cred []byte, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, p := range f.keys[u] {
		if string(p.CredentialID) == string(credID) {
			f.keys[u][i].Credential = cred
			f.audited = append(f.audited, action)
			return nil
		}
	}
	return domain.ErrNotFound
}

// ---- Environment ---------------------------------------------------------------

type pkEnv struct {
	*tfEnv
	pk *fakePasskeys
}

func newPKEnv(t *testing.T) *pkEnv {
	t.Helper()
	e := newTFEnv(t, testCipher(t))
	wa, err := webauthn.New(&webauthn.Config{RPID: testRPID, RPDisplayName: "LedgerCore", RPOrigins: []string{testOrigin}})
	if err != nil {
		t.Fatal(err)
	}
	pk := newFakePasskeys()
	e.svc.WithPasskeys(pk, wa)
	return &pkEnv{tfEnv: e, pk: pk}
}

// active returns an Authenticated for a user with TOTP, in a session that
// already passed its second factor.
func (e *pkEnv) active(t *testing.T, email string) (Authenticated, string) {
	t.Helper()
	e.activeUser(t, nil, email, domain.RoleOwner)
	secret, _ := e.enrolled(t, email)
	*e.clock = e.clock.Add(domain.TOTPPeriod)
	cookie := e.activeCookie(t, email, secret)
	au, err := e.svc.AuthenticatePending(context.Background(), cookie)
	if err != nil {
		t.Fatal(err)
	}
	return au, secret
}

// addPasskey registers k for au (consumes the next TOTP step).
func (e *pkEnv) addPasskey(t *testing.T, au Authenticated, secret string, k *testauthn.Key, name string) domain.Passkey {
	t.Helper()
	ctx := context.Background()
	id, creation, err := e.svc.BeginPasskeyRegistration(ctx, au, e.code(secret), "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.FinishPasskeyRegistration(ctx, au, id, name, k.Register(t, creation.Response))
	if err != nil {
		t.Fatal(err)
	}
	*e.clock = e.clock.Add(domain.TOTPPeriod)
	return p
}

// ---- Tests ---------------------------------------------------------------------

func TestPasskeyRegistersAndServesLoginAndStepUp(t *testing.T) {
	e := newPKEnv(t)
	ctx := context.Background()
	au, secret := e.active(t, "ana@example.com")
	k := testauthn.New(t, testRPID, testOrigin)
	p := e.addPasskey(t, au, secret, k, "  Laptop  ")
	if p.Name != "Laptop" {
		t.Errorf("name %q", p.Name)
	}

	// Login: the password opens a password_verified session, the passkey activates it.
	res, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "3.3.3.3")
	if err != nil {
		t.Fatal(err)
	}
	pending, _ := e.svc.AuthenticatePending(ctx, res.Cookie)
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err == nil {
		t.Fatal("session usable before the second factor")
	}
	id, assertion, err := e.svc.BeginPasskeyAssertion(ctx, pending)
	if err != nil {
		t.Fatal(err)
	}
	cred := k.Assert(t, assertion.Response, testOrigin)
	if _, err := e.svc.VerifySecondFactor(ctx, pending, SecondFactorInput{Passkey: &PasskeyAssertion{ChallengeID: id, Credential: cred}}, "3.3.3.3"); err != nil {
		t.Fatalf("login with a passkey: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err != nil {
		t.Errorf("not active after the passkey: %v", err)
	}
	// The same answer cannot be replayed: the challenge was consumed.
	pending2, _ := e.svc.AuthenticatePending(ctx, mustLogin(t, e, "ana@example.com"))
	if _, err := e.svc.VerifySecondFactor(ctx, pending2, SecondFactorInput{Passkey: &PasskeyAssertion{ChallengeID: id, Credential: cred}}, "3.3.3.3"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("replayed assertion: %v", err)
	}

	// Step-up with the passkey from the active session.
	active, _ := e.svc.AuthenticatePending(ctx, res.Cookie)
	id, assertion, err = e.svc.BeginPasskeyAssertion(ctx, active)
	if err != nil {
		t.Fatal(err)
	}
	cred = k.Assert(t, assertion.Response, testOrigin)
	tok, err := e.svc.StepUp(ctx, active, SecondFactorInput{Passkey: &PasskeyAssertion{ChallengeID: id, Credential: cred}}, "3.3.3.3")
	if err != nil || tok.AccessToken == "" {
		t.Fatalf("step-up with a passkey: %v %+v", err, tok)
	}
	got := e.pk.audited
	if len(got) < 3 || got[len(got)-1] != "2fa.step_up" || got[len(got)-2] != "2fa.verified" {
		t.Errorf("audit trail %v", got)
	}
}

func mustLogin(t *testing.T, e *pkEnv, email string) string {
	t.Helper()
	res, err := e.svc.Login(context.Background(), email, goodPassword, "4.4.4.4")
	if err != nil {
		t.Fatal(err)
	}
	return res.Cookie
}

func TestPasskeyRefusesWrongOriginForeignKeyAndClone(t *testing.T) {
	e := newPKEnv(t)
	ctx := context.Background()
	au, secret := e.active(t, "ana@example.com")
	k := testauthn.New(t, testRPID, testOrigin)
	e.addPasskey(t, au, secret, k, "Laptop")

	try := func(sign func(options any) []byte) error {
		pending, _ := e.svc.AuthenticatePending(ctx, mustLogin(t, e, "ana@example.com"))
		id, assertion, err := e.svc.BeginPasskeyAssertion(ctx, pending)
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.svc.VerifySecondFactor(ctx, pending, SecondFactorInput{Passkey: &PasskeyAssertion{ChallengeID: id, Credential: sign(assertion.Response)}}, "5.5.5.5")
		return err
	}
	if err := try(func(o any) []byte { return k.Assert(t, o, "https://evil.example") }); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("assertion from another origin: %v", err)
	}
	stranger := testauthn.New(t, testRPID, testOrigin)
	stranger.CredID = k.CredID // same id, different private key: the signature cannot verify
	if err := try(func(o any) []byte { return stranger.Assert(t, o, testOrigin) }); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("assertion signed by another key: %v", err)
	}
	if err := try(func(o any) []byte { return k.Assert(t, o, testOrigin) }); err != nil {
		t.Fatalf("the real key after the failures: %v", err)
	}
	// A counter that does not advance means a cloned authenticator.
	k.Count = 0
	if err := try(func(o any) []byte { return k.Assert(t, o, testOrigin) }); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("cloned authenticator: %v", err)
	}
}

func TestPasskeyRevocationAndRules(t *testing.T) {
	e := newPKEnv(t)
	ctx := context.Background()
	au, secret := e.active(t, "ana@example.com")

	// No passkey yet: nothing to assert with.
	if _, _, err := e.svc.BeginPasskeyAssertion(ctx, au); !errors.Is(err, ErrNoPasskey) {
		t.Errorf("assertion without passkeys: %v", err)
	}
	// Registering needs a fresh TOTP code, not any code.
	if _, _, err := e.svc.BeginPasskeyRegistration(ctx, au, "000000", "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("registration with a wrong code: %v", err)
	}
	// ...and an active session.
	pending, _ := e.svc.AuthenticatePending(ctx, mustLogin(t, e, "ana@example.com"))
	if _, _, err := e.svc.BeginPasskeyRegistration(ctx, pending, e.code(secret), "1.1.1.1"); !errors.Is(err, ErrWrongSessionState) {
		t.Errorf("registration from a pending session: %v", err)
	}

	k1, k2 := testauthn.New(t, testRPID, testOrigin), testauthn.New(t, testRPID, testOrigin)
	p1 := e.addPasskey(t, au, secret, k1, "")
	e.addPasskey(t, au, secret, k2, "Phone")
	list, _ := e.svc.ListPasskeys(ctx, au)
	if len(list) != 2 || list[0].Name != "Passkey" {
		t.Fatalf("passkeys %+v", list)
	}
	st, _ := e.svc.TwoFactorStatus(ctx, au)
	if st.Passkeys != 2 {
		t.Errorf("status passkeys=%d", st.Passkeys)
	}

	// Revoked: gone from the list and its assertion no longer verifies.
	id, assertion, err := e.svc.BeginPasskeyAssertion(ctx, au)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RevokePasskey(ctx, au, p1.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RevokePasskey(ctx, au, p1.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("revoking twice: %v", err)
	}
	_, err = e.svc.StepUp(ctx, au, SecondFactorInput{Passkey: &PasskeyAssertion{ChallengeID: id, Credential: k1.Assert(t, assertion.Response, testOrigin)}}, "1.1.1.1")
	if !errors.Is(err, ErrInvalidCode) {
		t.Errorf("revoked passkey still works: %v", err)
	}
	if list, _ = e.svc.ListPasskeys(ctx, au); len(list) != 1 {
		t.Errorf("after revoking: %+v", list)
	}
}

func TestPasskeyUnconfiguredIsInert(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	au := e.pending(t, "ana@example.com")
	if _, _, err := e.svc.BeginPasskeyAssertion(ctx, au); !errors.Is(err, ErrNoPasskey) {
		t.Errorf("assertion with passkeys off: %v", err)
	}
	if list, err := e.svc.ListPasskeys(ctx, au); err != nil || len(list) != 0 {
		t.Errorf("list with passkeys off: %v %v", list, err)
	}
}
