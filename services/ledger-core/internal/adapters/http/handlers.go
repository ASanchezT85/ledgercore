// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package httpapi is the HTTP adapter of the ledger engine: request parsing,
// wire views per the OpenAPI contract, and the router. Business rules live in
// internal/app and internal/domain.
package httpapi

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// idempotencyReplayHeader marks responses served from the idempotency store.
const idempotencyReplayHeader = "X-Idempotent-Replay"

type handler struct {
	svc *app.Service
}

// ---- helpers ------------------------------------------------------------------

func (h *handler) tenant(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	tenantID, ok := ident.TenantFromContext(r.Context())
	if !ok || tenantID == uuid.Nil {
		httpx.WriteError(w, r, http.StatusUnauthorized, httpx.CodeUnauthorized, "request has no tenant context")
		return uuid.Nil, false
	}
	return tenantID, true
}

func pathID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "path id must be a valid UUID")
		return uuid.Nil, false
	}
	return id, true
}

// parsePage reads the uniform ?limit=/?cursor= parameters. The returned
// app.Page asks the store for limit+1 rows so the handler can tell whether a
// next page exists without a second query; the second return value is the
// page size actually exposed to the client.
func parsePage(w http.ResponseWriter, r *http.Request) (app.Page, int, bool) {
	pr, ok := httpx.ParsePage(w, r)
	if !ok {
		return app.Page{}, 0, false
	}
	return app.Page{Cursor: pr.Cursor, Limit: pr.FetchLimit()}, pr.Limit, true
}

func optionalUUID(w http.ResponseWriter, r *http.Request, raw, name string) (*uuid.UUID, bool) {
	if raw == "" {
		return nil, true
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, name+" must be a valid UUID")
		return nil, false
	}
	return &id, true
}

// writeErr maps application/domain errors onto the API error contract.
// Unexpected errors are logged with detail but returned opaque, so internals
// (SQL, stack traces) never leak to clients.
func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, app.ErrNotFound):
		httpx.WriteError(w, r, http.StatusNotFound, httpx.CodeNotFound, "resource not found")
	case errors.Is(err, app.ErrIdempotencyConflict):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeIdempotencyConflict, "idempotency key reused with a different request payload")
	case errors.Is(err, app.ErrConflict):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeConflict, "a resource with those unique attributes already exists")
	case errors.Is(err, domain.ErrLossAllocationNotConfigured):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeLossAllocationNotSet, err.Error())
	case errors.Is(err, domain.ErrHoldExpired):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeHoldExpired, err.Error())
	case errors.Is(err, domain.ErrMovementStageInvalid):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeMovementStageInvalid, err.Error())
	case errors.Is(err, domain.ErrMovementClosed):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeMovementClosed, err.Error())
	case errors.Is(err, domain.ErrMovementRequired):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeMovementRequired, err.Error())
	case errors.Is(err, domain.ErrMovementTransitOverdrawn):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeMovementTransitOverdrawn, err.Error())
	case errors.Is(err, app.ErrInvalidState):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeConflict, trimSentinel(err.Error()))
	case errors.Is(err, domain.ErrAccountClosed), errors.Is(err, domain.ErrAccountNotEmpty),
		errors.Is(err, domain.ErrPeriodBackward), errors.Is(err, domain.ErrAdjustmentState),
		errors.Is(err, domain.ErrAlreadyApproved):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeConflict, err.Error())
	case errors.Is(err, app.ErrStepUpRequired):
		httpx.WriteError(w, r, http.StatusForbidden, httpx.CodeStepUpRequired, "this write needs a fresh second factor: step up with POST /v1/auth/2fa/step-up and retry with the token it returns")
	case errors.Is(err, domain.ErrPeriodPendingAdjustments):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodePeriodPendingAdjust, err.Error())
	case errors.Is(err, domain.ErrSelfApproval):
		httpx.WriteError(w, r, http.StatusForbidden, httpx.CodeSelfApproval, err.Error())
	case errors.Is(err, domain.ErrRequestHashMismatch):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeRequestHashMismatch, err.Error())
	case errors.Is(err, domain.ErrApprovalRequired):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeApprovalRequired, err.Error())
	case errors.Is(err, app.ErrInsufficientFunds):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeInsufficientFunds, trimSentinel(err.Error()))
	case errors.Is(err, domain.ErrOverdraft):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeInsufficientFunds, err.Error())
	case errors.Is(err, domain.ErrAccountInactive):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeAccountInactive, err.Error())
	case errors.Is(err, domain.ErrNotPostable):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeAccountNotPostable, err.Error())
	case errors.Is(err, domain.ErrParentHasActivity):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeParentHasActivity, err.Error())
	case errors.Is(err, domain.ErrQuoteExpired):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeFXQuoteExpired, err.Error())
	case errors.Is(err, domain.ErrRateMismatch):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeFXRateMismatch, err.Error())
	case errors.Is(err, domain.ErrFXQuoteRequired):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeFXQuoteRequired, err.Error())
	case errors.Is(err, domain.ErrTransferUnbalanced):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeTransferUnbalanced, err.Error())
	case errors.Is(err, domain.ErrPeriodClosed):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodePeriodClosed, err.Error())
	// Metadata errors never carry a metadata value (see domain/metadata.go).
	case errors.Is(err, domain.ErrMetadataNotScalar):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeMetadataNotScalar, err.Error())
	case errors.Is(err, domain.ErrMetadataTooLarge):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeMetadataTooLarge, err.Error())
	case errors.Is(err, domain.ErrMetadataPII):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeMetadataPII, err.Error())
	case errors.Is(err, domain.ErrMetadataKeyNotAllowed):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeMetadataKeyNotAllowed, err.Error())
	case errors.Is(err, domain.ErrUnbalanced), errors.Is(err, money.ErrOverflow):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, httpx.CodeUnbalancedTransaction, err.Error())
	case errors.Is(err, domain.ErrTooFewPostings),
		errors.Is(err, domain.ErrNonPositiveAmount),
		errors.Is(err, domain.ErrInvalidDirection),
		errors.Is(err, money.ErrInvalidAsset),
		errors.Is(err, domain.ErrPeriodNotContiguous),
		errors.Is(err, domain.ErrInvalidAdjustment),
		errors.Is(err, domain.ErrInvalidRate), errors.Is(err, domain.ErrInvalidQuote),
		errors.Is(err, domain.ErrInvalidGroup), errors.Is(err, domain.ErrMixedAssetEntry),
		errors.Is(err, domain.ErrInvalidRule), errors.Is(err, domain.ErrInvalidEvent),
		errors.Is(err, domain.ErrInvalidTransfer),
		errors.Is(err, app.ErrValidation), errors.Is(err, domain.ErrLiquidityNotAsset),
		errors.Is(err, domain.ErrInvalidLossAllocation), errors.Is(err, domain.ErrReturnParent):
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, trimSentinel(err.Error()))
	default:
		slog.Error("unhandled request error",
			"error", err,
			"method", r.Method,
			"path", r.URL.Path,
			"request_id", httpx.RequestIDFromContext(r.Context()),
		)
		httpx.WriteError(w, r, http.StatusInternalServerError, httpx.CodeInternal, "an internal error occurred")
	}
}

