// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

// ---- Fake -------------------------------------------------------------------

type fakeTF struct {
	mu       sync.Mutex
	totp     map[uuid.UUID]domain.TOTP
	recovery map[uuid.UUID]map[string]bool // user -> hash -> used
	resets   int
	audited  []string // AdvanceTOTPCounter actions
}

func newFakeTF() *fakeTF {
	return &fakeTF{totp: map[uuid.UUID]domain.TOTP{}, recovery: map[uuid.UUID]map[string]bool{}}
}

func (f *fakeTF) GetTOTP(_ context.Context, _, u uuid.UUID) (domain.TOTP, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.totp[u]
	if !ok {
		return domain.TOTP{}, domain.ErrNotFound
	}
	return t, nil
}

func (f *fakeTF) InsertPendingTOTP(_ context.Context, _, u uuid.UUID, enc string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.totp[u]; !ok {
		f.totp[u] = domain.TOTP{SecretEnc: enc}
	}
	return nil
}

func (f *fakeTF) setRecovery(u uuid.UUID, hashes [][]byte) {
	f.recovery[u] = map[string]bool{}
	for _, h := range hashes {
		f.recovery[u][string(h)] = false
	}
}

func (f *fakeTF) ConfirmTOTP(_ context.Context, _, u uuid.UUID, counter int64, hashes [][]byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.totp[u]
	if !ok || t.Confirmed {
		return domain.ErrNotFound
	}
	t.Confirmed, t.LastCounter = true, counter
	f.totp[u] = t
	f.setRecovery(u, hashes)
	return nil
}

func (f *fakeTF) AdvanceTOTPCounter(_ context.Context, _, u uuid.UUID, counter int64, action string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.totp[u]
	if !ok || !t.Confirmed || t.LastCounter >= counter {
		return false, nil
	}
	t.LastCounter = counter
	f.audited = append(f.audited, action)
	f.totp[u] = t
	return true, nil
}

func (f *fakeTF) UseRecoveryCode(_ context.Context, _, u uuid.UUID, hash []byte) (int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	used, ok := f.recovery[u][string(hash)]
	if !ok || used {
		return 0, false, nil
	}
	f.recovery[u][string(hash)] = true
	return f.unused(u), true, nil
}

func (f *fakeTF) unused(u uuid.UUID) int {
	n := 0
	for _, used := range f.recovery[u] {
		if !used {
			n++
		}
	}
	return n
}

func (f *fakeTF) ReplaceRecoveryCodes(_ context.Context, _, u uuid.UUID, hashes [][]byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setRecovery(u, hashes)
	return nil
}

func (f *fakeTF) CountRecoveryCodes(_ context.Context, _, u uuid.UUID) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unused(u), nil
}

func (f *fakeTF) ResetTwoFactor(_ context.Context, _, u uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.totp, u)
	delete(f.recovery, u)
	f.resets++
	return nil
}

// The fake store cannot see the fake TOTP table, so the flag on a user is
// refreshed from it whenever the service reads one.
type tfUsers struct {
	*fakeAuthRepo
	tf *fakeTF
}

func (r tfUsers) flag(u domain.User) domain.User {
	r.tf.mu.Lock()
	defer r.tf.mu.Unlock()
	u.TwoFactorEnabled = r.tf.totp[u.ID].Confirmed
	return u
}

func (r tfUsers) FindUserByEmail(ctx context.Context, e string) (domain.User, error) {
	u, err := r.fakeAuthRepo.FindUserByEmail(ctx, e)
	return r.flag(u), err
}

func (r tfUsers) GetUser(ctx context.Context, t, id uuid.UUID) (domain.User, error) {
	u, err := r.fakeAuthRepo.GetUser(ctx, t, id)
	return r.flag(u), err
}

type tfEnv struct {
	*authEnv
	tf *fakeTF
}

