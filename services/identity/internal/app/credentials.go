// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

// CredentialRepository persists API credentials and the nonces of signed
// requests.
type CredentialRepository interface {
	CreateCredential(ctx context.Context, c domain.APICredential) error
	// GetCredentialByAPIKey returns domain.ErrNotFound for an unknown key id.
	GetCredentialByAPIKey(ctx context.Context, apiKey string) (domain.APICredential, error)
	GetCredential(ctx context.Context, id uuid.UUID) (domain.APICredential, error)
	ListCredentials(ctx context.Context, tenantID uuid.UUID) ([]domain.APICredential, error)
	// RotateCredential inserts next and, in the same transaction, ends prev's
	// term at prevExpiresAt and links it to next.
	RotateCredential(ctx context.Context, prev uuid.UUID, prevExpiresAt time.Time, next domain.APICredential) error
	RevokeCredential(ctx context.Context, id uuid.UUID) error
	// UpdateIPAllowlist replaces the list and mode of prev's credential and
	// writes the audit row (before = prev, after = the new values).
	UpdateIPAllowlist(ctx context.Context, prev domain.APICredential, cidrs []string, mode string) error
	// RecordIPEvent counts one request from ip (an address outside the list):
	// outcome "observed" or "rejected". A rejection also writes an audit row
	// carrying the error code.
	RecordIPEvent(ctx context.Context, c domain.APICredential, ip, outcome string) error
	// ListIPEvents returns the most recently seen addresses, newest first, read
	// under the tenant's row-level security.
	ListIPEvents(ctx context.Context, tenantID, credentialID uuid.UUID, limit int) ([]domain.IPEvent, error)
	// ConsumeNonce records (credentialID, nonce) and reports false when it was
	// already recorded: the replay guard.
	ConsumeNonce(ctx context.Context, credentialID uuid.UUID, nonce string, expiresAt time.Time) (bool, error)
	PurgeNonces(ctx context.Context, now time.Time) (int64, error)
}

// SignatureError is a verification failure with its stable API code.
type SignatureError struct {
	Code   string
	Status int
	Msg    string
}

func (e *SignatureError) Error() string { return e.Code + ": " + e.Msg }

func sigErr(status int, code, msg string) *SignatureError {
	return &SignatureError{Code: code, Status: status, Msg: msg}
}

// ErrCredentialsDisabled: no master key, so secrets cannot be sealed or opened.
var ErrCredentialsDisabled = errors.New("api credentials need LEDGERCORE_MASTER_KEY")

// CredentialService issues, rotates, revokes and verifies API credentials.
type CredentialService struct {
	repo    CredentialRepository
	tenants TenantRepository
	cipher  *keycrypt.Cipher
	// accounts gates the environments (decision D1): sandbox once the account is
	// verified, live only when approved. nil leaves them ungated (tests).
	accounts AccountReader
	now      func() time.Time

	security SecurityRepository // nil: refusals and new addresses are not recorded (7.10)
	seen     *seenSet
}

// WithAccounts turns on the onboarding gate.
func (s *CredentialService) WithAccounts(r AccountReader) *CredentialService {
	s.accounts = r
	return s
}

// requireEnvironment refuses credentials for an environment the tenant's
// account has not earned yet.
func (s *CredentialService) requireEnvironment(ctx context.Context, tenantID uuid.UUID, environment string) error {
	return requireAccountFor(ctx, s.accounts, tenantID, environment)
}

// requireAccountFor is the shared D1 rule: sandbox needs a verified account,
// live needs an approved one. A nil reader leaves it ungated.
func requireAccountFor(ctx context.Context, r AccountReader, tenantID uuid.UUID, environment string) error {
	if r == nil {
		return nil
	}
	st, err := accountStatus(ctx, r, tenantID)
	if err != nil {
		return fmt.Errorf("app: load account: %w", err)
	}
	switch {
	case environment == domain.EnvironmentLive && !st.AllowsLive():
		return domain.ErrAccountNotApproved
	case environment == domain.EnvironmentSandbox && !st.AllowsSandbox():
		return domain.ErrAccountNotVerified
	}
	return nil
}