// trimSentinel drops the "app: ..." sentinel prefix from user-facing messages.
func trimSentinel(msg string) string {
	for _, prefix := range []string{"app: invalid state: ", "app: insufficient funds: ", "app: validation failed: "} {
		if strings.HasPrefix(msg, prefix) {
			return strings.TrimPrefix(msg, prefix)
		}
	}
	return msg
}

// ---- ledgers ------------------------------------------------------------------

type createLedgerRequest struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Metadata    metadataBody `json:"metadata"`
}

func (h *handler) createLedger(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createLedgerRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	md, err := req.Metadata.toMap()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	claims, _ := ident.ClaimsFromContext(r.Context())
	l, err := h.svc.CreateLedger(r.Context(), tenantID, app.CreateLedgerInput{
		Name:        req.Name,
		Description: req.Description,
		Environment: claims.Environment,
		Metadata:    md,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, newLedgerView(l))
}

func (h *handler) listLedgers(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	ledgers, err := h.svc.ListLedgers(r.Context(), tenantID, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	ledgers, next := httpx.Window(ledgers, limit, func(l domain.Ledger) httpx.Cursor {
		return httpx.Cursor{CreatedAt: l.CreatedAt, ID: l.ID}
	})
	resp := listResponse[ledgerView]{Data: make([]ledgerView, len(ledgers)), NextCursor: next}
	for i, l := range ledgers {
		resp.Data[i] = newLedgerView(l)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (h *handler) getLedger(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	l, err := h.svc.GetLedger(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newLedgerView(l))
}

// setMetadataPolicy replaces both allowlists: a list left out (or null)
// removes that allowlist.
func (h *handler) setMetadataPolicy(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req domain.MetadataPolicy
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	l, err := h.svc.SetMetadataPolicy(r.Context(), tenantID, id, req)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newLedgerView(l))
}

type setFXPolicyRequest struct {
	RequireFXQuote *bool `json:"require_fx_quote"`
}

// setFXPolicy turns the ledger's require_fx_quote on or off (ADR-018).
type setAdjustmentPolicyRequest struct {
	AutoApproveReconciliation *bool `json:"auto_approve_reconciliation"`
}

func (h *handler) setAdjustmentPolicy(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req setAdjustmentPolicyRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.AutoApproveReconciliation == nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "auto_approve_reconciliation is required")
		return
	}
	l, err := h.svc.SetAdjustmentPolicy(r.Context(), tenantID, id, *req.AutoApproveReconciliation)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newLedgerView(l))
}

func (h *handler) setFXPolicy(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req setFXPolicyRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.RequireFXQuote == nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "require_fx_quote is required")
		return
	}
	l, err := h.svc.SetFXPolicy(r.Context(), tenantID, id, *req.RequireFXQuote)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newLedgerView(l))
}

func (h *handler) coverage(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var asOf *time.Time
	t, ok := optionalTime(w, r, r.URL.Query().Get("as_of"), "as_of")
	if !ok {
		return
	}
	if !t.IsZero() {
		asOf = &t
	}
	rows, err := h.svc.Coverage(r.Context(), tenantID, id, asOf)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	v := newCoverageView(id, rows)
	if asOf != nil {
		utc := asOf.UTC()
		v.AsOf = &utc
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}

func (h *handler) fxPosition(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var quotes []uuid.UUID
	for _, v := range r.URL.Query()["quote_id"] {
		q, err := uuid.Parse(v)
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "quote_id must be a UUID")
			return
		}
		quotes = append(quotes, q)
	}
	rep, err := h.svc.FXPosition(r.Context(), tenantID, id, r.URL.Query().Get("reporting_asset"), quotes)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newFXPositionView(rep))
}

type createCoverageSnapshotRequest struct {
	AsOf time.Time `json:"as_of"`
}

// createCoverageSnapshot freezes the ledger's coverage report at as_of.
func (h *handler) createCoverageSnapshot(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req createCoverageSnapshotRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	snap, err := h.svc.CreateCoverageSnapshot(r.Context(), tenantID, id, req.AsOf)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeCoverageSnapshot(w, r, http.StatusCreated, snap)
}

