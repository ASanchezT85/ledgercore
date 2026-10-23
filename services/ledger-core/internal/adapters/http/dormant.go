// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

func moneyBodies(in []money.Amount) []moneyBody {
	out := make([]moneyBody, len(in))
	for i, m := range in {
		out[i] = moneyBody{Asset: m.Asset, Amount: strconv.FormatInt(m.Units, 10)}
	}
	return out
}

type holderSweepView struct {
	TransactionID *uuid.UUID    `json:"transaction_id"`
	Moved         []moneyBody   `json:"moved"`
	Closed        []accountView `json:"closed"`
	Dormant       *accountView  `json:"dormant"`
}

// closeHolder serves POST /v1/accounts/{id}/close-holder (ADR-020 §7): the
// holder's money moves to its dormant leaf and its leaves close, atomically.
func (h *handler) closeHolder(w http.ResponseWriter, r *http.Request) {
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
	got, err := h.svc.SweepHolder(r.Context(), tenantID, id, req.Reason, req.CaseRef)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	v := holderSweepView{Moved: moneyBodies(got.Moved), Closed: make([]accountView, len(got.Closed))}
	if got.TransactionID != uuid.Nil {
		v.TransactionID = &got.TransactionID
	}
	for i, a := range got.Closed {
		v.Closed[i] = newAccountView(a)
	}
	if got.Dormant != nil {
		d := newAccountView(*got.Dormant)
		v.Dormant = &d
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": v})
}

type inactiveHolderView struct {
	Holder       string      `json:"holder"`
	AccountID    uuid.UUID   `json:"account_id"`
	LastActivity time.Time   `json:"last_activity"`
	Balances     []moneyBody `json:"balances"`
}

// inactiveHolders serves GET /v1/ledgers/{id}/inactive-holders?days=N.
func (h *handler) inactiveHolders(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	ledgerID, ok := pathID(w, r)
	if !ok {
		return
	}
	days, err := strconv.Atoi(r.URL.Query().Get("days"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "days is required and must be an integer")
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "limit must be an integer")
			return
		}
	}
	got, err := h.svc.ListInactiveHolders(r.Context(), tenantID, ledgerID, days, limit)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	data := make([]inactiveHolderView, len(got))
	for i, g := range got {
		data[i] = inactiveHolderView{Holder: g.Holder, AccountID: g.AccountID, LastActivity: g.LastActivity.UTC(), Balances: moneyBodies(g.Balances)}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": data})
}
