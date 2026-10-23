// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
)

// IntegrationsPort is the integration-secret desk (roadmap 7.9);
// *app.IntegrationService implements it. nil disables the endpoints. Nothing
// here returns a secret value: only what is configured, from where, and who
// rotated it.
type IntegrationsPort interface {
	Status(ctx context.Context, au app.Authenticated) ([]app.IntegrationStatus, error)
	Set(ctx context.Context, au app.Authenticated, provider, environment, name, value string) (bool, error)
	Delete(ctx context.Context, au app.Authenticated, provider, environment, name string) error
}

// WithIntegrations enables the integration-secret desk. It requires WithAuth.
func (s *Server) WithIntegrations(i IntegrationsPort) *Server {
	s.integrations = i
	return s
}

func (s *Server) registerIntegrations(mux *http.ServeMux) {
	mux.Handle("GET /v1/backoffice/integrations", s.session(s.handleIntegrations))
	mux.Handle("PUT /v1/backoffice/integrations/{provider}/{environment}/{name}", s.session(s.handleSetIntegrationSecret))
	mux.Handle("DELETE /v1/backoffice/integrations/{provider}/{environment}/{name}", s.session(s.handleDeleteIntegrationSecret))
}

type integrationKeyDTO struct {
	Name       string     `json:"name"`
	Required   bool       `json:"required"`
	Configured bool       `json:"configured"`
	Source     string     `json:"source,omitempty"`
	RotatedAt  *time.Time `json:"rotated_at,omitempty"`
	RotatedBy  string     `json:"rotated_by,omitempty"`
}

type integrationDTO struct {
	Provider    string              `json:"provider"`
	Environment string              `json:"environment"`
	Ready       bool                `json:"ready"`
	Keys        []integrationKeyDTO `json:"keys"`
}

func (s *Server) handleIntegrations(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	list, err := s.integrations.Status(r.Context(), au)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := make([]integrationDTO, 0, len(list))
	for _, st := range list {
		d := integrationDTO{Provider: st.Provider, Environment: st.Environment, Ready: st.Ready, Keys: []integrationKeyDTO{}}
		for _, k := range st.Keys {
			d.Keys = append(d.Keys, integrationKeyDTO{Name: k.Name, Required: k.Required, Configured: k.Configured,
				Source: k.Source, RotatedAt: k.RotatedAt, RotatedBy: k.RotatedBy})
		}
		out = append(out, d)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleSetIntegrationSecret(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	var req struct {
		Secret string `json:"secret"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	created, err := s.integrations.Set(r.Context(), au, r.PathValue("provider"), r.PathValue("environment"), r.PathValue("name"), req.Secret)
	if errors.Is(err, app.ErrIntegrationsDisabled) {
		httpx.WriteError(w, r, http.StatusServiceUnavailable, httpx.CodeServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	httpx.WriteJSON(w, status, map[string]any{"provider": r.PathValue("provider"), "environment": r.PathValue("environment"),
		"name": r.PathValue("name"), "configured": true})
}

func (s *Server) handleDeleteIntegrationSecret(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if err := s.integrations.Delete(r.Context(), au, r.PathValue("provider"), r.PathValue("environment"), r.PathValue("name")); err != nil {
		writeServiceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
