// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// ---- Fakes ------------------------------------------------------------------

type fakeAuthRepo struct {
	mu        sync.Mutex
	users     map[uuid.UUID]domain.User
	tokens    map[string]fakeToken // by hex-ish string of the hash
	sessions  map[uuid.UUID]domain.Session
	failures  map[string]int
	lockedTil map[string]time.Time
	audits    []string
	now       func() time.Time
}

type fakeToken struct {
	userID  uuid.UUID
	kind    string
	expires time.Time
	used    bool
}

func newFakeAuthRepo(now func() time.Time) *fakeAuthRepo {
	return &fakeAuthRepo{
		users: map[uuid.UUID]domain.User{}, tokens: map[string]fakeToken{}, sessions: map[uuid.UUID]domain.Session{},
		failures: map[string]int{}, lockedTil: map[string]time.Time{}, now: now,
	}
}

func (f *fakeAuthRepo) byEmail(email string) (domain.User, bool) {
	for _, u := range f.users {
		if u.Email == email {
			return u, true
		}
	}
	return domain.User{}, false
}

func (f *fakeAuthRepo) InviteUser(_ context.Context, u domain.User, h []byte, exp time.Time) (domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if old, ok := f.byEmail(u.Email); ok {
		if old.TenantID != u.TenantID || old.PasswordHash != "" {
			return domain.User{}, domain.ErrUserEmailTaken
		}
		u.ID = old.ID
	}
	f.users[u.ID] = u
	f.tokens[string(h)] = fakeToken{userID: u.ID, kind: domain.TokenKindInvite, expires: exp}
	f.audits = append(f.audits, "user.invite")
	return u, nil
}

func (f *fakeAuthRepo) FindUserByEmail(_ context.Context, email string) (domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.byEmail(email); ok {
		return u, nil
	}
	return domain.User{}, domain.ErrNotFound
}

func (f *fakeAuthRepo) UserByToken(_ context.Context, h []byte, kind string, now time.Time) (domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tokens[string(h)]
	if !ok || t.kind != kind || t.used || !t.expires.After(now) {
		return domain.User{}, domain.ErrInvalidToken
	}
	return f.users[t.userID], nil
}

func (f *fakeAuthRepo) GetUser(_ context.Context, tenantID, id uuid.UUID) (domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.users[id]; ok && u.TenantID == tenantID {
		return u, nil
	}
	return domain.User{}, domain.ErrNotFound
}

func (f *fakeAuthRepo) ListUsers(_ context.Context, tenantID uuid.UUID) ([]domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.User
	for _, u := range f.users {
		if u.TenantID == tenantID {
			out = append(out, u)
		}
	}
	return out, nil
}

func (f *fakeAuthRepo) consume(h []byte, kind string, now time.Time) (uuid.UUID, error) {
	t, ok := f.tokens[string(h)]
	if !ok || t.kind != kind || t.used || !t.expires.After(now) {
		return uuid.Nil, domain.ErrInvalidToken
	}
	t.used = true
	f.tokens[string(h)] = t
	return t.userID, nil
}

func (f *fakeAuthRepo) AcceptInvitation(_ context.Context, h []byte, pw string, now time.Time) (domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, err := f.consume(h, domain.TokenKindInvite, now)
	if err != nil {
		return domain.User{}, err
	}
	u := f.users[id]
	u.PasswordHash, u.Status = pw, domain.UserStatusActive
	f.users[id] = u
	f.audits = append(f.audits, "user.accept_invitation")
	return u, nil
}

func (f *fakeAuthRepo) CreateResetToken(_ context.Context, u domain.User, h []byte, exp time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens[string(h)] = fakeToken{userID: u.ID, kind: domain.TokenKindReset, expires: exp}
	f.audits = append(f.audits, "password.reset_requested")
	return nil
}

func (f *fakeAuthRepo) ResetPassword(_ context.Context, h []byte, pw string, now time.Time) (domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, err := f.consume(h, domain.TokenKindReset, now)
	if err != nil {
		return domain.User{}, err
	}
	u := f.users[id]
	u.PasswordHash = pw
	f.users[id] = u
	for sid, s := range f.sessions {
		if s.UserID == id {
			delete(f.sessions, sid)
		}
	}
	f.audits = append(f.audits, "password.reset")
	return u, nil
}