func (h *handler) getCoverageSnapshot(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	snap, err := h.svc.GetCoverageSnapshot(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeCoverageSnapshot(w, r, http.StatusOK, snap)
}

func (h *handler) listCoverageSnapshots(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	snaps, err := h.svc.ListCoverageSnapshots(r.Context(), tenantID, id, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	snaps, next := httpx.Window(snaps, limit, func(s domain.CoverageSnapshot) httpx.Cursor {
		return httpx.Cursor{CreatedAt: s.TakenAt, ID: s.ID}
	})
	resp := listResponse[coverageSnapshotView]{Data: make([]coverageSnapshotView, 0, len(snaps)), NextCursor: next}
	for _, s := range snaps {
		v, err := newCoverageSnapshotView(s)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		resp.Data = append(resp.Data, v)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func writeCoverageSnapshot(w http.ResponseWriter, r *http.Request, status int, s domain.CoverageSnapshot) {
	v, err := newCoverageSnapshotView(s)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, status, v)
}

// ---- accounts -----------------------------------------------------------------

// liquidityIn lower-cases an optional liquidity; the service validates it.
func liquidityIn(s *string) *domain.Liquidity {
	if s == nil {
		return nil
	}
	l := domain.Liquidity(strings.ToLower(*s))
	return &l
}

// fundClassIn lower-cases an optional fund_class; the service validates it.
func fundClassIn(s *string) *domain.FundClass {
	if s == nil {
		return nil
	}
	fc := domain.FundClass(strings.ToLower(*s))
	return &fc
}

type createAccountRequest struct {
	LedgerID      uuid.UUID    `json:"ledger_id"`
	Name          string       `json:"name"`
	Type          string       `json:"type"`
	NormalBalance string       `json:"normal_balance"`
	AllowNegative *bool        `json:"allow_negative"`
	FundClass     *string      `json:"fund_class"`
	Liquidity     *string      `json:"liquidity"`
	Transit       bool         `json:"transit"`
	Suspense      bool         `json:"suspense"`
	Provider      *string      `json:"provider"`
	Metadata      metadataBody `json:"metadata"`
}

func (h *handler) createAccount(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createAccountRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	nb, valid := normalBalanceIn(req.NormalBalance)
	if !valid {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "normal_balance must be DEBIT or CREDIT")
		return
	}
	md, err := req.Metadata.toMap()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	a, err := h.svc.CreateAccount(r.Context(), tenantID, app.CreateAccountInput{
		LedgerID:      req.LedgerID,
		Name:          req.Name,
		Type:          domain.AccountType(strings.ToLower(req.Type)),
		NormalBalance: nb,
		AllowNegative: req.AllowNegative,
		FundClass:     fundClassIn(req.FundClass),
		Liquidity:     liquidityIn(req.Liquidity),
		Transit:       req.Transit,
		Suspense:      req.Suspense,
		Provider:      req.Provider,
		Metadata:      md,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, newAccountView(a))
}

func (h *handler) listAccounts(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	filter := app.AccountFilter{}
	ledgerID, ok := optionalUUID(w, r, r.URL.Query().Get("ledger_id"), "ledger_id")
	if !ok {
		return
	}
	filter.LedgerID = ledgerID
	if raw := r.URL.Query().Get("type"); raw != "" {
		t := domain.AccountType(strings.ToLower(raw))
		if !t.Valid() {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "type must be one of asset|liability|equity|revenue|expense")
			return
		}
		filter.Type = &t
	}
	accounts, err := h.svc.ListAccounts(r.Context(), tenantID, filter, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	accounts, next := httpx.Window(accounts, limit, func(a domain.Account) httpx.Cursor {
		return httpx.Cursor{CreatedAt: a.CreatedAt, ID: a.ID}
	})
	resp := listResponse[accountView]{Data: make([]accountView, len(accounts)), NextCursor: next}
	for i, a := range accounts {
		resp.Data[i] = newAccountView(a)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (h *handler) getAccount(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a, err := h.svc.GetAccount(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAccountView(a))
}

type updateAccountRequest struct {
	Status        *string `json:"status"`
	AllowNegative *bool   `json:"allow_negative"`
	FundClass     *string `json:"fund_class"`
	Liquidity     *string `json:"liquidity"`
	Suspense      *bool   `json:"suspense"`
}

func (h *handler) updateAccount(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req updateAccountRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.Status != nil {
		status := strings.ToLower(*req.Status)
		req.Status = &status
	}
	a, err := h.svc.UpdateAccount(r.Context(), tenantID, id, app.UpdateAccountInput{
		Status:        req.Status,
		AllowNegative: req.AllowNegative,
		FundClass:     fundClassIn(req.FundClass),
		Liquidity:     liquidityIn(req.Liquidity),
		Suspense:      req.Suspense,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAccountView(a))
}

type freezeRequest struct {
	Mode    string `json:"mode"`
	Reason  string `json:"reason"`
	CaseRef string `json:"case_ref"`
}

// changeFreeze serves POST /v1/accounts/{id}/freeze and /unfreeze: the whole
// subtree of the account changes in one transaction (6.17).
func (h *handler) changeFreeze(do func(*app.Service, context.Context, uuid.UUID, uuid.UUID, app.FreezeInput) ([]domain.Account, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID, ok := h.tenant(w, r)
		if !ok {
			return
		}
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var req freezeRequest
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
			return
		}
		accounts, err := do(h.svc, r.Context(), tenantID, id, app.FreezeInput{
			Mode: strings.ToLower(req.Mode), Reason: req.Reason, CaseRef: req.CaseRef,
		})
		if err != nil {
			writeErr(w, r, err)
			return
		}
		data := make([]accountView, len(accounts))
		for i, a := range accounts {
			data[i] = newAccountView(a)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": data})
	})
}

// changeProviderFreeze serves POST /v1/ledgers/{id}/providers/{provider}/freeze
// and /unfreeze: every account of the provider changes in one transaction (6.26).
func (h *handler) changeProviderFreeze(do func(*app.Service, context.Context, uuid.UUID, uuid.UUID, string, app.FreezeInput) ([]domain.Account, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID, ok := h.tenant(w, r)
		if !ok {
			return
		}
		ledgerID, ok := pathID(w, r)
		if !ok {
			return
		}
		var req freezeRequest
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
			return
		}
		accounts, err := do(h.svc, r.Context(), tenantID, ledgerID, r.PathValue("provider"), app.FreezeInput{
			Mode: strings.ToLower(req.Mode), Reason: req.Reason, CaseRef: req.CaseRef,
		})
		if err != nil {
			writeErr(w, r, err)
			return
		}
		data := make([]accountView, len(accounts))
		for i, a := range accounts {
			data[i] = newAccountView(a)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": data})
	})
}

func (h *handler) getBalances(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	account, balances, err := h.svc.GetBalances(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	data := make([]balanceView, len(balances))
	for i, b := range balances {
		data[i] = newBalanceView(b, account.NormalBalance)
	}
	// aggregate: the rows sum the account's whole subtree (it has children).
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": data, "aggregate": !account.Postable})
}

func (h *handler) listEntries(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	meta, ok := metadataMatch(w, r)
	if !ok {
		return
	}
	entries, err := h.svc.ListEntries(r.Context(), tenantID, id, r.URL.Query().Get("asset"), meta, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	entries, next := httpx.Window(entries, limit, func(e domain.Entry) httpx.Cursor {
		return httpx.Cursor{CreatedAt: e.CreatedAt, ID: e.ID}
	})
	resp := listResponse[entryView]{Data: make([]entryView, len(entries)), NextCursor: next}
	for i, e := range entries {
		resp.Data[i] = newEntryView(e)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// ---- transactions ----------------------------------------------------------------

type postingRequest struct {
	AccountID uuid.UUID `json:"account_id"`
	Direction string    `json:"direction"`
	Amount    moneyBody `json:"amount"`
}

type createTransactionRequest struct {
	LedgerID       uuid.UUID        `json:"ledger_id"`
	IdempotencyKey string           `json:"idempotency_key"`
	Reference      string           `json:"reference"`
	Description    string           `json:"description"`
	Status         string           `json:"status"`
	EffectiveAt    *time.Time       `json:"effective_at"`
	Metadata       metadataBody     `json:"metadata"`
	Postings       []postingRequest `json:"postings"`
	HoldID         *uuid.UUID       `json:"hold_id"`
	// Movement tags the transaction with a staged movement and the stage it is
	// written in (ADR-019).
	Movement *domain.MovementRef `json:"movement"`
	// AdjustsPeriodID makes the transaction an adjustment of that closed
	// accounting period.
	AdjustsPeriodID *uuid.UUID `json:"adjusts_period_id"`
	// FrozenOverride records the transaction on frozen accounts; it needs the
	// ledger:frozen_override scope and a reason.
	FrozenOverride *frozenOverrideBody `json:"frozen_override"`
}

// frozenOverrideBody is the explicit, audited way past a frozen account.
type frozenOverrideBody struct {
	Reason string `json:"reason"`
}

// frozenOverride returns the reason of an optional frozen_override, or writes
// 403 when the token lacks ledger:frozen_override. A missing reason is left to
// the service (400).
func frozenOverride(w http.ResponseWriter, r *http.Request, body *frozenOverrideBody) (*string, bool) {
	if body == nil {
		return nil, true
	}
	if claims, ok := ident.ClaimsFromContext(r.Context()); !ok || !claims.HasScope(ident.ScopeLedgerFrozenOverride) {
		httpx.WriteError(w, r, http.StatusForbidden, httpx.CodeForbidden, "token is missing the required scope "+ident.ScopeLedgerFrozenOverride)
		return nil, false
	}
	return &body.Reason, true
}

func (h *handler) createTransaction(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createTransactionRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.IdempotencyKey == "" {
		// The Idempotency-Key header is an accepted alternative to the body field.
		req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	override, ok := frozenOverride(w, r, req.FrozenOverride)
	if !ok {
		return
	}
	md, err := req.Metadata.toMap()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	in := app.CreateTransactionInput{
		FrozenOverride:  override,
		LedgerID:        req.LedgerID,
		IdempotencyKey:  req.IdempotencyKey,
		Reference:       req.Reference,
		Description:     req.Description,
		Status:          domain.TransactionStatus(req.Status),
		EffectiveAt:     req.EffectiveAt,
		Metadata:        md,
		Postings:        make([]app.PostingInput, len(req.Postings)),
		HoldID:          req.HoldID,
		Movement:        req.Movement,
		AdjustsPeriodID: req.AdjustsPeriodID,
	}
	for i, p := range req.Postings {
		amount, err := p.Amount.toAmount()
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed,
				"postings["+strconv.Itoa(i)+"].amount.amount must be a string-encoded integer")
			return
		}
		in.Postings[i] = app.PostingInput{
			AccountID: p.AccountID,
			Direction: domain.Direction(strings.ToUpper(p.Direction)),
			Amount:    amount,
		}
	}
	t, replayed, err := h.svc.CreateTransaction(r.Context(), tenantID, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newTransactionView(t))
}

// metadataMatch reads the metadata_key/metadata_value filter. The pair travels
// in the query string, so it goes through the write-side metadata rules.
func metadataMatch(w http.ResponseWriter, r *http.Request) (*app.MetadataMatch, bool) {
	q := r.URL.Query()
	m, err := app.NewMetadataMatch(q.Get("metadata_key"), q.Get("metadata_value"))
	if err != nil {
		writeErr(w, r, err)
		return nil, false
	}
	return m, true
}

func (h *handler) listTransactions(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	filter := app.TransactionFilter{}
	ledgerID, ok := optionalUUID(w, r, r.URL.Query().Get("ledger_id"), "ledger_id")
	if !ok {
		return
	}
	filter.LedgerID = ledgerID
	if raw := r.URL.Query().Get("status"); raw != "" {
		s := domain.TransactionStatus(strings.ToLower(raw))
		if s != domain.TransactionDraft && s != domain.TransactionPosted && s != domain.TransactionReversed && s != domain.TransactionDiscarded {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "status must be draft, posted, reversed or discarded")
			return
		}
		filter.Status = &s
	}
	accountID, ok := optionalUUID(w, r, r.URL.Query().Get("account_id"), "account_id")
	if !ok {
		return
	}
	filter.AccountID = accountID
	if filter.Metadata, ok = metadataMatch(w, r); !ok {
		return
	}
	txs, err := h.svc.ListTransactions(r.Context(), tenantID, filter, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	txs, next := httpx.Window(txs, limit, func(t domain.Transaction) httpx.Cursor {
		return httpx.Cursor{CreatedAt: t.CreatedAt, ID: t.ID}
	})
	resp := listResponse[transactionView]{Data: make([]transactionView, len(txs)), NextCursor: next}
	for i, t := range txs {
		resp.Data[i] = newTransactionView(t)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (h *handler) getTransaction(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	t, err := h.svc.GetTransaction(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newTransactionView(t))
}

func (h *handler) postTransaction(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	t, err := h.svc.PostTransaction(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newTransactionView(t))
}

func (h *handler) discardTransaction(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	t, err := h.svc.DiscardTransaction(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newTransactionView(t))
}

type reverseTransactionRequest struct {
	IdempotencyKey string              `json:"idempotency_key"`
	Reason         string              `json:"reason"`
	FrozenOverride *frozenOverrideBody `json:"frozen_override"`
	Metadata       metadataBody        `json:"metadata"`
	Movement       *domain.MovementRef `json:"movement"`
	// Amount and AccountOverrides narrow the reversal (6.12).
	Amount           *moneyBody              `json:"amount"`
	AccountOverrides map[uuid.UUID]uuid.UUID `json:"account_overrides"`
}

func (h *handler) reverseTransaction(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req reverseTransactionRequest
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
			return
		}
	}
	if req.IdempotencyKey == "" {
		// The Idempotency-Key header is an accepted alternative to the body field.
		req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	override, ok := frozenOverride(w, r, req.FrozenOverride)
	if !ok {
		return
	}
	md, err := req.Metadata.toMap()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	scope := domain.ReversalScope{AccountOverrides: req.AccountOverrides}
	if req.Amount != nil {
		amount, err := req.Amount.toAmount()
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "amount.amount must be a string-encoded integer")
			return
		}
		scope.Amount = &amount
	}
	t, replayed, err := h.svc.ReverseTransaction(r.Context(), tenantID, id, app.ReverseTransactionInput{
		IdempotencyKey: req.IdempotencyKey,
		Reason:         req.Reason,
		FrozenOverride: override,
		Metadata:       md,
		Movement:       req.Movement,
		Scope:          scope,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newTransactionView(t))
}

// ---- holds --------------------------------------------------------------------

type createHoldRequest struct {
	LedgerID       *uuid.UUID   `json:"ledger_id"`
	AccountID      uuid.UUID    `json:"account_id"`
	IdempotencyKey string       `json:"idempotency_key"`
	Amount         moneyBody    `json:"amount"`
	ExpiresAt      *time.Time   `json:"expires_at"`
	Metadata       metadataBody `json:"metadata"`
	// Movement tags the hold with a staged movement and the stage it is created
	// in (ADR-019).
	Movement *domain.MovementRef `json:"movement"`
}

func (h *handler) createHold(w http.ResponseWriter, r *http.Request) {
	h.holdOn(w, r, nil)
}

// createProviderHold serves POST /v1/ledgers/{id}/providers/{provider}/holds:
// the same hold, on the provider's custody account (6.4).
func (h *handler) createProviderHold(w http.ResponseWriter, r *http.Request) {
	ledgerID, ok := pathID(w, r)
	if !ok {
		return
	}
	provider := r.PathValue("provider")
	h.holdOn(w, r, func(ctx context.Context, tenantID uuid.UUID, in app.CreateHoldInput) (domain.Hold, bool, error) {
		return h.svc.CreateProviderHold(ctx, tenantID, ledgerID, provider, in)
	})
}

// holdOn decodes a hold request and creates it with create, or with CreateHold
// when create is nil. The provider route has no account_id or ledger_id.
func (h *handler) holdOn(w http.ResponseWriter, r *http.Request, create func(context.Context, uuid.UUID, app.CreateHoldInput) (domain.Hold, bool, error)) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createHoldRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if create != nil && (req.AccountID != uuid.Nil || req.LedgerID != nil) {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "account_id and ledger_id are set by the route; leave them out")
		return
	}
	if create == nil {
		create = h.svc.CreateHold
	}
	amount, err := req.Amount.toAmount()
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "amount.amount must be a string-encoded integer")
		return
	}
	md, err := req.Metadata.toMap()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	in := app.CreateHoldInput{
		AccountID:      req.AccountID,
		IdempotencyKey: req.IdempotencyKey,
		Amount:         amount,
		ExpiresAt:      req.ExpiresAt,
		Metadata:       md,
		Movement:       req.Movement,
	}
	if req.LedgerID != nil {
		in.LedgerID = *req.LedgerID
	}
	hold, replayed, err := create(r.Context(), tenantID, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newHoldView(hold))
}

func (h *handler) getHold(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	hold, err := h.svc.GetHold(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newHoldView(hold))
}

type captureHoldRequest struct {
	Amount        *moneyBody `json:"amount"`
	TransactionID *uuid.UUID `json:"transaction_id"`
	// Movement is the movement the hold belongs to and the stage of the capture.
	Movement *domain.MovementRef `json:"movement"`
}

func (h *handler) captureHold(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req captureHoldRequest
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
			return
		}
	}
	in := app.CaptureHoldInput{TransactionID: req.TransactionID, Movement: req.Movement}
	if req.Amount != nil {
		amount, err := req.Amount.toAmount()
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "amount.amount must be a string-encoded integer")
			return
		}
		in.Amount = &amount
	}
	hold, err := h.svc.CaptureHold(r.Context(), tenantID, id, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newHoldView(hold))
}