// NewCredentialService wires the service. A nil cipher is allowed (credentials
// then cannot be created or verified: fail closed).
func NewCredentialService(repo CredentialRepository, tenants TenantRepository, cipher *keycrypt.Cipher) *CredentialService {
	return &CredentialService{repo: repo, tenants: tenants, cipher: cipher,
		now: func() time.Time { return time.Now().UTC() }}
}

// CredentialInput is the request to create a credential.
type CredentialInput struct {
	Environment string
	Name        string
	Scopes      []string
	// ExpiresInDays defaults to 180 and may not exceed 365.
	ExpiresInDays int
	// AllowedCIDRs is the optional IP allow-list; IPMode is "observe" or
	// "enforce". Empty IPMode picks enforce for a live credential that brings a
	// list and observe otherwise.
	AllowedCIDRs []string
	IPMode       string
}

// resolveIPPolicy validates a list and mode. defaultMode is used when mode is
// empty. Enforcing an empty list is refused: it would be a no-op that reads as
// a protection.
func resolveIPPolicy(cidrs []string, mode, defaultMode string) ([]string, string, error) {
	list, err := domain.NormalizeAllowlist(cidrs)
	if err != nil {
		return nil, "", ValidationError{Msg: "allowed_cidrs: " + err.Error()}
	}
	if mode == "" {
		mode = defaultMode
	}
	if !domain.ValidIPMode(mode) {
		return nil, "", ValidationError{Msg: "ip_mode must be observe or enforce"}
	}
	if mode == domain.IPModeEnforce && len(list) == 0 {
		return nil, "", ValidationError{Msg: "ip_mode enforce needs at least one entry in allowed_cidrs"}
	}
	return list, mode, nil
}

func normalizeCredential(name string, requested []string, expiresInDays int) (string, []string, time.Duration, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 255 {
		return "", nil, 0, ValidationError{Msg: "name is required and must be at most 255 characters"}
	}
	if len(requested) == 0 {
		return "", nil, 0, ValidationError{Msg: "scopes is required: list the scopes this credential may use (none are granted by default)"}
	}
	scopes, err := normalizeScopes(requested)
	if err != nil {
		return "", nil, 0, err
	}
	ttl := domain.CredentialDefaultTTL
	if expiresInDays != 0 {
		if expiresInDays < 1 || time.Duration(expiresInDays)*24*time.Hour > domain.CredentialMaxTTL {
			return "", nil, 0, ValidationError{Msg: "expires_in_days must be between 1 and 365"}
		}
		ttl = time.Duration(expiresInDays) * 24 * time.Hour
	}
	return name, scopes, ttl, nil
}

// mint builds a credential and its plaintext secret.
func (s *CredentialService) mint(tenantID uuid.UUID, environment, name, actor string, scopes []string, ttl time.Duration) (domain.APICredential, string, error) {
	if s.cipher == nil {
		return domain.APICredential{}, "", ErrCredentialsDisabled
	}
	apiKey, secret, err := domain.NewCredentialPair(environment)
	if err != nil {
		return domain.APICredential{}, "", err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return domain.APICredential{}, "", fmt.Errorf("app: generate credential id: %w", err)
	}
	sealed, err := s.cipher.Encrypt(secret, id.String())
	if err != nil {
		return domain.APICredential{}, "", err
	}
	now := s.now()
	return domain.APICredential{
		ID: id, TenantID: tenantID, Environment: environment, Name: name, APIKey: apiKey,
		SecretEnc: sealed, Scopes: scopes, AllowedCIDRs: []string{}, IPMode: domain.IPModeObserve, CreatedBy: actor,
		CreatedAt: now, ExpiresAt: now.Add(ttl),
	}, secret, nil
}

