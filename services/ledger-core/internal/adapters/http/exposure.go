// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"net/http"
	"time"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

type setCustodyPolicyRequest struct {
	LossAllocation *domain.LossAllocation `json:"loss_allocation"`
}

// setCustodyPolicy sets the ledger's loss_allocation (ADR-020 §6). It has no
// default: the field is required and a missing one is a 400.
func (h *handler) setCustodyPolicy(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req setCustodyPolicyRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.LossAllocation == nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "loss_allocation is required")
		return
	}
	l, err := h.svc.SetLossAllocation(r.Context(), tenantID, id, *req.LossAllocation)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newLedgerView(l))
}

// asOfParam reads the optional as_of query parameter; ok is false after the
// 400 was written.
func asOfParam(w http.ResponseWriter, r *http.Request) (*time.Time, bool) {
	t, ok := optionalTime(w, r, r.URL.Query().Get("as_of"), "as_of")
	if !ok || t.IsZero() {
		return nil, ok
	}
	return &t, true
}

func (h *handler) providerExposure(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	asOf, ok := asOfParam(w, r)
	if !ok {
		return
	}
	rep, err := h.svc.ProviderExposure(r.Context(), tenantID, id, asOf)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	v := newProviderExposureView(rep)
	if asOf != nil {
		utc := asOf.UTC()
		v.AsOf = &utc
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}

func (h *handler) exposureMatrix(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	asOf, ok := asOfParam(w, r)
	if !ok {
		return
	}
	rep, err := h.svc.ExposureMatrix(r.Context(), tenantID, id, asOf)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	v := newExposureMatrixView(rep)
	if asOf != nil {
		utc := asOf.UTC()
		v.AsOf = &utc
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}
