// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/keycrypt"
)

// IntegrationCacheTTL is how long a resolved value (or a miss) is kept. A
// rotation made through this service invalidates at once; one made on another
// instance is seen within this time.
const IntegrationCacheTTL = 30 * time.Second

// MaxIntegrationSecret bounds one stored value.
const MaxIntegrationSecret = 4096

// ErrIntegrationsDisabled: the store needs LEDGERCORE_MASTER_KEY to seal values.
var ErrIntegrationsDisabled = errors.New("integration secrets need LEDGERCORE_MASTER_KEY")

// Where a resolved value came from.
const (
	SourceDatabase    = "database"
	SourceEnvironment = "environment"
)

// IntegrationSecret is a stored value's metadata. The value never leaves the
// store except through IntegrationService.Resolve.
type IntegrationSecret struct {
	Provider, Environment, Name string
	RotatedAt                   time.Time
	RotatedBy                   string
}

// IntegrationRepository stores sealed values. Put and Delete write the audit
// row (never the value) in the same transaction.
type IntegrationRepository interface {
	ListIntegrationSecrets(ctx context.Context) ([]IntegrationSecret, error)
	// GetIntegrationSecret returns the sealed value; domain.ErrNotFound when absent.
	GetIntegrationSecret(ctx context.Context, provider, environment, name string) (string, error)
	PutIntegrationSecret(ctx context.Context, provider, environment, name, sealed string, now time.Time) (created bool, err error)
	// DeleteIntegrationSecret returns domain.ErrNotFound when absent.
	DeleteIntegrationSecret(ctx context.Context, provider, environment, name string) error
}

// IntegrationKeyStatus is one key of a contract, as the console shows it.
type IntegrationKeyStatus struct {
	Name       string
	Required   bool
	Configured bool
	Source     string // SourceDatabase, SourceEnvironment or "" when missing
	RotatedAt  *time.Time
	RotatedBy  string
}

// IntegrationStatus is one integration in one environment.
type IntegrationStatus struct {
	Provider    string
	Environment string
	Ready       bool // every required key is configured
	Keys        []IntegrationKeyStatus
}

type cachedSecret struct {
	value, source string
	expires       time.Time
}

// IntegrationService is the one place LedgerCore's integration secrets live
// (roadmap 7.9, ADR-026): sealed in the database, resolved with a short cache,
// `.env` kept as the fallback for the environment the process serves.
type IntegrationService struct {
	repo        IntegrationRepository
	cipher      *keycrypt.Cipher // nil: no master key, nothing can be sealed or opened
	fallbackEnv string
	lookupEnv   func(string) string
	now         func() time.Time

	mu    sync.Mutex
	cache map[string]cachedSecret
}

// NewIntegrationService wires the store. fallbackEnv is the only environment
// that falls back to LEDGERCORE_<PROVIDER>_<NAME>, so a sandbox lookup never
// quietly picks up a live credential.
func NewIntegrationService(repo IntegrationRepository, cipher *keycrypt.Cipher, fallbackEnv string, lookupEnv func(string) string) *IntegrationService {
	return &IntegrationService{repo: repo, cipher: cipher, fallbackEnv: fallbackEnv, lookupEnv: lookupEnv,
		now: func() time.Time { return time.Now().UTC() }, cache: map[string]cachedSecret{}}
}

// integrationAAD binds a sealed value to its row, so it cannot be moved to another key.
func integrationAAD(provider, environment, name string) string {
	return "integration:" + provider + ":" + environment + ":" + name
}

func integrationKey(provider, environment, name string) string {
	return provider + "/" + environment + "/" + name
}

// Invalidate drops every cached key of a provider in an environment.
func (s *IntegrationService) Invalidate(provider, environment string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := provider + "/" + environment + "/"
	for k := range s.cache {
		if strings.HasPrefix(k, prefix) {
			delete(s.cache, k)
		}
	}
}

