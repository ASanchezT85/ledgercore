// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"net/http"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// Second factor (roadmap 7.3). These accept a password_verified session: it is
// what a user holds between typing the password and proving the factor.
func (s *Server) registerTwoFactor(mux *http.ServeMux) {
	mux.Handle("GET /v1/auth/2fa", s.pendingSession(s.handleTwoFactorStatus))
	mux.Handle("POST /v1/auth/2fa/enrollment", s.pendingSession(s.handleStartEnrollment))
	mux.Handle("POST /v1/auth/2fa/enrollment/confirm", s.pendingSession(s.handleConfirmEnrollment))
	mux.Handle("POST /v1/auth/2fa/verify", s.pendingSession(s.handleVerifySecondFactor))
	// Active sessions only: regenerating needs a fresh code from the authenticator.
	mux.Handle("POST /v1/auth/2fa/recovery-codes", s.session(s.handleRegenerateRecoveryCodes))
	// Step-up (ADR-030): a fresh code buys a short-lived elevated token.
	mux.Handle("POST /v1/auth/2fa/step-up", s.session(s.handleStepUp))
}

// noStore keeps secrets and recovery codes out of any cache.
func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

type codeRequest struct {
	Code string `json:"code"`
}

func decodeCode(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req codeRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Code == "" || len(req.Code) > 32 {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "code is required")
		return "", false
	}
	return req.Code, true
}

func (s *Server) handleTwoFactorStatus(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	st, err := s.auth.TwoFactorStatus(r.Context(), au)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"state":                    au.Session.State,
		"csrf_token":               au.Session.CSRFSecret, // a reloaded page has lost the one login returned
		"user":                     toUserResponse(au.User),
		"enabled":                  st.Enabled,
		"recovery_codes_remaining": st.RecoveryCodesRemaining,
		"passkeys":                 st.Passkeys,
	})
}

func (s *Server) handleStartEnrollment(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	en, err := s.auth.StartEnrollment(r.Context(), au)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	noStore(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"secret": en.Secret, "otpauth_uri": en.URI})
}

func (s *Server) handleConfirmEnrollment(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	code, ok := decodeCode(w, r)
	if !ok {
		return
	}
	codes, err := s.auth.ConfirmEnrollment(r.Context(), au, code, s.clientIP(r))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	noStore(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"state": domain.SessionActive, "recovery_codes": codes})
}

func (s *Server) handleVerifySecondFactor(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	var req struct {
		Code         string       `json:"code"`
		RecoveryCode string       `json:"recovery_code"`
		Passkey      *passkeyBody `json:"passkey"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || len(req.Code) > 32 || len(req.RecoveryCode) > 64 ||
		countSet(req.Code != "", req.RecoveryCode != "", req.Passkey != nil) != 1 {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "send exactly one of code, recovery_code or passkey")
		return
	}
	in := app.SecondFactorInput{Code: req.Code, RecoveryCode: req.RecoveryCode}
	if req.Passkey != nil {
		var ok bool
		if in.Passkey, ok = req.Passkey.assertion(w, r); !ok {
			return
		}
	}
	remaining, err := s.auth.VerifySecondFactor(r.Context(), au, in, s.clientIP(r))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := map[string]any{"state": domain.SessionActive}
	if remaining >= 0 {
		out["recovery_codes_remaining"] = remaining
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (s *Server) handleRegenerateRecoveryCodes(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	code, ok := decodeCode(w, r)
	if !ok {
		return
	}
	codes, err := s.auth.RegenerateRecoveryCodes(r.Context(), au, code, s.clientIP(r))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	noStore(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

func (s *Server) handleStepUp(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	var req struct {
		Code    string       `json:"code"`
		Passkey *passkeyBody `json:"passkey"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || len(req.Code) > 32 || countSet(req.Code != "", req.Passkey != nil) != 1 {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "send exactly one of code or passkey")
		return
	}
	in := app.SecondFactorInput{Code: req.Code}
	if req.Passkey != nil {
		var ok bool
		if in.Passkey, ok = req.Passkey.assertion(w, r); !ok {
			return
		}
	}
	tok, err := s.auth.StepUp(r.Context(), au, in, s.clientIP(r))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	noStore(w)
	httpx.WriteJSON(w, http.StatusOK, tok)
}
