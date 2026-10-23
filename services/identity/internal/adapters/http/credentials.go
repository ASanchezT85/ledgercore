// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// CredentialPort is the API-credential use case set; *app.CredentialService
// implements it.
type CredentialPort interface {
	Create(ctx context.Context, tenantID uuid.UUID, actor string, in app.CredentialInput) (domain.APICredential, string, error)
	List(ctx context.Context, tenantID uuid.UUID) ([]domain.APICredential, error)
	Rotate(ctx context.Context, tenantID, id uuid.UUID, actor string, overlap time.Duration, expiresInDays int) (domain.APICredential, string, error)
	Revoke(ctx context.Context, tenantID, id uuid.UUID) error
	UpdateIPAllowlist(ctx context.Context, tenantID, id uuid.UUID, cidrs *[]string, mode string) (domain.APICredential, error)
	ListIPEvents(ctx context.Context, tenantID, id uuid.UUID) ([]domain.IPEvent, error)
	ListSecurityAlerts(ctx context.Context, tenantID uuid.UUID) ([]domain.SecurityAlert, error)
	Verify(ctx context.Context, in reqsig.VerifyRequest) (reqsig.VerifyResponse, error)
}

// WithCredentials enables API credentials (ADR-023). internalToken guards the
// verification route that the other services call; empty keeps that route
// closed (503), so signed requests fail closed.
func (s *Server) WithCredentials(c CredentialPort, internalToken string) *Server {
	s.creds = c
	s.internalToken = internalToken
	return s
}

func (s *Server) registerCredentials(mux *http.ServeMux) {
	// The other services' middleware calls this; the gateway does not publish it.
	mux.Handle("POST "+reqsig.VerifyPath, s.internal(s.handleVerifySignature))
	// Console (session + CSRF): owners and admins only.
	if s.auth != nil {
		mux.Handle("GET /v1/api-credentials", s.session(s.handleListCredentials))
		mux.Handle("POST /v1/api-credentials", s.session(s.handleCreateCredential))
		mux.Handle("POST /v1/api-credentials/{id}/rotate", s.session(s.handleRotateCredential))
		mux.Handle("DELETE /v1/api-credentials/{id}", s.session(s.handleRevokeCredential))
		mux.Handle("PUT /v1/api-credentials/{id}/ip-allowlist", s.session(s.handleUpdateIPAllowlist))
		mux.Handle("GET /v1/api-credentials/{id}/ip-events", s.session(s.handleListIPEvents))
		mux.Handle("GET /v1/security-alerts", s.session(s.handleListSecurityAlerts))
	}
	// Bootstrap and incident response (admin token).
	mux.Handle("POST /v1/tenants/{id}/api-credentials", s.admin(s.handleAdminCreateCredential))
	mux.Handle("DELETE /v1/tenants/{id}/api-credentials/{cid}", s.admin(s.handleAdminRevokeCredential))
}

// internal gates the service-to-service routes with X-Internal-Token (constant
// time). Without a configured token the route is closed, never open.
func (s *Server) internal(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.internalToken == "" {
			httpx.WriteError(w, r, http.StatusServiceUnavailable, httpx.CodeServiceUnavailable, "LEDGERCORE_INTERNAL_TOKEN is not configured")
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(reqsig.InternalTokenHeader)), []byte(s.internalToken)) != 1 {
			httpx.WriteError(w, r, http.StatusUnauthorized, httpx.CodeUnauthorized, "internal token is missing or incorrect")
			return
		}
		next(w, r)
	})
}

func (s *Server) handleVerifySignature(w http.ResponseWriter, r *http.Request) {
	var req reqsig.VerifyRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	res, err := s.creds.Verify(r.Context(), req)
	var se *app.SignatureError
	switch {
	case errors.As(err, &se):
		httpx.WriteError(w, r, se.Status, se.Code, se.Msg)
	case err != nil:
		slog.Error("verify signature failed", "error", err, "request_id", httpx.RequestIDFromContext(r.Context()))
		httpx.WriteError(w, r, http.StatusInternalServerError, httpx.CodeInternal, "an internal error occurred")
	default:
		httpx.WriteJSON(w, http.StatusOK, res)
	}
}

