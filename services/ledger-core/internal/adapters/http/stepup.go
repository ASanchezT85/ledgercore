// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"net/http"
	"time"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// stepUpGate marks a write from a person without a fresh step-up (ADR-030);
// the store refuses it only if it posts at or above the ledger's threshold.
func stepUpGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, ok := ident.ClaimsFromContext(r.Context()); ok && c.NeedsStepUp(time.Now()) {
			r = r.WithContext(app.WithStepUpPending(r.Context()))
		}
		next.ServeHTTP(w, r)
	})
}

type setStepUpPolicyRequest struct {
	// Thresholds is required ({} turns step-up off), so a typo in the field
	// name cannot switch it off by accident.
	Thresholds *domain.StepUpThresholds `json:"thresholds"`
}

// setStepUpPolicy replaces the ledger's step-up thresholds (ADR-030).
func (h *handler) setStepUpPolicy(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req setStepUpPolicyRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.Thresholds == nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "thresholds is required (an object of asset to minor units, or {} to turn step-up off)")
		return
	}
	l, err := h.svc.SetStepUpPolicy(r.Context(), tenantID, id, *req.Thresholds)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newLedgerView(l))
}