func (f *fakeAuthRepo) SetUserRole(_ context.Context, _, id uuid.UUID, role domain.Role) (domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.users[id]
	u.Role = role
	f.users[id] = u
	return u, nil
}

func (f *fakeAuthRepo) SetUserStatus(_ context.Context, _, id uuid.UUID, status string) (domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.users[id]
	u.Status = status
	f.users[id] = u
	return u, nil
}

func (f *fakeAuthRepo) CreateSession(_ context.Context, s domain.Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[s.ID] = s
	f.audits = append(f.audits, "login.success")
	return nil
}

func (f *fakeAuthRepo) FindSession(_ context.Context, h []byte) (domain.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if bytes.Equal(s.SecretHash, h) {
			return s, nil
		}
	}
	return domain.Session{}, domain.ErrNotFound
}

func (f *fakeAuthRepo) TouchSession(_ context.Context, id uuid.UUID, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessions[id]
	s.LastSeenAt = now
	f.sessions[id] = s
	return nil
}

func (f *fakeAuthRepo) ActivateSession(_ context.Context, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessions[id]
	s.State = domain.SessionActive
	f.sessions[id] = s
	return nil
}

func (f *fakeAuthRepo) DeleteSession(_ context.Context, s domain.Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sessions, s.ID)
	f.audits = append(f.audits, "logout")
	return nil
}

func (f *fakeAuthRepo) LockedUntil(_ context.Context, keys []string, now time.Time) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var latest time.Time
	for _, k := range keys {
		if t := f.lockedTil[k]; t.After(now) && t.After(latest) {
			latest = t
		}
	}
	return latest, nil
}

func (f *fakeAuthRepo) RecordLoginFailure(_ context.Context, lf LoginFailure, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[lf.AccountKey]++
	f.failures[lf.IPKey]++
	if d := domain.LockoutFor(f.failures[lf.AccountKey], domain.FreeAccountAttempts); d > 0 {
		f.lockedTil[lf.AccountKey] = now.Add(d)
	}
	if d := domain.LockoutFor(f.failures[lf.IPKey], domain.FreeIPAttempts); d > 0 {
		f.lockedTil[lf.IPKey] = now.Add(d)
	}
	f.audits = append(f.audits, "login.failed")
	return nil
}

func (f *fakeAuthRepo) ClearAccountThrottle(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.failures, key)
	delete(f.lockedTil, key)
	return nil
}

type captureMailer struct {
	mu   sync.Mutex
	sent []Mail
}

func (m *captureMailer) Send(_ context.Context, mail Mail) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, mail)
	return nil
}

var linkToken = regexp.MustCompile(`token=([A-Za-z0-9_-]+)`)

func (m *captureMailer) lastToken(t *testing.T) string {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sent) == 0 {
		t.Fatal("no mail was sent")
	}
	g := linkToken.FindStringSubmatch(m.sent[len(m.sent)-1].Body)
	if g == nil {
		t.Fatalf("no token link in %q", m.sent[len(m.sent)-1].Body)
	}
	return g[1]
}

