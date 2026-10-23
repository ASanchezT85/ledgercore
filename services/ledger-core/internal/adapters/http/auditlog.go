// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"encoding/base64"
	"net/http"
	"strconv"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
)

const (
	auditDefaultLimit = 50
	auditMaxLimit     = 200
)

// listAuditLog is GET /v1/audit-log: the tenant's privileged-action trail in
// chain order, filtered by date, action and resource. The cursor is the
// chain_seq of the last entry returned, not the (created_at, id) cursor the
// other lists use: the chain position is the stable order here.
func (h *handler) listAuditLog(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := audit.Filter{Action: q.Get("action"), ResourceType: q.Get("resource_type"), ResourceID: q.Get("resource_id")}
	var okTime bool
	if f.From, okTime = optionalTime(w, r, q.Get("from"), "from"); !okTime {
		return
	}
	if f.To, okTime = optionalTime(w, r, q.Get("to"), "to"); !okTime {
		return
	}
	limit := auditDefaultLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > auditMaxLimit {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "limit must be between 1 and "+strconv.Itoa(auditMaxLimit))
			return
		}
		limit = n
	}
	if raw := q.Get("cursor"); raw != "" {
		b, err := base64.RawURLEncoding.DecodeString(raw)
		seq, perr := strconv.ParseInt(string(b), 10, 64)
		if err != nil || perr != nil || seq < 0 {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "invalid cursor")
			return
		}
		f.AfterSeq = seq
	}
	f.Limit = limit + 1
	entries, err := h.svc.ListAuditLog(r.Context(), tenantID, f)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	resp := httpx.ListResponse[audit.Entry]{Data: entries}
	if len(entries) > limit {
		resp.Data = entries[:limit]
		c := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(resp.Data[limit-1].ChainSeq, 10)))
		resp.NextCursor = &c
	}
	if resp.Data == nil {
		resp.Data = []audit.Entry{}
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// verifyAuditLog is GET /v1/audit-log/verify: it recomputes the tenant's whole
// audit chain and reports its head and every broken link.
func (h *handler) verifyAuditLog(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	head, breaks, err := h.svc.VerifyAuditChain(r.Context(), tenantID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if breaks == nil {
		breaks = []audit.Break{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": len(breaks) == 0, "head": head, "breaks": breaks})
}
