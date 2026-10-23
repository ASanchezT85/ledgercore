// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// BackOfficePort is LedgerCore's review desk (roadmap 7.5); *app.BackOfficeService
// implements it. nil disables the endpoints.
type BackOfficePort interface {
	Queue(ctx context.Context, au app.Authenticated, status domain.AccountStatus, limit int) ([]app.AccountSummary, error)
	Detail(ctx context.Context, au app.Authenticated, tenantID uuid.UUID) (app.AccountSummary, []app.AccountEvent, error)
	Decide(ctx context.Context, au app.Authenticated, tenantID uuid.UUID, decision, reason string) (app.AccountSummary, error)
}

// WithBackOffice enables the review desk. It requires WithAuth: operators sign
// in like any console user.
func (s *Server) WithBackOffice(b BackOfficePort) *Server {
	s.backoffice = b
	return s
}

func (s *Server) registerBackOffice(mux *http.ServeMux) {
	// Session of a platform operator (cookie + CSRF on writes); any other role is 403.
	mux.Handle("GET /v1/backoffice/accounts", s.session(s.handleQueue))
	mux.Handle("GET /v1/backoffice/accounts/{id}", s.session(s.handleAccountDetail))
	mux.Handle("POST /v1/backoffice/accounts/{id}/decision", s.session(s.handleDecision))
	// Bootstrap: LedgerCore staff are invited with the admin token.
	mux.Handle("POST /v1/platform/operators", s.admin(s.handleInviteOperator))
}

type reviewAccountResponse struct {
	accountResponse
	Name       string     `json:"name"`
	Slug       string     `json:"slug"`
	OwnerEmail string     `json:"owner_email"`
	DecidedBy  string     `json:"decided_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	History    []eventDTO `json:"history,omitempty"`
}

type eventDTO struct {
	At     time.Time       `json:"occurred_at"`
	Action string          `json:"action"`
	Actor  string          `json:"actor"`
	Before json.RawMessage `json:"before"`
	After  json.RawMessage `json:"after"`
}

func toReviewAccount(s app.AccountSummary) reviewAccountResponse {
	return reviewAccountResponse{
		accountResponse: toAccountResponse(s.Account),
		Name:            s.TenantName, Slug: s.TenantSlug, OwnerEmail: s.OwnerEmail,
		DecidedBy: s.Account.DecidedBy, CreatedAt: s.Account.CreatedAt,
	}
}

func rawOrNull(s string) json.RawMessage {
	if s == "" {
		return json.RawMessage("null")
	}
	return json.RawMessage(s)
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "limit must be an integer")
			return
		}
		limit = n
	}
	list, err := s.backoffice.Queue(r.Context(), au, domain.AccountStatus(r.URL.Query().Get("status")), limit)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := make([]reviewAccountResponse, 0, len(list))
	for _, a := range list {
		out = append(out, toReviewAccount(a))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleAccountDetail(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	sum, events, err := s.backoffice.Detail(r.Context(), au, id)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := toReviewAccount(sum)
	out.History = make([]eventDTO, 0, len(events))
	for _, e := range events {
		out.History = append(out.History, eventDTO{At: e.At, Action: e.Action, Actor: e.Actor, Before: rawOrNull(e.Before), After: rawOrNull(e.After)})
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (s *Server) handleDecision(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var req struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	sum, err := s.backoffice.Decide(r.Context(), au, id, req.Decision, req.Reason)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toReviewAccount(sum))
}

func (s *Server) handleInviteOperator(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	u, err := s.auth.InvitePlatformOperator(r.Context(), req.Email)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toUserResponse(u))
}