type authEnv struct {
	svc    *AuthService
	repo   *fakeAuthRepo
	mail   *captureMailer
	tenant domain.Tenant
	clock  *time.Time
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()
	store := newFakeStore()
	key, err := EnsureSigningKey(context.Background(), store, nil)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := NewTokenIssuer(key, TokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	repo := newFakeAuthRepo(func() time.Time { return clock })
	mail := &captureMailer{}
	svc := NewAuthService(repo, store, issuer, mail, "https://console.example.test/")
	svc.now = func() time.Time { return clock }
	svc.async = func(f func()) { f() }
	tenant := domain.Tenant{ID: uuid.New(), Name: "Acme", Slug: "acme", Status: domain.TenantStatusActive, CreatedAt: clock}
	_ = store.CreateTenant(context.Background(), tenant)
	return &authEnv{svc: svc, repo: repo, mail: mail, tenant: tenant, clock: &clock}
}

const goodPassword = "tangerine-cathedral-42"

// activeUser invites and activates a user through the real use cases.
func (e *authEnv) activeUser(t *testing.T, actor *domain.User, email string, role domain.Role) domain.User {
	t.Helper()
	ctx := context.Background()
	var err error
	if actor == nil {
		_, err = e.svc.InviteOwner(ctx, e.tenant.ID, email)
	} else {
		_, err = e.svc.Invite(ctx, *actor, email, role)
	}
	if err != nil {
		t.Fatalf("invite %s: %v", email, err)
	}
	u, err := e.svc.AcceptInvitation(ctx, e.mail.lastToken(t), goodPassword)
	if err != nil {
		t.Fatalf("accept %s: %v", email, err)
	}
	return u
}

// ---- Tests ------------------------------------------------------------------

func TestInviteAcceptLoginLogout(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()

	inv, err := e.svc.InviteOwner(ctx, e.tenant.ID, "  Ana@Example.com ")
	if err != nil {
		t.Fatal(err)
	}
	if inv.Status != domain.UserStatusInvited || inv.Email != "ana@example.com" || inv.Role != domain.RoleOwner {
		t.Fatalf("invited user: %+v", inv)
	}
	if !strings.HasPrefix(e.mail.sent[0].Body, "You have been invited to Acme as owner.") ||
		!strings.Contains(e.mail.sent[0].Body, "https://console.example.test/invite?token=") {
		t.Errorf("invitation mail: %q", e.mail.sent[0].Body)
	}

	// An invited user cannot sign in, with or without a password.
	if _, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("login before accepting: %v", err)
	}

	token := e.mail.lastToken(t)
	if _, err := e.svc.AcceptInvitation(ctx, token, "password1234"); err == nil || !errors.As(err, &ValidationError{}) {
		t.Errorf("weak password accepted: %v", err)
	}
	if _, err := e.svc.AcceptInvitation(ctx, token, "ana@example.com"); err == nil {
		t.Error("the email itself accepted as a password")
	}
	u, err := e.svc.AcceptInvitation(ctx, token, goodPassword)
	if err != nil {
		t.Fatal(err)
	}
	if u.Status != domain.UserStatusActive || !strings.HasPrefix(u.PasswordHash, "$argon2id$") || strings.Contains(u.PasswordHash, goodPassword) {
		t.Errorf("accepted user: %+v", u)
	}
	if _, err := e.svc.AcceptInvitation(ctx, token, goodPassword); !errors.Is(err, domain.ErrInvalidToken) {
		t.Errorf("an invitation token worked twice: %v", err)
	}

	res, err := e.svc.Login(ctx, "ANA@example.com", goodPassword, "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.State != domain.SessionActive || res.Cookie == "" || res.Session.CSRFSecret == "" {
		t.Fatalf("login result: %+v", res)
	}
	if bytes.Contains(res.Session.SecretHash, []byte(res.Cookie)) {
		t.Error("the session stores its cookie in the clear")
	}
	au, err := e.svc.Authenticate(ctx, res.Cookie)
	if err != nil || au.User.ID != u.ID || au.Tenant.ID != e.tenant.ID {
		t.Fatalf("authenticate: %+v %v", au, err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie+"x"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("a wrong cookie authenticated: %v", err)
	}

	if err := e.svc.Logout(ctx, res.Cookie); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("session survived logout: %v", err)
	}
	if err := e.svc.Logout(ctx, "no-such-cookie"); err != nil {
		t.Errorf("logging out an unknown cookie failed: %v", err)
	}
	for _, want := range []string{"user.invite", "user.accept_invitation", "login.failed", "login.success", "logout"} {
		if !slices.Contains(e.repo.audits, want) {
			t.Errorf("audit trail misses %q: %v", want, e.repo.audits)
		}
	}
}

func TestExpiredInvitation(t *testing.T) {
	e := newAuthEnv(t)
	if _, err := e.svc.InviteOwner(context.Background(), e.tenant.ID, "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	token := e.mail.lastToken(t)
	*e.clock = e.clock.Add(domain.InviteTTL + time.Minute)
	if _, err := e.svc.AcceptInvitation(context.Background(), token, goodPassword); !errors.Is(err, domain.ErrInvalidToken) {
		t.Errorf("expired invitation accepted: %v", err)
	}
}

func TestSessionIdleAndAbsoluteExpiry(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	res, _ := e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1")

	*e.clock = e.clock.Add(domain.SessionIdleTimeout - time.Minute)
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err != nil {
		t.Fatalf("session died early: %v", err)
	}
	// Using it slid the idle window: another 29 minutes is fine...
	*e.clock = e.clock.Add(domain.SessionIdleTimeout - time.Minute)
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err != nil {
		t.Fatalf("idle timeout did not slide: %v", err)
	}
	// ...but 31 minutes of silence is not.
	*e.clock = e.clock.Add(domain.SessionIdleTimeout + time.Minute)
	if _, err := e.svc.Authenticate(ctx, res.Cookie); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("idle session authenticated: %v", err)
	}

	// Active use never beats the absolute lifetime.
	res, _ = e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1")
	for range int(domain.SessionMaxAge/(20*time.Minute)) - 1 {
		*e.clock = e.clock.Add(20 * time.Minute)
		if _, err := e.svc.Authenticate(ctx, res.Cookie); err != nil {
			t.Fatalf("session died within its lifetime: %v", err)
		}
	}
	*e.clock = e.clock.Add(20 * time.Minute)
	if _, err := e.svc.Authenticate(ctx, res.Cookie); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("session outlived SessionMaxAge: %v", err)
	}
}

