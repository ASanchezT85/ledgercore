// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// Passkeys (WebAuthn): a second 2FA method next to TOTP. Listing and the
// assertion challenge accept a password_verified session (the login prompt
// needs them); everything that changes the passkey set needs an active one.
func (s *Server) registerPasskeys(mux *http.ServeMux) {
	mux.Handle("GET /v1/auth/passkeys", s.pendingSession(s.handleListPasskeys))
	mux.Handle("POST /v1/auth/passkeys/assertion", s.pendingSession(s.handlePasskeyAssertion))
	mux.Handle("POST /v1/auth/passkeys/registration", s.session(s.handleBeginPasskey))
	mux.Handle("POST /v1/auth/passkeys/registration/finish", s.session(s.handleFinishPasskey))
	mux.Handle("DELETE /v1/auth/passkeys/{id}", s.session(s.handleRevokePasskey))
}

// passkeyBody is a browser answer to a challenge: the id handed out with the
// options and PublicKeyCredential.toJSON().
type passkeyBody struct {
	ChallengeID string          `json:"challenge_id"`
	Credential  json.RawMessage `json:"credential"`
}

func (p passkeyBody) assertion(w http.ResponseWriter, r *http.Request) (*app.PasskeyAssertion, bool) {
	id, err := uuid.Parse(p.ChallengeID)
	if err != nil || len(p.Credential) == 0 {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "passkey needs challenge_id and credential")
		return nil, false
	}
	return &app.PasskeyAssertion{ChallengeID: id, Credential: p.Credential}, true
}

func countSet(set ...bool) (n int) {
	for _, b := range set {
		if b {
			n++
		}
	}
	return n
}

type passkeyResponse struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func toPasskeyResponse(p domain.Passkey) passkeyResponse {
	return passkeyResponse{ID: p.ID, Name: p.Name, CreatedAt: p.CreatedAt, LastUsedAt: p.LastUsedAt}
}

func (s *Server) handleListPasskeys(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	list, err := s.auth.ListPasskeys(r.Context(), au)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := make([]passkeyResponse, 0, len(list))
	for _, p := range list {
		out = append(out, toPasskeyResponse(p))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handlePasskeyAssertion(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	id, options, err := s.auth.BeginPasskeyAssertion(r.Context(), au)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	noStore(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"challenge_id": id, "options": options.Response})
}

func (s *Server) handleBeginPasskey(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	code, ok := decodeCode(w, r)
	if !ok {
		return
	}
	id, creation, err := s.auth.BeginPasskeyRegistration(r.Context(), au, code, s.clientIP(r))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	noStore(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"challenge_id": id, "options": creation.Response})
}

func (s *Server) handleFinishPasskey(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	var req struct {
		passkeyBody
		Name string `json:"name"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "invalid body")
		return
	}
	as, ok := req.assertion(w, r)
	if !ok {
		return
	}
	p, err := s.auth.FinishPasskeyRegistration(r.Context(), au, as.ChallengeID, req.Name, as.Credential)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toPasskeyResponse(p))
}

func (s *Server) handleRevokePasskey(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	if err := s.auth.RevokePasskey(r.Context(), au, id); err != nil {
		writeServiceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