func newTFEnv(t *testing.T, cipher *keycrypt.Cipher) *tfEnv {
	t.Helper()
	e := newAuthEnv(t)
	tf := newFakeTF()
	e.svc.repo = tfUsers{e.repo, tf}
	e.svc.WithTwoFactor(tf, cipher)
	return &tfEnv{authEnv: e, tf: tf}
}

// code is what the authenticator app shows right now.
func (e *tfEnv) code(secretB32 string) string {
	raw, _ := domain.DecodeTOTPSecret(secretB32)
	return domain.TOTPCode(raw, domain.TOTPCounter(*e.clock))
}

func (e *tfEnv) pending(t *testing.T, email string) Authenticated {
	t.Helper()
	res, err := e.svc.Login(context.Background(), email, goodPassword, "9.9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	au, err := e.svc.AuthenticatePending(context.Background(), res.Cookie)
	if err != nil {
		t.Fatal(err)
	}
	return au
}

// enrolled walks a user through the mandatory enrolment and returns their
// secret and recovery codes.
func (e *tfEnv) enrolled(t *testing.T, email string) (secret string, codes []string) {
	t.Helper()
	ctx := context.Background()
	au := e.pending(t, email)
	en, err := e.svc.StartEnrollment(ctx, au)
	if err != nil {
		t.Fatal(err)
	}
	codes, err = e.svc.ConfirmEnrollment(ctx, au, e.code(en.Secret), "9.9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	return en.Secret, codes
}

// activeCookie logs in and passes the second factor with the current code,
// then moves the clock one step so the next code is fresh.
func (e *tfEnv) activeCookie(t *testing.T, email, secret string) string {
	t.Helper()
	res, err := e.svc.Login(context.Background(), email, goodPassword, "7.7.7.7")
	if err != nil {
		t.Fatal(err)
	}
	au, _ := e.svc.AuthenticatePending(context.Background(), res.Cookie)
	if _, err := e.svc.VerifySecondFactor(context.Background(), au, SecondFactorInput{Code: e.code(secret)}, "7.7.7.7"); err != nil {
		t.Fatal(err)
	}
	*e.clock = e.clock.Add(domain.TOTPPeriod)
	return res.Cookie
}

func testCipher(t *testing.T) *keycrypt.Cipher {
	t.Helper()
	c, err := keycrypt.New(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ---- Tests ------------------------------------------------------------------

func TestSecondFactorIsMandatoryAndEnrolmentIsTheOnlyWay(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)

	res, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.State != domain.SessionPasswordVerified || res.User.TwoFactorEnabled {
		t.Fatalf("state=%q enabled=%v: a user without 2FA must land in password_verified", res.Session.State, res.User.TwoFactorEnabled)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("a session with no second factor authorized something: %v", err)
	}
	au, err := e.svc.AuthenticatePending(ctx, res.Cookie)
	if err != nil {
		t.Fatal(err)
	}
	// There is nothing to verify yet.
	if _, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{Code: "123456"}, "1.1.1.1"); !errors.Is(err, ErrNoAuthenticator) {
		t.Errorf("verify without an authenticator: %v", err)
	}

	en, err := e.svc.StartEnrollment(ctx, au)
	if err != nil {
		t.Fatal(err)
	}
	// A wrong code does not activate anything.
	if _, err := e.svc.ConfirmEnrollment(ctx, au, "000000", "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong confirmation code: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err == nil {
		t.Fatal("session active after a wrong confirmation code")
	}
	codes, err := e.svc.ConfirmEnrollment(ctx, au, e.code(en.Secret), "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != domain.RecoveryCodeCount {
		t.Errorf("got %d recovery codes", len(codes))
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err != nil {
		t.Errorf("session still unusable after enrolling: %v", err)
	}
	// Enrolling twice is refused: only an owner/admin reset reopens it.
	if _, err := e.svc.StartEnrollment(ctx, au); !errors.Is(err, ErrTwoFactorEnabled) {
		t.Errorf("second enrolment: %v", err)
	}
	if _, err := e.svc.ConfirmEnrollment(ctx, au, e.code(en.Secret), "1.1.1.1"); !errors.Is(err, ErrTwoFactorEnabled) {
		t.Errorf("second confirmation: %v", err)
	}
}

func TestEnrolmentIsIdempotentAndTheSecretIsSealed(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	u := e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	au := e.pending(t, "ana@example.com")

	first, err := e.svc.StartEnrollment(ctx, au)
	if err != nil {
		t.Fatal(err)
	}
	// A second login and a second request show the very same secret.
	second, err := e.svc.StartEnrollment(ctx, e.pending(t, "ana@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Errorf("a repeated enrolment request changed the secret/QR: %+v vs %+v", first, second)
	}
	if !strings.HasPrefix(first.URI, "otpauth://totp/LedgerCore:ana@example.com?") || !strings.Contains(first.URI, "secret="+first.Secret) {
		t.Errorf("bad provisioning uri %q", first.URI)
	}
	stored := e.tf.totp[u.ID].SecretEnc
	if strings.Contains(stored, first.Secret) || !keycrypt.IsEncrypted(stored) {
		t.Errorf("the secret is not sealed at rest: %q", stored)
	}
	// Sealed under the user id: another record cannot be swapped in.
	if _, _, err := e.svc.openSecret(uuid.New(), stored); err == nil {
		t.Error("a sealed secret opened under a different user id")
	}
}

func TestEnrolmentWithoutMasterKeyKeepsDevWorking(t *testing.T) {
	e := newTFEnv(t, nil)
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	secret, _ := e.enrolled(t, "ana@example.com")
	if secret == "" {
		t.Fatal("no secret")
	}
	res, err := e.svc.Login(context.Background(), "ana@example.com", goodPassword, "1.1.1.1")
	if err != nil || !res.User.TwoFactorEnabled {
		t.Fatalf("login after enrolling: %v enabled=%v", err, res.User.TwoFactorEnabled)
	}
}

func TestLoginWithEnrolledUserNeedsTheCode(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	secret, _ := e.enrolled(t, "ana@example.com")

	// The enrolment consumed the current step; the next login uses the next one.
	*e.clock = e.clock.Add(domain.TOTPPeriod)
	res, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.State != domain.SessionPasswordVerified || !res.User.TwoFactorEnabled {
		t.Fatalf("state=%q enabled=%v", res.Session.State, res.User.TwoFactorEnabled)
	}
	au, _ := e.svc.AuthenticatePending(ctx, res.Cookie)

	if _, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{Code: "000000"}, "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err == nil {
		t.Fatal("authorized with a wrong code")
	}
	good := e.code(secret)
	if _, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{Code: good[:3] + " " + good[3:]}, "1.1.1.1"); err != nil {
		t.Fatalf("right code (typed with a space): %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, res.Cookie); err != nil {
		t.Errorf("not active after the right code: %v", err)
	}
	// A session that is already active has nothing to verify.
	active, _ := e.svc.AuthenticatePending(ctx, res.Cookie)
	if _, err := e.svc.VerifySecondFactor(ctx, active, SecondFactorInput{Code: good}, "1.1.1.1"); !errors.Is(err, ErrWrongSessionState) {
		t.Errorf("an active session verified again: %v", err)
	}
}

func TestACodeCannotBeReusedInTheNextLogin(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	secret, _ := e.enrolled(t, "ana@example.com")
	*e.clock = e.clock.Add(domain.TOTPPeriod)

	used := e.code(secret)
	au := e.pending(t, "ana@example.com")
	if _, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{Code: used}, "1.1.1.1"); err != nil {
		t.Fatal(err)
	}
	// Someone who watched the code over a shoulder tries it on a new session,
	// inside the same 30 seconds and a few seconds later (still in the window).
	for _, advance := range []time.Duration{0, 10 * time.Second} {
		*e.clock = e.clock.Add(advance)
		au2 := e.pending(t, "ana@example.com")
		if _, err := e.svc.VerifySecondFactor(ctx, au2, SecondFactorInput{Code: used}, "2.2.2.2"); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("a spent code worked again (+%s): %v", advance, err)
		}
	}
}

func TestRecoveryCodesWorkOnce(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	_, codes := e.enrolled(t, "ana@example.com")

	au := e.pending(t, "ana@example.com")
	rem, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{RecoveryCode: strings.ToLower(codes[0])}, "1.1.1.1")
	if err != nil || rem != domain.RecoveryCodeCount-1 {
		t.Fatalf("recovery code: remaining=%d err=%v", rem, err)
	}
	au2 := e.pending(t, "ana@example.com")
	if _, err := e.svc.VerifySecondFactor(ctx, au2, SecondFactorInput{RecoveryCode: codes[0]}, "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("a used recovery code worked twice: %v", err)
	}
	if _, err := e.svc.VerifySecondFactor(ctx, au2, SecondFactorInput{RecoveryCode: codes[1]}, "1.1.1.1"); err != nil {
		t.Fatalf("the next recovery code: %v", err)
	}
}

