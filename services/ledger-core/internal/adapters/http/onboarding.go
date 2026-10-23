// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
)

type onboardRequest struct {
	Holder   string   `json:"holder"`
	Provider string   `json:"provider"`
	Leaves   []string `json:"leaves"`
}

type onboardedAccountView struct {
	accountView
	Created bool `json:"created"`
}

type onboardedView struct {
	Data []onboardedAccountView `json:"data"`
}

func (h *handler) onboardHolder(w http.ResponseWriter, r *http.Request) {
	h.onboard(w, r, func(req onboardRequest, t, l uuid.UUID) ([]app.OnboardedAccount, error) {
		return h.svc.OnboardHolder(r.Context(), t, l, req.Holder, req.Leaves)
	})
}

func (h *handler) onboardProvider(w http.ResponseWriter, r *http.Request) {
	h.onboard(w, r, func(req onboardRequest, t, l uuid.UUID) ([]app.OnboardedAccount, error) {
		return h.svc.OnboardProvider(r.Context(), t, l, req.Provider, req.Leaves)
	})
}

// onboard serves POST /v1/ledgers/{id}/holders and /providers (6.5): 201 when
// the call created any account, 200 when everything was already there.
func (h *handler) onboard(w http.ResponseWriter, r *http.Request, run func(onboardRequest, uuid.UUID, uuid.UUID) ([]app.OnboardedAccount, error)) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	ledgerID, ok := pathID(w, r)
	if !ok {
		return
	}
	var req onboardRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	got, err := run(req, tenantID, ledgerID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	v := onboardedView{Data: make([]onboardedAccountView, len(got))}
	status := http.StatusOK
	for i, g := range got {
		v.Data[i] = onboardedAccountView{accountView: newAccountView(g.Account), Created: g.Created}
		if g.Created {
			status = http.StatusCreated
		}
	}
	httpx.WriteJSON(w, status, v)
}