// Resolve returns a key's value and where it came from: the database first,
// then the environment variable. found is false when neither has it. This is
// the only call that opens a secret; its callers are LedgerCore's own code,
// never the API.
func (s *IntegrationService) Resolve(ctx context.Context, provider, environment, name string) (value, source string, found bool, err error) {
	k := integrationKey(provider, environment, name)
	s.mu.Lock()
	c, ok := s.cache[k]
	s.mu.Unlock()
	if ok && s.now().Before(c.expires) {
		return c.value, c.source, c.source != "", nil
	}
	sealed, err := s.repo.GetIntegrationSecret(ctx, provider, environment, name)
	switch {
	case err == nil:
		if s.cipher == nil {
			return "", "", false, ErrIntegrationsDisabled
		}
		if value, err = s.cipher.Decrypt(sealed, integrationAAD(provider, environment, name)); err != nil {
			return "", "", false, err
		}
		source = SourceDatabase
	case errors.Is(err, domain.ErrNotFound):
		if environment == s.fallbackEnv {
			if v := s.lookupEnv(domain.IntegrationEnvVar(provider, name)); v != "" {
				value, source = v, SourceEnvironment
			}
		}
	default:
		return "", "", false, err
	}
	s.mu.Lock()
	s.cache[k] = cachedSecret{value, source, s.now().Add(IntegrationCacheTTL)}
	s.mu.Unlock()
	return value, source, source != "", nil
}

// Status lists every contract in every environment with what is configured and
// from where. It reads metadata only: no value is opened or returned.
func (s *IntegrationService) Status(ctx context.Context, au Authenticated) ([]IntegrationStatus, error) {
	if err := requireOperator(au); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListIntegrationSecrets(ctx)
	if err != nil {
		return nil, err
	}
	stored := map[string]IntegrationSecret{}
	for _, r := range rows {
		stored[integrationKey(r.Provider, r.Environment, r.Name)] = r
	}
	var out []IntegrationStatus
	for _, c := range domain.IntegrationContracts {
		for _, env := range []string{domain.EnvironmentSandbox, domain.EnvironmentLive} {
			st := IntegrationStatus{Provider: c.Provider, Environment: env, Ready: true}
			for _, k := range c.Keys {
				ks := IntegrationKeyStatus{Name: k.Name, Required: k.Required}
				if r, ok := stored[integrationKey(c.Provider, env, k.Name)]; ok {
					t := r.RotatedAt
					ks.Configured, ks.Source, ks.RotatedAt, ks.RotatedBy = true, SourceDatabase, &t, r.RotatedBy
				} else if env == s.fallbackEnv && s.lookupEnv(domain.IntegrationEnvVar(c.Provider, k.Name)) != "" {
					ks.Configured, ks.Source = true, SourceEnvironment
				}
				if k.Required && !ks.Configured {
					st.Ready = false
				}
				st.Keys = append(st.Keys, ks)
			}
			out = append(out, st)
		}
	}
	return out, nil
}

func checkIntegrationKey(provider, environment, name string) error {
	c, ok := domain.FindIntegrationContract(provider)
	if !ok {
		return ValidationError{Msg: "unknown integration provider"}
	}
	if !domain.ValidEnvironment(environment) {
		return ValidationError{Msg: "environment must be sandbox or live"}
	}
	if !c.HasKey(name) {
		return ValidationError{Msg: "that key is not part of the integration's contract"}
	}
	return nil
}

// Set stores or rotates a key. The value is sealed before it reaches the
// repository and is never returned; created tells a first write from a rotation.
func (s *IntegrationService) Set(ctx context.Context, au Authenticated, provider, environment, name, value string) (created bool, err error) {
	if err := requireOperator(au); err != nil {
		return false, err
	}
	if err := checkIntegrationKey(provider, environment, name); err != nil {
		return false, err
	}
	if value == "" || len(value) > MaxIntegrationSecret {
		return false, ValidationError{Msg: "secret is required and must be at most 4096 bytes"}
	}
	if s.cipher == nil {
		return false, ErrIntegrationsDisabled
	}
	sealed, err := s.cipher.Encrypt(value, integrationAAD(provider, environment, name))
	if err != nil {
		return false, err
	}
	created, err = s.repo.PutIntegrationSecret(userCtx(ctx, au.User.ID), provider, environment, name, sealed, s.now())
	s.Invalidate(provider, environment)
	return created, err
}

// Delete removes a key from the database; the environment fallback, if any, applies again.
func (s *IntegrationService) Delete(ctx context.Context, au Authenticated, provider, environment, name string) error {
	if err := requireOperator(au); err != nil {
		return err
	}
	if err := checkIntegrationKey(provider, environment, name); err != nil {
		return err
	}
	err := s.repo.DeleteIntegrationSecret(userCtx(ctx, au.User.ID), provider, environment, name)
	s.Invalidate(provider, environment)
	return err
}