func TestWrongSecondFactorCodesUseTheProgressiveLockout(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	secret, _ := e.enrolled(t, "ana@example.com")
	*e.clock = e.clock.Add(domain.TOTPPeriod)

	// Logging in again must not reset the counter (it would give whoever knows
	// the password unlimited free guesses): the free wrong codes spread over
	// several logins still reach the lockout.
	for i := range domain.FreeAccountAttempts {
		au := e.pending(t, "ana@example.com")
		if _, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{Code: "000000"}, "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	au := e.pending(t, "ana@example.com")
	if _, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{Code: "000000"}, "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("the failure that starts the lockout is still a wrong code: %v", err)
	}
	// Now locked: not even the right code is looked at, and neither is a new login.
	var locked LockedOutError
	if _, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{Code: e.code(secret)}, "1.1.1.1"); !errors.As(err, &locked) {
		t.Fatalf("right code during the lockout: %v", err)
	}
	if _, err := e.svc.Login(ctx, "ana@example.com", goodPassword, "1.1.1.1"); !errors.As(err, &locked) {
		t.Fatalf("login during the lockout: %v", err)
	}
	// After the wait the right code gets in and the counter is forgotten.
	*e.clock = e.clock.Add(locked.RetryAfter + time.Second)
	if _, err := e.svc.VerifySecondFactor(ctx, au, SecondFactorInput{Code: e.code(secret)}, "1.1.1.1"); err != nil {
		t.Fatalf("right code after the wait: %v", err)
	}
	if n := e.repo.failures[domain.ThrottleKey(domain.ThrottleScopeAccount, "ana@example.com")]; n != 0 {
		t.Errorf("the account counter survived a successful second factor: %d", n)
	}
}