type releaseHoldRequest struct {
	// Movement is the movement the hold belongs to and the stage of the release.
	Movement *domain.MovementRef `json:"movement"`
}

func (h *handler) releaseHold(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req releaseHoldRequest
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
			return
		}
	}
	hold, err := h.svc.ReleaseHold(r.Context(), tenantID, id, req.Movement)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newHoldView(hold))
}

type extendHoldRequest struct {
	ExpiresAt *time.Time `json:"expires_at"`
}

// extendHold serves POST /v1/holds/{id}/extend (6.10).
func (h *handler) extendHold(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req extendHoldRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.ExpiresAt == nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "expires_at is required")
		return
	}
	hold, replayed, err := h.svc.ExtendHold(r.Context(), tenantID, id, *req.ExpiresAt)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
	}
	httpx.WriteJSON(w, http.StatusOK, newHoldView(hold))
}

// ---- reports ---------------------------------------------------------------------

// optionalTime parses an RFC 3339 query parameter, zero when absent.
func optionalTime(w http.ResponseWriter, r *http.Request, raw, name string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, true
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, name+" must be an RFC 3339 date-time")
		return time.Time{}, false
	}
	return t, true
}

func (h *handler) trialBalance(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	ledgerID, err := uuid.Parse(r.URL.Query().Get("ledger_id"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "ledger_id query parameter is required and must be a UUID")
		return
	}
	var from, asOf *time.Time
	for _, p := range []struct {
		name string
		dst  **time.Time
	}{{"from", &from}, {"as_of", &asOf}} {
		t, ok := optionalTime(w, r, r.URL.Query().Get(p.name), p.name)
		if !ok {
			return
		}
		if !t.IsZero() {
			*p.dst = &t
		}
	}
	tb, err := h.svc.TrialBalance(r.Context(), tenantID, ledgerID, from, asOf)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newTrialBalanceView(tb))
}