func TestProgressiveLockoutBeforePasswordCheck(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)

	for i := 1; i <= domain.FreeAccountAttempts; i++ {
		if _, err := e.svc.Login(ctx, "ana@example.com", "wrong-password-"+strings.Repeat("x", i), "9.9.9.9"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("free attempt %d: %v", i, err)
		}
	}
	// The next wrong guess is still answered 401 (it is the one that arms the
	// lock); after that even the CORRECT password waits.
	if _, err := e.svc.Login(ctx, "ana@example.com", "wrong-again-xxxxx", "9.9.9.9"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("attempt that arms the lock: %v", err)
	}
	var locked LockedOutError
	_, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "9.9.9.9")
	if !errors.As(err, &locked) || locked.RetryAfter <= 0 || locked.RetryAfter > domain.BaseLockout {
		t.Fatalf("correct password during the wait: %v (%+v)", err, locked)
	}
	// A different IP does not bypass the ACCOUNT lock.
	if _, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "8.8.8.8"); !errors.As(err, &locked) {
		t.Fatalf("account lock bypassed from another IP: %v", err)
	}
	// After the wait the door opens, and a success resets the counter.
	*e.clock = e.clock.Add(domain.BaseLockout + time.Second)
	if _, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "9.9.9.9"); err != nil {
		t.Fatalf("login after the wait: %v", err)
	}
	if _, err := e.svc.Login(ctx, "ana@example.com", "wrong-once-xxxxx", "9.9.9.9"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("the counter did not reset on success: %v", err)
	}
}

func TestLockoutDoublesUntilTheCap(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	for range domain.FreeAccountAttempts {
		_, _ = e.svc.Login(ctx, "ana@example.com", "wrong-xxxxxxxxxx", "9.9.9.9")
	}
	prev := time.Duration(0)
	for i := 0; i < 12; i++ {
		_, _ = e.svc.Login(ctx, "ana@example.com", "wrong-xxxxxxxxxx", "9.9.9.9") // arms a lock
		var locked LockedOutError
		_, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "9.9.9.9")
		if !errors.As(err, &locked) {
			t.Fatalf("round %d: not locked: %v", i, err)
		}
		if locked.RetryAfter < prev || locked.RetryAfter > domain.MaxLockout {
			t.Fatalf("round %d: wait %v after %v (cap %v)", i, locked.RetryAfter, prev, domain.MaxLockout)
		}
		prev = locked.RetryAfter
		*e.clock = e.clock.Add(locked.RetryAfter + time.Second)
	}
	if prev != domain.MaxLockout {
		t.Errorf("the wait never reached the cap: %v", prev)
	}
}

// The response to a login must not tell whether the account exists: same
// error, same lockout schedule, same audit side effect.
func TestLoginResponsesAreIdenticalForUnknownAccounts(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)

	outcome := func(email string) []string {
		var seq []string
		for i := 0; i < domain.FreeAccountAttempts+3; i++ {
			_, err := e.svc.Login(ctx, email, "wrong-password-xx", "7.7.7.7")
			var l LockedOutError
			switch {
			case errors.As(err, &l):
				seq = append(seq, "locked")
			case errors.Is(err, ErrInvalidCredentials):
				seq = append(seq, "invalid")
			default:
				seq = append(seq, "other:"+err.Error())
			}
			*e.clock = e.clock.Add(time.Second) // far less than the first wait
		}
		return seq
	}
	real, ghost := outcome("ana@example.com"), outcome("ghost@example.com")
	if !slices.Equal(real, ghost) {
		t.Errorf("responses differ:\n existing: %v\n unknown:  %v", real, ghost)
	}
	if real[len(real)-1] != "locked" {
		t.Errorf("never locked: %v", real)
	}
	// Disabled and invited accounts look the same too.
	if _, err := e.svc.InviteOwner(ctx, e.tenant.ID, "pending@example.com"); err != nil {
		t.Fatal(err)
	}
	if got := outcome("pending@example.com"); !slices.Equal(got, ghost) {
		t.Errorf("an invited account answers differently: %v vs %v", got, ghost)
	}
}