func TestRegenerateRecoveryCodesNeedsAFreshCode(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	secret, old := e.enrolled(t, "ana@example.com")
	*e.clock = e.clock.Add(domain.TOTPPeriod)
	au, _ := e.svc.AuthenticatePending(ctx, e.activeCookie(t, "ana@example.com", secret))

	if _, err := e.svc.RegenerateRecoveryCodes(ctx, au, "000000", "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong code: %v", err)
	}
	fresh, err := e.svc.RegenerateRecoveryCodes(ctx, au, e.code(secret), "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh) != domain.RecoveryCodeCount || fresh[0] == old[0] {
		t.Errorf("not a new set: %v", fresh)
	}
	next := e.pending(t, "ana@example.com")
	if _, err := e.svc.VerifySecondFactor(ctx, next, SecondFactorInput{RecoveryCode: old[0]}, "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("an old recovery code survived the regeneration: %v", err)
	}
	if _, err := e.svc.VerifySecondFactor(ctx, next, SecondFactorInput{RecoveryCode: fresh[0]}, "1.1.1.1"); err != nil {
		t.Errorf("a new recovery code: %v", err)
	}
}

func TestStepUpMintsAShortElevatedToken(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	e.activeUser(t, nil, "ana@example.com", domain.RoleOwner)
	secret, _ := e.enrolled(t, "ana@example.com")
	pending := e.pending(t, "ana@example.com")
	if _, err := e.svc.StepUp(ctx, pending, SecondFactorInput{Code: e.code(secret)}, "1.1.1.1"); !errors.Is(err, ErrWrongSessionState) {
		t.Fatalf("step-up from a password_verified session: %v", err)
	}
	*e.clock = e.clock.Add(domain.TOTPPeriod)
	au, _ := e.svc.AuthenticatePending(ctx, e.activeCookie(t, "ana@example.com", secret))

	if _, err := e.svc.StepUp(ctx, au, SecondFactorInput{Code: "000000"}, "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong code: %v", err)
	}
	*e.clock = e.clock.Add(domain.TOTPPeriod)
	code := e.code(secret)
	tok, err := e.svc.StepUp(ctx, au, SecondFactorInput{Code: code}, "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if tok.ExpiresIn != 300 {
		t.Errorf("expires_in = %d, want 300", tok.ExpiresIn)
	}
	var c tokenClaims
	if _, _, err := jwt.NewParser().ParseUnverified(tok.AccessToken, &c); err != nil {
		t.Fatal(err)
	}
	if c.StepUpAt == 0 || c.ExpiresAt.Sub(c.IssuedAt.Time) != 5*time.Minute || c.Subject != "user:"+au.User.ID.String() {
		t.Errorf("claims = %+v", c)
	}
	if got := e.tf.audited[len(e.tf.audited)-1]; got != "2fa.step_up" {
		t.Errorf("audited %q, want 2fa.step_up", got)
	}
	if _, err := e.svc.StepUp(ctx, au, SecondFactorInput{Code: code}, "1.1.1.1"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("the same code stepped up twice: %v", err)
	}
}

