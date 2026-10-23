// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// OnboardingPort is the signup and verification use case set (roadmap 7.4);
// *app.OnboardingService implements it. nil disables the endpoints.
type OnboardingPort interface {
	Register(ctx context.Context, in app.RegisterInput) (app.Registered, error)
	VerifyEmail(ctx context.Context, email, code string) error
	ResendEmailCode(ctx context.Context, email string) error
	Account(ctx context.Context, au app.Authenticated) (domain.Account, error)
	SendPhoneCode(ctx context.Context, au app.Authenticated) error
	VerifyPhone(ctx context.Context, au app.Authenticated, code string) error
	RequestReview(ctx context.Context, au app.Authenticated) error
}

// WithOnboarding enables the public signup and the onboarding steps. They
// require WithAuth too: the phone step and the review request need a session.
func (s *Server) WithOnboarding(o OnboardingPort) *Server {
	s.onboarding = o
	return s
}

func (s *Server) registerOnboarding(mux *http.ServeMux) {
	// Public, like the sandbox signup: abuse limits live at the gateway.
	mux.Handle("POST /v1/onboarding/accounts", s.consoleOnly(s.handleRegister))
	mux.Handle("POST /v1/onboarding/email/verify", s.consoleOnly(s.handleVerifyEmail))
	mux.Handle("POST /v1/onboarding/email/resend", s.consoleOnly(s.handleResendEmail))
	// Session: cookie + CSRF on everything that is not a read.
	mux.Handle("GET /v1/onboarding", s.session(s.handleOnboardingStatus))
	mux.Handle("POST /v1/onboarding/phone/send", s.session(s.handleSendPhoneCode))
	mux.Handle("POST /v1/onboarding/phone/verify", s.session(s.handleVerifyPhone))
	mux.Handle("POST /v1/onboarding/review", s.session(s.handleRequestReview))
}

type profileJSON struct {
	Kind               string `json:"kind"`
	LegalName          string `json:"legal_name"`
	RegistrationNumber string `json:"registration_number"`
	TaxID              string `json:"tax_id"`
	Country            string `json:"country"`
	Region             string `json:"region"`
	City               string `json:"city"`
	AddressLine        string `json:"address_line"`
	PostalCode         string `json:"postal_code"`
	Website            string `json:"website"`
	Phone              string `json:"phone"`
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string      `json:"email"`
		Password string      `json:"password"`
		Profile  profileJSON `json:"profile"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if len(req.Password) > 1024 {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "password is too long")
		return
	}
	res, err := s.onboarding.Register(r.Context(), app.RegisterInput{
		Email: req.Email, Password: req.Password, Profile: domain.AccountProfile(req.Profile),
	})
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"tenant_id": res.TenantID, "status": res.Status})
}

func (s *Server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Email == "" || req.Code == "" || len(req.Code) > 32 {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "email and code are required")
		return
	}
	if err := s.onboarding.VerifyEmail(r.Context(), req.Email, req.Code); err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}

func (s *Server) handleResendEmail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if err := s.onboarding.ResendEmailCode(r.Context(), req.Email); err != nil {
		writeServiceError(w, r, err)
		return
	}
	// Same answer whether or not the address belongs to a pending account.
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

type accountResponse struct {
	TenantID uuid.UUID `json:"tenant_id"`
	Status   string    `json:"status"`
	// Steps tells the console which checkmarks to draw.
	Steps           accountSteps `json:"steps"`
	Profile         *profileJSON `json:"profile"`
	SubmittedAt     *time.Time   `json:"submitted_at"`
	DecidedAt       *time.Time   `json:"decided_at"`
	DecisionReason  string       `json:"decision_reason,omitempty"`
	StatusChangedAt time.Time    `json:"status_changed_at"`
}

type accountSteps struct {
	Email     bool `json:"email_verified"`
	TwoFactor bool `json:"two_factor_enrolled"`
	Phone     bool `json:"phone_verified"`
}

func toAccountResponse(a domain.Account) accountResponse {
	out := accountResponse{
		TenantID: a.TenantID, Status: string(a.Status),
		Steps:       accountSteps{Email: a.EmailVerifiedAt != nil, TwoFactor: a.TwoFactorEnrolled, Phone: a.PhoneVerifiedAt != nil},
		SubmittedAt: a.SubmittedAt, DecidedAt: a.DecidedAt, DecisionReason: a.DecisionReason, StatusChangedAt: a.StatusChangedAt,
	}
	if a.Profile.Kind != "" {
		p := profileJSON(a.Profile)
		out.Profile = &p
	}
	return out
}

func (s *Server) handleOnboardingStatus(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	a, err := s.onboarding.Account(r.Context(), au)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toAccountResponse(a))
}

func (s *Server) handleSendPhoneCode(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if err := s.onboarding.SendPhoneCode(r.Context(), au); err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

func (s *Server) handleVerifyPhone(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	code, ok := decodeCode(w, r)
	if !ok {
		return
	}
	if err := s.onboarding.VerifyPhone(r.Context(), au, code); err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}

func (s *Server) handleRequestReview(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	if err := s.onboarding.RequestReview(r.Context(), au); err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"status": string(domain.AccountUnderReview)})
}