func (h *handler) consolidatedTrialBalance(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var ids []uuid.UUID
	for _, v := range r.URL.Query()["ledger_id"] {
		id, err := uuid.Parse(v)
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "ledger_id must be a UUID")
			return
		}
		ids = append(ids, id)
	}
	var from, asOf *time.Time
	for _, p := range []struct {
		name string
		dst  **time.Time
	}{{"from", &from}, {"as_of", &asOf}} {
		t, ok := optionalTime(w, r, r.URL.Query().Get(p.name), p.name)
		if !ok {
			return
		}
		if !t.IsZero() {
			*p.dst = &t
		}
	}
	tb, err := h.svc.ConsolidatedTrialBalance(r.Context(), tenantID, ids, from, asOf)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newConsolidatedTrialBalanceView(tb))
}

func (h *handler) statement(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	accountID, err := uuid.Parse(r.URL.Query().Get("account_id"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "account_id query parameter is required and must be a UUID")
		return
	}
	from, ok := optionalTime(w, r, r.URL.Query().Get("from"), "from")
	if !ok {
		return
	}
	to, ok := optionalTime(w, r, r.URL.Query().Get("to"), "to")
	if !ok {
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	meta, ok := metadataMatch(w, r)
	if !ok {
		return
	}
	st, err := h.svc.Statement(r.Context(), tenantID, accountID, from, to, meta, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newStatementView(st, limit))
}

func (h *handler) providerPositions(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var ledgerID uuid.UUID
	if v := r.URL.Query().Get("ledger_id"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "ledger_id must be a UUID")
			return
		}
		ledgerID = id
	}
	positions, err := h.svc.ProviderPositions(r.Context(), tenantID, ledgerID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newProviderPositionsView(positions))
}

// ---- accounting periods ----------------------------------------------------------

type createPeriodRequest struct {
	LedgerID uuid.UUID `json:"ledger_id"`
	Name     string    `json:"name"`
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
}