func TestResetTwoFactorPermissions(t *testing.T) {
	e := newTFEnv(t, testCipher(t))
	ctx := context.Background()
	owner := e.activeUser(t, nil, "owner@example.com", domain.RoleOwner)
	admin := e.activeUser(t, &owner, "admin@example.com", domain.RoleAdmin)
	op := e.activeUser(t, &owner, "op@example.com", domain.RoleOperator)
	e.enrolled(t, "op@example.com")
	e.enrolled(t, "admin@example.com")

	if err := e.svc.ResetTwoFactor(ctx, op, admin.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("operator reset an admin: %v", err)
	}
	if err := e.svc.ResetTwoFactor(ctx, admin, admin.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("admin reset themselves: %v", err)
	}
	if err := e.svc.ResetTwoFactor(ctx, admin, owner.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("admin reset the owner: %v", err)
	}
	if err := e.svc.ResetTwoFactor(ctx, owner, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("reset of an unknown user: %v", err)
	}
	if e.tf.resets != 0 {
		t.Fatalf("%d resets went through despite the refusals", e.tf.resets)
	}
	if err := e.svc.ResetTwoFactor(ctx, admin, op.ID); err != nil {
		t.Fatalf("admin resets an operator: %v", err)
	}
	if err := e.svc.ResetTwoFactor(ctx, owner, admin.ID); err != nil {
		t.Fatalf("owner resets an admin: %v", err)
	}
	// The reset user lands in the enrolment again.
	res, err := e.svc.Login(ctx, "op@example.com", goodPassword, "1.1.1.1")
	if err != nil || res.User.TwoFactorEnabled || res.Session.State != domain.SessionPasswordVerified {
		t.Errorf("after reset: err=%v enabled=%v state=%s", err, res.User.TwoFactorEnabled, res.Session.State)
	}
}