// ---- Shapes ----------------------------------------------------------------

type credentialResponse struct {
	ID           uuid.UUID  `json:"id"`
	TenantID     uuid.UUID  `json:"tenant_id"`
	Environment  string     `json:"environment"`
	Name         string     `json:"name"`
	APIKey       string     `json:"api_key"`
	Scopes       []string   `json:"scopes"`
	AllowedCIDRs []string   `json:"allowed_cidrs"`
	IPMode       string     `json:"ip_mode"` // observe | enforce; only matters while allowed_cidrs is not empty
	Status       string     `json:"status"`  // active | expired | revoked
	CreatedBy    string     `json:"created_by"`
	CreatedAt    time.Time  `json:"created_at"`
	ExpiresAt    time.Time  `json:"expires_at"`
	RevokedAt    *time.Time `json:"revoked_at"`
	RotatedTo    *uuid.UUID `json:"rotated_to"`
	APISecret    string     `json:"api_secret,omitempty"` // present only on creation and rotation
}

func toCredentialResponse(c domain.APICredential, secret string, now time.Time) credentialResponse {
	status := "active"
	switch {
	case c.Revoked():
		status = "revoked"
	case c.Expired(now):
		status = "expired"
	}
	return credentialResponse{
		ID: c.ID, TenantID: c.TenantID, Environment: c.Environment, Name: c.Name, APIKey: c.APIKey,
		Scopes: c.Scopes, AllowedCIDRs: c.AllowedCIDRs, IPMode: c.IPMode, Status: status, CreatedBy: c.CreatedBy,
		CreatedAt: c.CreatedAt, ExpiresAt: c.ExpiresAt, RevokedAt: c.RevokedAt, RotatedTo: c.RotatedTo,
		APISecret: secret,
	}
}

type createCredentialRequest struct {
	Environment   string   `json:"environment"`
	Name          string   `json:"name"`
	Scopes        []string `json:"scopes"`
	ExpiresInDays int      `json:"expires_in_days"`
	AllowedCIDRs  []string `json:"allowed_cidrs"`
	IPMode        string   `json:"ip_mode"`
}

type ipAllowlistRequest struct {
	// AllowedCIDRs nil keeps the list; [] clears it.
	AllowedCIDRs *[]string `json:"allowed_cidrs"`
	IPMode       string    `json:"ip_mode"`
}

type ipEventResponse struct {
	IP          string    `json:"ip"`
	Outcome     string    `json:"outcome"`
	Hits        int64     `json:"hits"`
	FirstSeenAt time.Time `json:"first_seen_at"`
	LastSeenAt  time.Time `json:"last_seen_at"`
}

type rotateCredentialRequest struct {
	OverlapSeconds int `json:"overlap_seconds"`
	ExpiresInDays  int `json:"expires_in_days"`
}

// writeCredentialWithSecret answers a creation/rotation: the secret appears in
// this response and nowhere else, so it must not be cached.
func writeCredentialWithSecret(w http.ResponseWriter, status int, c domain.APICredential, secret string) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, status, toCredentialResponse(c, secret, time.Now()))
}

// ---- Console (session) handlers ----------------------------------------------

func credentialActor(au app.Authenticated) string { return "user:" + au.User.ID.String() }