// Create issues a credential for a tenant. The returned secret is shown to the
// caller exactly once; only its sealed form is stored.
func (s *CredentialService) Create(ctx context.Context, tenantID uuid.UUID, actor string, in CredentialInput) (domain.APICredential, string, error) {
	if !domain.ValidEnvironment(in.Environment) {
		return domain.APICredential{}, "", ValidationError{Msg: "environment must be sandbox or live"}
	}
	name, scopes, ttl, err := normalizeCredential(in.Name, in.Scopes, in.ExpiresInDays)
	if err != nil {
		return domain.APICredential{}, "", err
	}
	defaultMode := domain.IPModeObserve
	if in.Environment == domain.EnvironmentLive && len(in.AllowedCIDRs) > 0 {
		defaultMode = domain.IPModeEnforce
	}
	cidrs, mode, err := resolveIPPolicy(in.AllowedCIDRs, in.IPMode, defaultMode)
	if err != nil {
		return domain.APICredential{}, "", err
	}
	if _, err := s.tenants.GetTenant(ctx, tenantID); err != nil {
		return domain.APICredential{}, "", err
	}
	if err := s.requireEnvironment(ctx, tenantID, in.Environment); err != nil {
		return domain.APICredential{}, "", err
	}
	c, secret, err := s.mint(tenantID, in.Environment, name, actor, scopes, ttl)
	if err != nil {
		return domain.APICredential{}, "", err
	}
	c.AllowedCIDRs, c.IPMode = cidrs, mode
	if err := s.repo.CreateCredential(ctx, c); err != nil {
		return domain.APICredential{}, "", err
	}
	return c, secret, nil
}

// List returns a tenant's credentials, newest first. Secrets are never included.
func (s *CredentialService) List(ctx context.Context, tenantID uuid.UUID) ([]domain.APICredential, error) {
	return s.repo.ListCredentials(ctx, tenantID)
}

// Rotate issues a successor with the same name, environment and scopes and ends
// the old credential's term at now+overlap, so both work during the overlap.
// overlap 0 means domain.RotationDefaultOverlap. A credential that is revoked,
// expired or already rotated cannot be rotated.
func (s *CredentialService) Rotate(ctx context.Context, tenantID, id uuid.UUID, actor string, overlap time.Duration, expiresInDays int) (domain.APICredential, string, error) {
	prev, err := s.repo.GetCredential(ctx, id)
	if err != nil {
		return domain.APICredential{}, "", err
	}
	if prev.TenantID != tenantID {
		return domain.APICredential{}, "", domain.ErrNotFound
	}
	now := s.now()
	if !prev.Usable(now) {
		return domain.APICredential{}, "", ValidationError{Msg: "only an active credential can be rotated; create a new one"}
	}
	if prev.RotatedTo != nil {
		return domain.APICredential{}, "", ValidationError{Msg: "this credential was already rotated"}
	}
	if err := s.requireEnvironment(ctx, tenantID, prev.Environment); err != nil {
		return domain.APICredential{}, "", err
	}
	if overlap == 0 {
		overlap = domain.RotationDefaultOverlap
	}
	if overlap < 0 || overlap > domain.RotationMaxOverlap {
		return domain.APICredential{}, "", ValidationError{Msg: "overlap_seconds must be between 0 and 604800 (7 days)"}
	}
	_, _, ttl, err := normalizeCredential(prev.Name, prev.Scopes, expiresInDays)
	if err != nil {
		return domain.APICredential{}, "", err
	}
	next, secret, err := s.mint(prev.TenantID, prev.Environment, prev.Name, actor, prev.Scopes, ttl)
	if err != nil {
		return domain.APICredential{}, "", err
	}
	next.AllowedCIDRs, next.IPMode = prev.AllowedCIDRs, prev.IPMode
	end := now.Add(overlap)
	if end.After(prev.ExpiresAt) {
		end = prev.ExpiresAt // rotating never extends the old term
	}
	if err := s.repo.RotateCredential(ctx, prev.ID, end, next); err != nil {
		return domain.APICredential{}, "", err
	}
	return next, secret, nil
}

// Revoke ends a credential immediately. Revoking twice is a no-op.
func (s *CredentialService) Revoke(ctx context.Context, tenantID, id uuid.UUID) error {
	c, err := s.repo.GetCredential(ctx, id)
	if err != nil {
		return err
	}
	if c.TenantID != tenantID {
		return domain.ErrNotFound
	}
	return s.repo.RevokeCredential(ctx, id)
}