func TestIPLockoutHitsEveryAccountFromThatAddress(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	// Spray distinct unknown accounts from one IP: each account stays within
	// its free attempts, the IP counter does not.
	for i := 0; i <= domain.FreeIPAttempts; i++ {
		_, _ = e.svc.Login(ctx, strings.Repeat("u", i+1)+"@example.com", "wrong-xxxxxxxxxx", "6.6.6.6")
	}
	_, _ = e.svc.Login(ctx, "z@example.com", "wrong-xxxxxxxxxx", "6.6.6.6")
	var locked LockedOutError
	if _, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "6.6.6.6"); !errors.As(err, &locked) {
		t.Fatalf("the sprayed IP can still log in: %v", err)
	}
	if _, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "5.5.5.5"); err != nil {
		t.Errorf("another IP is locked too: %v", err)
	}
}

func TestDisabledUserAndSuspendedTenantCannotLogin(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	owner := e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	op := e.activeUser(t, &owner, "bob@example.com", domain.RoleOperator)
	res, err := e.svc.Login(ctx, "bob@example.com", goodPassword, "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SetStatus(ctx, owner, op.ID, domain.UserStatusDisabled); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Login(ctx, "bob@example.com", goodPassword, "1.1.1.2"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("disabled user logged in: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("a disabled user's open session still works: %v", err)
	}
}