func (s *Server) handleListCredentials(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if !au.User.Role.CanManageCredentials() {
		writeServiceError(w, r, app.ErrForbidden)
		return
	}
	list, err := s.creds.List(r.Context(), au.Tenant.ID)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	now := time.Now()
	out := make([]credentialResponse, 0, len(list))
	for _, c := range list {
		out = append(out, toCredentialResponse(c, "", now))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleCreateCredential(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if !au.User.Role.CanManageCredentials() {
		writeServiceError(w, r, app.ErrForbidden)
		return
	}
	var req createCredentialRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	// A sandbox tenant (the public trial) only ever gets sandbox credentials.
	if au.Tenant.ExpiresAt != nil && req.Environment != domain.EnvironmentSandbox {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "a sandbox tenant can only create sandbox credentials")
		return
	}
	c, secret, err := s.creds.Create(r.Context(), au.Tenant.ID, credentialActor(au), app.CredentialInput{
		Environment: req.Environment, Name: req.Name, Scopes: req.Scopes, ExpiresInDays: req.ExpiresInDays,
		AllowedCIDRs: req.AllowedCIDRs, IPMode: req.IPMode,
	})
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeCredentialWithSecret(w, http.StatusCreated, c, secret)
}

func (s *Server) handleRotateCredential(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if !au.User.Role.CanManageCredentials() {
		writeServiceError(w, r, app.ErrForbidden)
		return
	}
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var req rotateCredentialRequest
	if r.ContentLength != 0 { // the body is optional: {} and no body both mean the defaults
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
			return
		}
	}
	c, secret, err := s.creds.Rotate(r.Context(), au.Tenant.ID, id, credentialActor(au),
		time.Duration(req.OverlapSeconds)*time.Second, req.ExpiresInDays)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeCredentialWithSecret(w, http.StatusCreated, c, secret)
}

func (s *Server) handleRevokeCredential(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if !au.User.Role.CanManageCredentials() {
		writeServiceError(w, r, app.ErrForbidden)
		return
	}
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	if err := s.creds.Revoke(r.Context(), au.Tenant.ID, id); err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}

func (s *Server) handleUpdateIPAllowlist(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if !au.User.Role.CanManageCredentials() {
		writeServiceError(w, r, app.ErrForbidden)
		return
	}
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var req ipAllowlistRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	c, err := s.creds.UpdateIPAllowlist(r.Context(), au.Tenant.ID, id, req.AllowedCIDRs, req.IPMode)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toCredentialResponse(c, "", time.Now()))
}

func (s *Server) handleListIPEvents(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if !au.User.Role.CanManageCredentials() {
		writeServiceError(w, r, app.ErrForbidden)
		return
	}
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	events, err := s.creds.ListIPEvents(r.Context(), au.Tenant.ID, id)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := make([]ipEventResponse, 0, len(events))
	for _, e := range events {
		out = append(out, ipEventResponse{IP: e.IP, Outcome: e.Outcome, Hits: e.Hits, FirstSeenAt: e.FirstSeenAt, LastSeenAt: e.LastSeenAt})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

type securityAlertResponse struct {
	ID           int64          `json:"id"`
	OccurredAt   time.Time      `json:"occurred_at"`
	Kind         string         `json:"kind"`     // credential_first_use | credential_new_ip | rejection_burst
	Severity     string         `json:"severity"` // info | warning | high
	CredentialID *uuid.UUID     `json:"credential_id"`
	ClientIP     string         `json:"client_ip"`
	Details      map[string]any `json:"details"`
}

// handleListSecurityAlerts lists the tenant's latest alerts (at most 100),
// newest first. Owners and admins only, like the credentials they are about.
func (s *Server) handleListSecurityAlerts(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if !au.User.Role.CanManageCredentials() {
		writeServiceError(w, r, app.ErrForbidden)
		return
	}
	alerts, err := s.creds.ListSecurityAlerts(r.Context(), au.Tenant.ID)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := make([]securityAlertResponse, 0, len(alerts))
	for _, a := range alerts {
		out = append(out, securityAlertResponse{ID: a.ID, OccurredAt: a.OccurredAt, Kind: a.Kind, Severity: a.Severity,
			CredentialID: a.CredentialID, ClientIP: a.ClientIP, Details: a.Details})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

// ---- Admin handlers ----------------------------------------------------------

func (s *Server) handleAdminCreateCredential(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var req createCredentialRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	c, secret, err := s.creds.Create(r.Context(), tenantID, audit.ActorAdmin, app.CredentialInput{
		Environment: req.Environment, Name: req.Name, Scopes: req.Scopes, ExpiresInDays: req.ExpiresInDays,
		AllowedCIDRs: req.AllowedCIDRs, IPMode: req.IPMode,
	})
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeCredentialWithSecret(w, http.StatusCreated, c, secret)
}

func (s *Server) handleAdminRevokeCredential(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(r.PathValue("cid"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "credential id must be a valid UUID")
		return
	}
	if err := s.creds.Revoke(r.Context(), tenantID, id); err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}