// UpdateIPAllowlist replaces a credential's allow-list and/or mode (nil cidrs
// keeps the list, empty mode keeps the mode), audited. A revoked credential is
// not editable.
func (s *CredentialService) UpdateIPAllowlist(ctx context.Context, tenantID, id uuid.UUID, cidrs *[]string, mode string) (domain.APICredential, error) {
	c, err := s.repo.GetCredential(ctx, id)
	if err != nil {
		return domain.APICredential{}, err
	}
	if c.TenantID != tenantID {
		return domain.APICredential{}, domain.ErrNotFound
	}
	if c.Revoked() {
		return domain.APICredential{}, ValidationError{Msg: "a revoked credential cannot be edited"}
	}
	next := c.AllowedCIDRs
	if cidrs != nil {
		next = *cidrs
	}
	defaultMode := c.IPMode
	if len(next) == 0 {
		defaultMode = domain.IPModeObserve // emptying the list drops enforce unless asked otherwise
	}
	list, mode, err := resolveIPPolicy(next, mode, defaultMode)
	if err != nil {
		return domain.APICredential{}, err
	}
	if err := s.repo.UpdateIPAllowlist(ctx, c, list, mode); err != nil {
		return domain.APICredential{}, err
	}
	c.AllowedCIDRs, c.IPMode = list, mode
	return c, nil
}

// ListIPEvents returns the addresses most recently seen outside a credential's
// allow-list (at most 50), newest first.
func (s *CredentialService) ListIPEvents(ctx context.Context, tenantID, id uuid.UUID) ([]domain.IPEvent, error) {
	c, err := s.repo.GetCredential(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.TenantID != tenantID {
		return nil, domain.ErrNotFound
	}
	return s.repo.ListIPEvents(ctx, tenantID, id, 50)
}

// checkIP applies the credential's allow-list to the caller's address. It runs
// only after the HMAC proved the caller holds the secret, so the rows it writes
// are bounded by who holds one. In observe mode a failure to record is logged
// and the request passes; in enforce mode the request is refused either way.
func (s *CredentialService) checkIP(ctx context.Context, c domain.APICredential, clientIP string) error {
	if len(c.AllowedCIDRs) == 0 || c.AllowsIP(clientIP) {
		return nil
	}
	ip := "unknown"
	if a, err := netip.ParseAddr(clientIP); err == nil {
		ip = a.Unmap().WithZone("").String()
	}
	enforce := c.IPMode == domain.IPModeEnforce
	outcome := "observed"
	if enforce {
		outcome = "rejected"
	}
	if err := s.repo.RecordIPEvent(ctx, c, ip, outcome); err != nil {
		slog.Error("record credential ip event failed", "credential_id", c.ID, "ip", ip, "error", err)
	}
	if !enforce {
		return nil
	}
	return sigErr(http.StatusForbidden, httpx.CodeIPNotAllowed, "this credential may not be used from "+ip)
}

// PurgeNonces deletes the nonces past their retention.
func (s *CredentialService) PurgeNonces(ctx context.Context) (int64, error) {
	return s.repo.PurgeNonces(ctx, s.now())
}

// RunNonceSweeper purges expired nonces every interval until ctx ends.
func (s *CredentialService) RunNonceSweeper(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := s.PurgeNonces(ctx); err != nil {
				slog.Warn("purge signature nonces failed", "error", err)
			} else if n > 0 {
				slog.Info("purged expired signature nonces", "count", n)
			}
			if s.security != nil {
				if _, err := s.security.PurgeRejectionCounters(ctx, s.now().Add(-24*time.Hour)); err != nil {
					slog.Warn("purge rejection counters failed", "error", err)
				}
			}
		}
	}
}

// dummySecret keeps the cost of an unknown key id equal to a known one.
const dummySecret = "as_sandbox_timing_equalizer_dummy_secret_not_a_credential"

// Verify checks a signed request's material (ADR-023). The order matters:
// everything that reveals the state of a credential (revoked, expired, wrong
// environment, skew) is decided only after the HMAC proves the caller holds the
// secret, and the nonce is consumed last so that an unauthenticated caller can
// never burn one.
func (s *CredentialService) Verify(ctx context.Context, in reqsig.VerifyRequest) (reqsig.VerifyResponse, error) {
	var cred domain.APICredential
	res, err := s.verify(ctx, in, &cred)
	s.observe(ctx, in, cred, err)
	return res, err
}

