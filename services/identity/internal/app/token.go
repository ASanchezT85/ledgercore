// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// IssuedToken is the OAuth2-style response of POST /v1/auth/token.
type IssuedToken struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

// tokenClaims is the JWT payload. The claim names (tenant_id, env, scopes)
// are the platform contract defined by libs/go/ident.RequireAuth — every
// service validates tokens with that middleware, so the issuer must match it
// exactly.
type tokenClaims struct {
	TenantID    string   `json:"tenant_id"`
	Environment string   `json:"env"`
	Scopes      []string `json:"scopes"`
	StepUpAt    int64    `json:"step_up_at,omitempty"` // ADR-030
	jwt.RegisteredClaims
}

// TokenIssuer signs EdDSA JWTs with the active signing key.
type TokenIssuer struct {
	kid       string
	key       ed25519.PrivateKey
	ttl       time.Duration
	audiences []string
	now       func() time.Time
}

// NewTokenIssuer builds an issuer from a persisted signing key. Tokens carry
// the platform issuer (ident.DefaultIssuer) and every service audience
// (ident.DefaultAudiences) so that each service can validate that its own
// audience is present (LC-013).
func NewTokenIssuer(key domain.SigningKey, ttl time.Duration) (*TokenIssuer, error) {
	if key.Algorithm != domain.AlgorithmEdDSA {
		return nil, fmt.Errorf("app: unsupported signing algorithm %q", key.Algorithm)
	}
	priv, err := key.Ed25519PrivateKey()
	if err != nil {
		return nil, err
	}
	return &TokenIssuer{
		kid:       key.Kid.String(),
		key:       priv,
		ttl:       ttl,
		audiences: ident.DefaultAudiences(),
		now:       func() time.Time { return time.Now().UTC() },
	}, nil
}

// Issue signs a token for the given API key / tenant pair.
func (i *TokenIssuer) Issue(apiKeyID, tenantID uuid.UUID, environment string, scopes []string) (IssuedToken, error) {
	return i.IssueFor("api_key:"+apiKeyID.String(), tenantID, environment, scopes)
}

// IssueFor signs a token for an arbitrary subject ("api_key:<id>" or
// "user:<id>"); the claims are the platform contract either way.
func (i *TokenIssuer) IssueFor(subject string, tenantID uuid.UUID, environment string, scopes []string) (IssuedToken, error) {
	return i.issue(subject, tenantID, environment, scopes, i.ttl, false)
}

// IssueStepUp signs a token that carries a step-up elevation (ADR-030): it
// has step_up_at = now and lives only ident.StepUpTTL, so the elevation and
// the token that carries it end together.
func (i *TokenIssuer) IssueStepUp(subject string, tenantID uuid.UUID, environment string, scopes []string) (IssuedToken, error) {
	return i.issue(subject, tenantID, environment, scopes, ident.StepUpTTL, true)
}

func (i *TokenIssuer) issue(subject string, tenantID uuid.UUID, environment string, scopes []string, ttl time.Duration, stepUp bool) (IssuedToken, error) {
	now := i.now()
	claims := tokenClaims{
		TenantID:    tenantID.String(),
		Environment: environment,
		Scopes:      scopes,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   subject,
			Issuer:    ident.DefaultIssuer,
			Audience:  jwt.ClaimStrings(i.audiences),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			ID:        uuid.NewString(),
		},
	}
	if stepUp {
		claims.StepUpAt = now.Unix()
	}
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["kid"] = i.kid
	signed, err := token.SignedString(i.key)
	if err != nil {
		return IssuedToken{}, fmt.Errorf("app: sign token: %w", err)
	}
	return IssuedToken{
		AccessToken: signed,
		TokenType:   "Bearer",
		ExpiresIn:   int(ttl.Seconds()),
	}, nil
}

// ---- JWKS ------------------------------------------------------------------

// JWK is an RFC 7517 Ed25519 (OKP) public key entry.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	X   string `json:"x"`
	Alg string `json:"alg"`
	Use string `json:"use"`
}

// JWKSDocument is the /.well-known/jwks.json response body.
type JWKSDocument struct {
	Keys []JWK `json:"keys"`
}

// JWKS builds the public key set from every active signing key.
func (s *Service) JWKS(ctx context.Context) (JWKSDocument, error) {
	keys, err := s.signing.ListActiveSigningKeys(ctx)
	if err != nil {
		return JWKSDocument{}, fmt.Errorf("app: list signing keys: %w", err)
	}
	doc := JWKSDocument{Keys: make([]JWK, 0, len(keys))}
	for _, k := range keys {
		pub, err := k.Ed25519PublicKey()
		if err != nil {
			return JWKSDocument{}, fmt.Errorf("app: decode public key %s: %w", k.Kid, err)
		}
		doc.Keys = append(doc.Keys, JWK{
			Kty: "OKP",
			Crv: "Ed25519",
			Kid: k.Kid.String(),
			X:   base64.RawURLEncoding.EncodeToString(pub),
			Alg: domain.AlgorithmEdDSA,
			Use: "sig",
		})
	}
	return doc, nil
}