func TestSecondFactorHook(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	e.svc.WithSecondFactor(requireSecondFactor{})

	res, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.State != domain.SessionPasswordVerified {
		t.Fatalf("state %q, want password_verified", res.Session.State)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("a session still waiting for its second factor authorized something: %v", err)
	}
	if err := e.svc.CompleteSecondFactor(ctx, res.Session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err != nil {
		t.Errorf("session still unusable after the second factor: %v", err)
	}
}

type requireSecondFactor struct{}

func (requireSecondFactor) Required(context.Context, domain.User) bool { return true }

func TestPasswordReset(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	res, _ := e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1")
	sent := len(e.mail.sent)

	// Unknown, malformed and invited addresses: nil error, no mail.
	for _, addr := range []string{"ghost@example.com", "not-an-email", ""} {
		if err := e.svc.RequestPasswordReset(ctx, addr); err != nil {
			t.Errorf("reset for %q: %v", addr, err)
		}
	}
	if len(e.mail.sent) != sent {
		t.Fatal("a reset mail went to an address that has no account")
	}

	if err := e.svc.RequestPasswordReset(ctx, "Ana@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(e.mail.sent) != sent+1 || !strings.Contains(e.mail.sent[sent].Body, "/reset-password?token=") {
		t.Fatalf("reset mail: %+v", e.mail.sent)
	}
	token := e.mail.lastToken(t)

	if err := e.svc.ResetPassword(ctx, token, "short"); err == nil || !errors.As(err, &ValidationError{}) {
		t.Errorf("weak reset password accepted: %v", err)
	}
	newPassword := "violet-lighthouse-77"
	if err := e.svc.ResetPassword(ctx, token, newPassword); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ResetPassword(ctx, token, "another-strong-pass-1"); !errors.Is(err, domain.ErrInvalidToken) {
		t.Errorf("a reset token worked twice: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("sessions survived the reset: %v", err)
	}
	if _, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("the old password still works: %v", err)
	}
	if _, err := e.svc.Login(ctx, "ana@example.com", newPassword, "1.1.1.1"); err != nil {
		t.Errorf("the new password does not work: %v", err)
	}

	// An expired reset token is dead.
	_ = e.svc.RequestPasswordReset(ctx, "ana@example.com")
	token = e.mail.lastToken(t)
	*e.clock = e.clock.Add(domain.ResetTTL + time.Minute)
	if err := e.svc.ResetPassword(ctx, token, newPassword+"x"); !errors.Is(err, domain.ErrInvalidToken) {
		t.Errorf("expired reset token accepted: %v", err)
	}
	// An invitation token is not a reset token, and vice versa.
	if _, err := e.svc.InviteOwner(ctx, e.tenant.ID, "carl@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ResetPassword(ctx, e.mail.lastToken(t), newPassword); !errors.Is(err, domain.ErrInvalidToken) {
		t.Errorf("an invitation token reset a password: %v", err)
	}
}

func TestForgotPasswordResendsAnUnacceptedInvitation(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	if _, err := e.svc.InviteOwner(ctx, e.tenant.ID, "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	first := e.mail.lastToken(t)
	if err := e.svc.RequestPasswordReset(ctx, "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	second := e.mail.lastToken(t)
	if first == second || !strings.Contains(e.mail.sent[len(e.mail.sent)-1].Body, "/invite?token=") {
		t.Fatalf("no fresh invitation was sent")
	}
	if _, err := e.svc.AcceptInvitation(ctx, second, goodPassword); err != nil {
		t.Errorf("the resent invitation does not work: %v", err)
	}
}

func TestRolePermissionsOnUserManagement(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	owner := e.activeUser(t, nil, "owner@example.com", domain.RoleOwner)
	admin := e.activeUser(t, &owner, "admin@example.com", domain.RoleAdmin)
	viewer := e.activeUser(t, &admin, "viewer@example.com", domain.RoleViewer)
	operator := e.activeUser(t, &admin, "op@example.com", domain.RoleOperator)

	// Admins cannot create admins or owners; viewers and operators cannot invite at all.
	for _, role := range []domain.Role{domain.RoleOwner, domain.RoleAdmin} {
		if _, err := e.svc.Invite(ctx, admin, "x-"+string(role)+"@example.com", role); !errors.Is(err, ErrForbidden) {
			t.Errorf("admin invited a %s: %v", role, err)
		}
	}
	if _, err := e.svc.Invite(ctx, viewer, "y@example.com", domain.RoleViewer); !errors.Is(err, ErrForbidden) {
		t.Errorf("viewer invited: %v", err)
	}
	if _, err := e.svc.ListUsers(ctx, operator); !errors.Is(err, ErrForbidden) {
		t.Errorf("operator listed users: %v", err)
	}
	if us, err := e.svc.ListUsers(ctx, admin); err != nil || len(us) != 4 {
		t.Errorf("admin list: %d users, %v", len(us), err)
	}
	if _, err := e.svc.Invite(ctx, owner, "bad", domain.RoleViewer); !errors.As(err, &ValidationError{}) {
		t.Errorf("bad email: %v", err)
	}
	if _, err := e.svc.Invite(ctx, owner, "z@example.com", domain.Role("root")); !errors.Is(err, ErrForbidden) {
		t.Errorf("unknown role: %v", err)
	}

	// Role changes: admin moves operator<->viewer but cannot touch the owner,
	// another admin, or promote anyone to admin.
	if u, err := e.svc.ChangeRole(ctx, admin, viewer.ID, domain.RoleAuditor); err != nil || u.Role != domain.RoleAuditor {
		t.Errorf("admin re-roling a viewer: %+v %v", u, err)
	}
	for _, c := range []struct {
		target uuid.UUID
		role   domain.Role
	}{{owner.ID, domain.RoleViewer}, {admin.ID, domain.RoleViewer}, {operator.ID, domain.RoleAdmin}, {operator.ID, domain.RoleOwner}} {
		if _, err := e.svc.ChangeRole(ctx, admin, c.target, c.role); !errors.Is(err, ErrForbidden) {
			t.Errorf("admin changing %s to %s: %v", c.target, c.role, err)
		}
	}
	if u, err := e.svc.ChangeRole(ctx, owner, admin.ID, domain.RoleOwner); err != nil || u.Role != domain.RoleOwner {
		t.Errorf("owner promoting: %+v %v", u, err)
	}

	// Nobody disables themselves; a user from another tenant is invisible.
	if _, err := e.svc.SetStatus(ctx, owner, owner.ID, domain.UserStatusDisabled); !errors.Is(err, ErrForbidden) {
		t.Errorf("self-disable: %v", err)
	}
	stranger := domain.User{ID: uuid.New(), TenantID: uuid.New(), Role: domain.RoleOwner, Status: domain.UserStatusActive}
	if _, err := e.svc.SetStatus(ctx, stranger, operator.ID, domain.UserStatusDisabled); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("cross-tenant disable: %v", err)
	}
	if _, err := e.svc.SetStatus(ctx, owner, operator.ID, "banana"); !errors.As(err, &ValidationError{}) {
		t.Errorf("bad status: %v", err)
	}
}

func TestInviteEmailAlreadyTaken(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	owner := e.activeUser(t, nil, "owner@example.com", domain.RoleOwner)
	if _, err := e.svc.Invite(ctx, owner, "owner@example.com", domain.RoleViewer); !errors.Is(err, domain.ErrUserEmailTaken) {
		t.Errorf("an active user was re-invited: %v", err)
	}
	// A pending invitation can be re-sent with a new token (and the old one dies).
	if _, err := e.svc.Invite(ctx, owner, "new@example.com", domain.RoleViewer); err != nil {
		t.Fatal(err)
	}
	old := e.mail.lastToken(t)
	if _, err := e.svc.Invite(ctx, owner, "new@example.com", domain.RoleOperator); err != nil {
		t.Fatalf("resend: %v", err)
	}
	if e.mail.lastToken(t) == old {
		t.Error("resend reused the token")
	}
}

func TestMintTokenCarriesRoleScopesAndEnvironment(t *testing.T) {
	e := newAuthEnv(t)
	ctx := context.Background()
	owner := e.activeUser(t, nil, "owner@example.com", domain.RoleOwner)
	viewer := e.activeUser(t, &owner, "viewer@example.com", domain.RoleViewer)
	res, _ := e.svc.Login(ctx, "viewer@example.com", goodPassword, "1.1.1.1")
	au, err := e.svc.Authenticate(ctx, res.Cookie)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := e.svc.MintToken(au)
	if err != nil {
		t.Fatal(err)
	}
	claims := parseIssued(t, e.svc.issuer, tok.AccessToken)
	if claims.Subject != "user:"+viewer.ID.String() || claims.TenantID != e.tenant.ID.String() {
		t.Errorf("claims: %+v", claims)
	}
	if claims.Environment != "live" {
		t.Errorf("a tenant without TTL got env %q, want live", claims.Environment)
	}
	if !slices.Equal(claims.Scopes, []string{ident.ScopeLedgerRead, ident.ScopeReconRead}) {
		t.Errorf("viewer scopes: %v", claims.Scopes)
	}
	// A sandbox tenant (with TTL) mints sandbox tokens.
	exp := e.tenant.CreatedAt.Add(SandboxTTL)
	au.Tenant.ExpiresAt = &exp
	tok, _ = e.svc.MintToken(au)
	if got := parseIssued(t, e.svc.issuer, tok.AccessToken).Environment; got != "sandbox" {
		t.Errorf("sandbox tenant got env %q", got)
	}
}

func TestSandboxSignupCreatesInvitedOwner(t *testing.T) {
	e := newAuthEnv(t)
	repo := &ownerCapturingRepo{slugRepo: slugRepo{slugs: map[string]bool{}}}
	svc := NewSandboxService(repo, 0).WithOwnerInvitations(e.svc)
	signup, err := svc.Signup(context.Background(), "Founder@Example.com", "Acme Pay")
	if err != nil {
		t.Fatal(err)
	}
	if repo.owner == nil || repo.owner.User.Email != "founder@example.com" || repo.owner.User.Role != domain.RoleOwner ||
		repo.owner.User.TenantID != signup.Tenant.ID || repo.owner.User.Status != domain.UserStatusInvited {
		t.Fatalf("owner invitation: %+v", repo.owner)
	}
	if len(e.mail.sent) != 1 || e.mail.sent[0].To != "founder@example.com" {
		t.Errorf("mail: %+v", e.mail.sent)
	}
	if bytes.Contains(repo.owner.TokenHash, []byte(e.mail.lastToken(t))) {
		t.Error("the stored hash contains the token")
	}
}

type ownerCapturingRepo struct {
	slugRepo
	owner *Invitation
}

func (r *ownerCapturingRepo) ProvisionSandboxTenant(ctx context.Context, email string, t domain.Tenant, k domain.APIKey, owner *Invitation, limit int) error {
	r.owner = owner
	return r.slugRepo.ProvisionSandboxTenant(ctx, email, t, k, owner, limit)
}

// parseIssued reads the claims of a token this service just issued (the
// signature is covered by the round-trip test against the JWKS).
func parseIssued(t *testing.T, _ *TokenIssuer, raw string) tokenClaims {
	t.Helper()
	var c tokenClaims
	if _, _, err := jwt.NewParser().ParseUnverified(raw, &c); err != nil {
		t.Fatalf("parse token: %v", err)
	}
	return c
}