// verify is Verify; cred is set as soon as the key id names a credential, so
// the caller can attribute a refusal to it.
func (s *CredentialService) verify(ctx context.Context, in reqsig.VerifyRequest, seen *domain.APICredential) (reqsig.VerifyResponse, error) {
	bad := sigErr(http.StatusUnauthorized, httpx.CodeSignatureInvalid, "the request signature is invalid")

	if s.cipher == nil {
		return reqsig.VerifyResponse{}, sigErr(http.StatusServiceUnavailable, httpx.CodeServiceUnavailable, "api credentials are not configured")
	}
	if in.Signature == "" || in.Nonce == "" || in.Timestamp == "" || in.APIKey == "" {
		return reqsig.VerifyResponse{}, sigErr(http.StatusUnauthorized, httpx.CodeSignatureMissing, "X-Api-Key, X-Timestamp, X-Nonce and X-Signature are all required")
	}
	if !domain.ValidAPIKeyID(in.APIKey) || !reqsig.ValidNonce(in.Nonce) || len(in.BodySHA256) != 64 {
		return reqsig.VerifyResponse{}, bad
	}
	if _, err := strconv.ParseInt(in.Timestamp, 10, 64); err != nil {
		return reqsig.VerifyResponse{}, bad
	}

	cred, err := s.repo.GetCredentialByAPIKey(ctx, in.APIKey)
	found := err == nil
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return reqsig.VerifyResponse{}, fmt.Errorf("app: load credential: %w", err)
	}
	if found {
		*seen = cred
	}
	secret := dummySecret
	if found {
		if secret, err = s.cipher.Decrypt(cred.SecretEnc, cred.ID.String()); err != nil {
			return reqsig.VerifyResponse{}, fmt.Errorf("app: open credential %s: %w", cred.ID, err)
		}
	}
	canonical, err := reqsig.Canonical(in.Request)
	if err != nil {
		return reqsig.VerifyResponse{}, bad
	}
	if !reqsig.Valid(secret, canonical, in.Signature) || !found {
		return reqsig.VerifyResponse{}, bad
	}

	// The caller holds the secret: say precisely why it is refused.
	now := s.now()
	switch {
	case cred.Revoked():
		return reqsig.VerifyResponse{}, sigErr(http.StatusUnauthorized, httpx.CodeCredentialRevoked, "this credential was revoked")
	case cred.Expired(now):
		return reqsig.VerifyResponse{}, sigErr(http.StatusUnauthorized, httpx.CodeCredentialExpired, "this credential expired; rotate or create a new one")
	case in.Environment != "" && in.Environment != cred.Environment:
		return reqsig.VerifyResponse{}, sigErr(http.StatusForbidden, httpx.CodeEnvironmentMismatch,
			"this credential belongs to the "+cred.Environment+" environment, not "+in.Environment)
	}
	if err := reqsig.CheckTimestamp(in.Timestamp, now); err != nil {
		return reqsig.VerifyResponse{}, sigErr(http.StatusUnauthorized, httpx.CodeTimestampSkew, "X-Timestamp must be within 300 seconds of the server clock")
	}
	tenant, err := s.tenants.GetTenant(ctx, cred.TenantID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return reqsig.VerifyResponse{}, bad
		}
		return reqsig.VerifyResponse{}, fmt.Errorf("app: load tenant: %w", err)
	}
	if !tenant.Active() {
		return reqsig.VerifyResponse{}, sigErr(http.StatusForbidden, httpx.CodeForbidden, "the tenant is not active")
	}
	// An account that lost its approval (suspended, or never approved) cannot
	// sign live requests even with a valid, unexpired credential.
	if err := s.requireEnvironment(ctx, cred.TenantID, cred.Environment); err != nil {
		return reqsig.VerifyResponse{}, sigErr(http.StatusForbidden, httpx.CodeForbidden, err.Error())
	}
	if err := s.checkIP(ctx, cred, in.ClientIP); err != nil {
		return reqsig.VerifyResponse{}, err
	}
	fresh, err := s.repo.ConsumeNonce(ctx, cred.ID, in.Nonce, now.Add(reqsig.NonceTTL))
	if err != nil {
		return reqsig.VerifyResponse{}, fmt.Errorf("app: consume nonce: %w", err)
	}
	if !fresh {
		return reqsig.VerifyResponse{}, sigErr(http.StatusUnauthorized, httpx.CodeNonceReused, "this X-Nonce was already used; send a new one per request")
	}
	return reqsig.VerifyResponse{
		CredentialID: cred.ID.String(), TenantID: cred.TenantID.String(),
		Environment: cred.Environment, Scopes: cred.Scopes,
	}, nil
}