func (h *handler) createPeriod(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createPeriodRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	p, err := h.svc.CreatePeriod(r.Context(), tenantID, app.CreatePeriodInput{
		LedgerID: req.LedgerID,
		Name:     req.Name,
		StartsAt: req.StartsAt,
		EndsAt:   req.EndsAt,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, newPeriodView(p))
}

func (h *handler) listPeriods(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	ledgerID, err := uuid.Parse(r.URL.Query().Get("ledger_id"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "ledger_id query parameter is required and must be a UUID")
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	periods, err := h.svc.ListPeriods(r.Context(), tenantID, ledgerID, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	periods, next := httpx.Window(periods, limit, func(p domain.AccountingPeriod) httpx.Cursor {
		return httpx.Cursor{CreatedAt: p.CreatedAt, ID: p.ID}
	})
	resp := listResponse[periodView]{Data: make([]periodView, len(periods)), NextCursor: next}
	for i, p := range periods {
		resp.Data[i] = newPeriodView(p)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

type transitionPeriodRequest struct {
	Status string `json:"status"`
	// Force lets a hard close strand pending adjustment requests dated in the
	// period; it needs a Reason, recorded in the audit row (6.19).
	Force  bool   `json:"force"`
	Reason string `json:"reason"`
}

func (h *handler) transitionPeriod(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req transitionPeriodRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	p, cl, err := h.svc.TransitionPeriod(r.Context(), tenantID, id, domain.PeriodTransition{
		To: domain.PeriodStatus(strings.ToLower(req.Status)), Force: req.Force, Reason: req.Reason,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	v := newPeriodView(p)
	if cl != nil {
		c := newChecklistView(*cl)
		v.Checklist = &c
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}

func (h *handler) periodChecklist(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	cl, err := h.svc.PeriodChecklist(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newChecklistView(cl))
}

// ---- adjustment requests (maker-checker) --------------------------------------------

type createAdjustmentRequestRequest struct {
	LedgerID        uuid.UUID        `json:"ledger_id"`
	IdempotencyKey  string           `json:"idempotency_key"`
	Reference       string           `json:"reference"`
	Description     string           `json:"description"`
	EffectiveAt     *time.Time       `json:"effective_at"`
	AdjustsPeriodID *uuid.UUID       `json:"adjusts_period_id"`
	Metadata        metadataBody     `json:"metadata"`
	Postings        []postingRequest `json:"postings"`
	// Origin is the reconciliation source line the request books (6.20);
	// only a key with ledger:reconciliation_source may send it.
	Origin *originBody `json:"origin"`
}

type originBody struct {
	SourceID    uuid.UUID `json:"source_id"`
	ExternalRef string    `json:"external_ref"`
}

func (h *handler) createAdjustmentRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createAdjustmentRequestRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	var origin *domain.AdjustmentOrigin
	if req.Origin != nil {
		if claims, ok := ident.ClaimsFromContext(r.Context()); !ok || !claims.HasScope(ident.ScopeLedgerReconSource) {
			httpx.WriteError(w, r, http.StatusForbidden, httpx.CodeForbidden, "token is missing the required scope "+ident.ScopeLedgerReconSource)
			return
		}
		origin = &domain.AdjustmentOrigin{SourceID: req.Origin.SourceID, ExternalRef: req.Origin.ExternalRef}
	}
	md, err := req.Metadata.toMap()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	in := app.CreateAdjustmentRequestInput{
		Origin:          origin,
		LedgerID:        req.LedgerID,
		IdempotencyKey:  req.IdempotencyKey,
		Reference:       req.Reference,
		Description:     req.Description,
		EffectiveAt:     req.EffectiveAt,
		AdjustsPeriodID: req.AdjustsPeriodID,
		Metadata:        md,
		Postings:        make([]app.PostingInput, len(req.Postings)),
	}
	for i, p := range req.Postings {
		amount, err := p.Amount.toAmount()
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed,
				"postings["+strconv.Itoa(i)+"].amount.amount must be a string-encoded integer")
			return
		}
		in.Postings[i] = app.PostingInput{
			AccountID: p.AccountID,
			Direction: domain.Direction(strings.ToUpper(p.Direction)),
			Amount:    amount,
		}
	}
	ar, replayed, err := h.svc.CreateAdjustmentRequest(r.Context(), tenantID, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newAdjustmentRequestView(ar))
}

func (h *handler) getAdjustmentRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	ar, err := h.svc.GetAdjustmentRequest(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdjustmentRequestView(ar))
}

func (h *handler) listAdjustmentRequests(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	ledgerID, err := uuid.Parse(r.URL.Query().Get("ledger_id"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "ledger_id query parameter is required and must be a UUID")
		return
	}
	var status *domain.AdjustmentStatus
	if raw := r.URL.Query().Get("status"); raw != "" {
		s := domain.AdjustmentStatus(strings.ToLower(raw))
		status = &s
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	rs, err := h.svc.ListAdjustmentRequests(r.Context(), tenantID, ledgerID, status, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	rs, next := httpx.Window(rs, limit, func(a domain.AdjustmentRequest) httpx.Cursor {
		return httpx.Cursor{CreatedAt: a.CreatedAt, ID: a.ID}
	})
	resp := listResponse[adjustmentRequestView]{Data: make([]adjustmentRequestView, len(rs)), NextCursor: next}
	for i, a := range rs {
		resp.Data[i] = newAdjustmentRequestView(a)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

type approveAdjustmentRequestRequest struct {
	RequestHash string `json:"request_hash"`
}

func (h *handler) approveAdjustmentRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req approveAdjustmentRequestRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	hash, err := hex.DecodeString(req.RequestHash)
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "request_hash must be hex-encoded")
		return
	}
	ar, err := h.svc.ApproveAdjustmentRequest(r.Context(), tenantID, id, hash)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdjustmentRequestView(ar))
}

// closeAdjustmentRequest serves reject and cancel, which differ only in the
// service call.
func (h *handler) closeAdjustmentRequest(close func(*app.Service, context.Context, uuid.UUID, uuid.UUID) (domain.AdjustmentRequest, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenantID, ok := h.tenant(w, r)
		if !ok {
			return
		}
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		ar, err := close(h.svc, r.Context(), tenantID, id)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, newAdjustmentRequestView(ar))
	}
}

func (h *handler) executeAdjustmentRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	t, replayed, err := h.svc.ExecuteAdjustmentRequest(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newTransactionView(t))
}

// ---- fx quotes and posting groups (ADR-013) ----------------------------------------

type createFXQuoteRequest struct {
	BaseAsset  string     `json:"base_asset"`
	QuoteAsset string     `json:"quote_asset"`
	Rate       string     `json:"rate"`
	Source     string     `json:"source"`
	QuotedAt   *time.Time `json:"quoted_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
}

func (h *handler) createFXQuote(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createFXQuoteRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	q, err := h.svc.CreateFXQuote(r.Context(), tenantID, app.CreateFXQuoteInput{
		BaseAsset: req.BaseAsset, QuoteAsset: req.QuoteAsset, Rate: req.Rate, Source: req.Source,
		QuotedAt: req.QuotedAt, ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, newFXQuoteView(q))
}

func (h *handler) getFXQuote(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	q, err := h.svc.GetFXQuote(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newFXQuoteView(q))
}

type groupTransactionRequest struct {
	Reference   string           `json:"reference"`
	Description string           `json:"description"`
	Metadata    metadataBody     `json:"metadata"`
	Postings    []postingRequest `json:"postings"`
}

type createPostingGroupRequest struct {
	LedgerID       uuid.UUID       `json:"ledger_id"`
	IdempotencyKey string          `json:"idempotency_key"`
	Reference      string          `json:"reference"`
	Description    string          `json:"description"`
	EffectiveAt    *time.Time      `json:"effective_at"`
	FX             *domain.GroupFX `json:"fx"`
	// Movement tags every member with the movement and stage (ADR-019).
	Movement     *domain.MovementRef       `json:"movement"`
	Transactions []groupTransactionRequest `json:"transactions"`
}

// MaxGroupBodyBytes is the body limit of the posting group routes: a payroll
// of domain.MaxGroupMembers members at about 400 bytes each (6.32).
const MaxGroupBodyBytes = 4 << 20

// decodeGroupInput reads a posting group body into the service input; it has
// written the error response when ok is false.
func decodeGroupInput(w http.ResponseWriter, r *http.Request) (in app.CreatePostingGroupInput, ok bool) {
	var req createPostingGroupRequest
	if err := httpx.DecodeJSONLimit(w, r, &req, MaxGroupBodyBytes); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return in, false
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	in = app.CreatePostingGroupInput{
		LedgerID: req.LedgerID, IdempotencyKey: req.IdempotencyKey, Reference: req.Reference,
		Description: req.Description, EffectiveAt: req.EffectiveAt, FX: req.FX, Movement: req.Movement,
		Transactions: make([]app.GroupTransactionInput, len(req.Transactions)),
	}
	for i, m := range req.Transactions {
		md, err := m.Metadata.toMap()
		if err != nil {
			writeErr(w, r, err)
			return in, false
		}
		in.Transactions[i] = app.GroupTransactionInput{
			Reference: m.Reference, Description: m.Description, Metadata: md,
			Postings: make([]app.PostingInput, len(m.Postings)),
		}
		for j, p := range m.Postings {
			amount, err := p.Amount.toAmount()
			if err != nil {
				httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed,
					"transactions["+strconv.Itoa(i)+"].postings["+strconv.Itoa(j)+"].amount.amount must be a string-encoded integer")
				return in, false
			}
			in.Transactions[i].Postings[j] = app.PostingInput{
				AccountID: p.AccountID,
				Direction: domain.Direction(strings.ToUpper(p.Direction)),
				Amount:    amount,
			}
		}
	}
	return in, true
}

func (h *handler) createPostingGroup(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	in, ok := decodeGroupInput(w, r)
	if !ok {
		return
	}
	g, replayed, err := h.svc.CreatePostingGroup(r.Context(), tenantID, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newPostingGroupView(g))
}

// ---- posting group requests (6.32) ---------------------------------------------------

func (h *handler) createPostingGroupRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	in, ok := decodeGroupInput(w, r)
	if !ok {
		return
	}
	gr, replayed, err := h.svc.CreatePostingGroupRequest(r.Context(), tenantID, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newPostingGroupRequestView(gr))
}

func (h *handler) getPostingGroupRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	gr, err := h.svc.GetPostingGroupRequest(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPostingGroupRequestView(gr))
}

func (h *handler) approvePostingGroupRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req approveAdjustmentRequestRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	hash, err := hex.DecodeString(req.RequestHash)
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "request_hash must be hex-encoded")
		return
	}
	gr, err := h.svc.ApprovePostingGroupRequest(r.Context(), tenantID, id, hash)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPostingGroupRequestView(gr))
}

// closePostingGroupRequest serves reject and cancel.
func (h *handler) closePostingGroupRequest(close func(*app.Service, context.Context, uuid.UUID, uuid.UUID) (domain.PostingGroupRequest, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenantID, ok := h.tenant(w, r)
		if !ok {
			return
		}
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		gr, err := close(h.svc, r.Context(), tenantID, id)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, newPostingGroupRequestView(gr))
	}
}

func (h *handler) executePostingGroupRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	g, replayed, err := h.svc.ExecutePostingGroupRequest(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newPostingGroupView(g))
}

func (h *handler) getPostingGroup(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	g, err := h.svc.GetPostingGroup(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPostingGroupView(g))
}

// ---- posting rules and canonical events (ADR-014) -----------------------------------

type createPostingRuleRequest struct {
	LedgerID    uuid.UUID           `json:"ledger_id"`
	EventType   string              `json:"event_type"`
	Description string              `json:"description"`
	Computed    []domain.RuleAmount `json:"computed"`
	Lines       []domain.RuleLine   `json:"lines"`
	FX          *domain.RuleFX      `json:"fx"`
}

func (h *handler) createPostingRule(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createPostingRuleRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	for i := range req.Lines {
		req.Lines[i].Direction = domain.Direction(strings.ToUpper(string(req.Lines[i].Direction)))
	}
	rule, err := h.svc.CreatePostingRule(r.Context(), tenantID, app.CreatePostingRuleInput{
		LedgerID: req.LedgerID, EventType: req.EventType, Description: req.Description, Computed: req.Computed,
		Lines: req.Lines, FX: req.FX,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, newPostingRuleView(rule))
}

func (h *handler) listPostingRules(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	ledgerID, err := uuid.Parse(r.URL.Query().Get("ledger_id"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "ledger_id query parameter is required and must be a UUID")
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	rules, err := h.svc.ListPostingRules(r.Context(), tenantID, ledgerID, r.URL.Query().Get("event_type"), page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	rules, next := httpx.Window(rules, limit, func(p domain.PostingRule) httpx.Cursor {
		return httpx.Cursor{CreatedAt: p.CreatedAt, ID: p.ID}
	})
	resp := listResponse[postingRuleView]{Data: make([]postingRuleView, len(rules)), NextCursor: next}
	for i, p := range rules {
		resp.Data[i] = newPostingRuleView(p)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (h *handler) getPostingRule(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	rule, err := h.svc.GetPostingRule(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPostingRuleView(rule))
}

type createPostingEventRequest struct {
	LedgerID       uuid.UUID                  `json:"ledger_id"`
	EventType      string                     `json:"event_type"`
	IdempotencyKey string                     `json:"idempotency_key"`
	RuleVersion    int                        `json:"rule_version"`
	Reference      string                     `json:"reference"`
	Description    string                     `json:"description"`
	EffectiveAt    *time.Time                 `json:"effective_at"`
	Metadata       metadataBody               `json:"metadata"`
	Asset          string                     `json:"asset"`
	Amounts        map[string]string          `json:"amounts"`
	Accounts       map[string]uuid.UUID       `json:"accounts"`
	Lists          map[string][]eventItemBody `json:"lists"`
	FXQuoteID      *uuid.UUID                 `json:"fx_quote_id"`
	HoldID         *uuid.UUID                 `json:"hold_id"`
	// Movement books the event under a staged movement (ADR-019).
	Movement *domain.MovementRef `json:"movement"`
}

// eventItemBody is one item of an event's list (ADR-027).
type eventItemBody struct {
	Amounts  map[string]string    `json:"amounts"`
	Accounts map[string]uuid.UUID `json:"accounts"`
}

// parseEventAmounts reads string-encoded integer amounts; at names the field
// in the error.
func parseEventAmounts(w http.ResponseWriter, r *http.Request, at string, raw map[string]string) (map[string]int64, bool) {
	amounts := make(map[string]int64, len(raw))
	for name, v := range raw {
		units, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed,
				at+"."+name+" must be a string-encoded integer")
			return nil, false
		}
		amounts[name] = units
	}
	return amounts, true
}

func (h *handler) createPostingEvent(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createPostingEventRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	md, err := req.Metadata.toMap()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	amounts, ok := parseEventAmounts(w, r, "amounts", req.Amounts)
	if !ok {
		return
	}
	var lists map[string][]domain.EventItem
	for name, items := range req.Lists {
		if lists == nil {
			lists = map[string][]domain.EventItem{}
		}
		lists[name] = make([]domain.EventItem, len(items))
		for i, it := range items {
			if lists[name][i].Amounts, ok = parseEventAmounts(w, r, fmt.Sprintf("lists.%s[%d].amounts", name, i), it.Amounts); !ok {
				return
			}
			lists[name][i].Accounts = it.Accounts
		}
	}
	ev, t, replayed, err := h.svc.CreatePostingEvent(r.Context(), tenantID, app.CreatePostingEventInput{
		LedgerID: req.LedgerID, EventType: req.EventType, IdempotencyKey: req.IdempotencyKey,
		RuleVersion: req.RuleVersion, Reference: req.Reference, Description: req.Description,
		EffectiveAt: req.EffectiveAt, Metadata: md, HoldID: req.HoldID, Movement: req.Movement,
		Params: domain.EventParams{Asset: req.Asset, Amounts: amounts, Accounts: req.Accounts, Lists: lists, FXQuoteID: req.FXQuoteID},
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newPostingEventView(ev, t))
}

func (h *handler) getPostingEvent(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	ev, t, err := h.svc.GetPostingEvent(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPostingEventView(ev, t))
}

// ---- transfers between ledgers (ADR-015) ---------------------------------------------

type transferSideRequest struct {
	LedgerID     uuid.UUID        `json:"ledger_id"`
	DueAccountID uuid.UUID        `json:"due_account_id"`
	Reference    string           `json:"reference"`
	Description  string           `json:"description"`
	Metadata     metadataBody     `json:"metadata"`
	Postings     []postingRequest `json:"postings"`
}

type createLedgerTransferRequest struct {
	IdempotencyKey string              `json:"idempotency_key"`
	Reference      string              `json:"reference"`
	Description    string              `json:"description"`
	EffectiveAt    *time.Time          `json:"effective_at"`
	Source         transferSideRequest `json:"source"`
	Target         transferSideRequest `json:"target"`
	FX             *domain.GroupFX     `json:"fx"`
}

func (s transferSideRequest) toInput(name string) (app.TransferSideInput, error) {
	md, err := s.Metadata.toMap()
	if err != nil {
		return app.TransferSideInput{}, err
	}
	in := app.TransferSideInput{
		LedgerID: s.LedgerID, DueAccountID: s.DueAccountID, Reference: s.Reference,
		Description: s.Description, Metadata: md, Postings: make([]app.PostingInput, len(s.Postings)),
	}
	for i, p := range s.Postings {
		amount, err := p.Amount.toAmount()
		if err != nil {
			return app.TransferSideInput{}, fmt.Errorf("%w: %s.postings[%d].amount.amount must be a string-encoded integer",
				app.ErrValidation, name, i)
		}
		in.Postings[i] = app.PostingInput{
			AccountID: p.AccountID, Direction: domain.Direction(strings.ToUpper(p.Direction)), Amount: amount,
		}
	}
	return in, nil
}

func (h *handler) createLedgerTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req createLedgerTransferRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	source, err := req.Source.toInput("source")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	target, err := req.Target.toInput("target")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	tr, replayed, err := h.svc.CreateLedgerTransfer(r.Context(), tenantID, app.CreateLedgerTransferInput{
		IdempotencyKey: req.IdempotencyKey, Reference: req.Reference, Description: req.Description,
		EffectiveAt: req.EffectiveAt, Source: source, Target: target, FX: req.FX,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newLedgerTransferView(tr))
}

func (h *handler) getLedgerTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	tr, err := h.svc.GetLedgerTransfer(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newLedgerTransferView(tr))
}

type reverseLedgerTransferRequest struct {
	IdempotencyKey string              `json:"idempotency_key"`
	Reason         string              `json:"reason"`
	FrozenOverride *frozenOverrideBody `json:"frozen_override"`
	Metadata       metadataBody        `json:"metadata"`
	// Amount reverses only part of the transfer, in the source side's asset.
	Amount *moneyBody `json:"amount"`
}

// reverseLedgerTransfer serves POST /v1/ledger-transfers/{id}/reverse: both
// sides of a transfer in one call and one database transaction (6.22).
func (h *handler) reverseLedgerTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req reverseLedgerTransferRequest
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
			return
		}
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	override, ok := frozenOverride(w, r, req.FrozenOverride)
	if !ok {
		return
	}
	md, err := req.Metadata.toMap()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	in := app.ReverseLedgerTransferInput{IdempotencyKey: req.IdempotencyKey, Reason: req.Reason, FrozenOverride: override, Metadata: md}
	if req.Amount != nil {
		amount, err := req.Amount.toAmount()
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "amount.amount must be a string-encoded integer")
			return
		}
		in.Amount = &amount
	}
	rev, replayed, err := h.svc.ReverseLedgerTransfer(r.Context(), tenantID, id, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		w.Header().Set(idempotencyReplayHeader, "true")
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, newLedgerTransferReversalView(rev))
}
