// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// ---- staged movements (ADR-019) ---------------------------------------------------

type movementView struct {
	ID          uuid.UUID  `json:"id"`
	LedgerID    uuid.UUID  `json:"ledger_id"`
	Type        string     `json:"type"`
	Reference   string     `json:"reference,omitempty"`
	Status      string     `json:"status"`
	FXQuoteID   *uuid.UUID `json:"fx_quote_id"`
	OpenedAt    time.Time  `json:"opened_at"`
	LastStageAt time.Time  `json:"last_stage_at"`
	ClosedAt    *time.Time `json:"closed_at"`
	// TransitResidual is null unless the movement closed holding transit and
	// no correction has brought it back to zero yet (I-14).
	TransitResidual []moneyView       `json:"transit_residual"`
	Metadata        map[string]string `json:"metadata"`
	// StaleAt is null until the movement stays open past its ledger's
	// stale_movement_after (ADR-019 §8).
	StaleAt *time.Time `json:"stale_at"`
	// ParentMovementID is set on a return (ADR-019 §6).
	ParentMovementID *uuid.UUID `json:"parent_movement_id"`
	// Figures are per asset (ADR-019 §5); omitted on writes, which do not
	// read them.
	Figures []figuresView `json:"figures,omitempty"`
}

// figuresView is one asset of a movement's figures; amounts are minor units
// as strings, and may be negative (a refund gives revenue back).
type figuresView struct {
	Asset   string `json:"asset"`
	Transit string `json:"transit"`
	Revenue string `json:"revenue"`
	Cost    string `json:"cost"`
	Margin  string `json:"margin"`
}

func newMovementView(m domain.Movement) movementView {
	v := movementView{
		ID: m.ID, LedgerID: m.LedgerID, Type: m.Type, Reference: m.Reference, Status: string(m.Status),
		FXQuoteID: m.FXQuoteID, OpenedAt: m.OpenedAt, LastStageAt: m.LastStageAt, ClosedAt: m.ClosedAt,
		Metadata: orEmpty(m.Metadata), StaleAt: m.StaleAt, ParentMovementID: m.ParentMovementID,
	}
	for _, a := range m.TransitResidual {
		v.TransitResidual = append(v.TransitResidual, newMoneyView(a))
	}
	if m.Figures != nil {
		v.Figures = make([]figuresView, len(m.Figures))
		for i, f := range m.Figures {
			v.Figures[i] = figuresView{Asset: f.Asset, Transit: strconv.FormatInt(f.Transit, 10),
				Revenue: strconv.FormatInt(f.Revenue, 10), Cost: strconv.FormatInt(f.Cost, 10),
				Margin: strconv.FormatInt(f.Margin(), 10)}
		}
	}
	return v
}

type movementSummaryRowView struct {
	Type      string `json:"type"`
	Asset     string `json:"asset"`
	Movements int64  `json:"movements"`
	Revenue   string `json:"revenue"`
	Cost      string `json:"cost"`
	Margin    string `json:"margin"`
}

// summarizeMovements serves GET /v1/movements/summary (ADR-019 §5).
func (h *handler) summarizeMovements(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	ledgerID, ok := optionalUUID(w, r, q.Get("ledger_id"), "ledger_id")
	if !ok {
		return
	}
	var bounds [2]*time.Time
	for i, name := range []string{"from", "to"} {
		t, ok := optionalTime(w, r, q.Get(name), name)
		if !ok {
			return
		}
		if !t.IsZero() {
			bounds[i] = &t
		}
	}
	rows, err := h.svc.SummarizeMovements(r.Context(), tenantID, ledgerID, bounds[0], bounds[1])
	if err != nil {
		writeErr(w, r, err)
		return
	}
	resp := struct {
		Data []movementSummaryRowView `json:"data"`
	}{Data: make([]movementSummaryRowView, len(rows))}
	for i, x := range rows {
		resp.Data[i] = movementSummaryRowView{Type: x.Type, Asset: x.Asset, Movements: x.Movements,
			Revenue: strconv.FormatInt(x.Revenue, 10), Cost: strconv.FormatInt(x.Cost, 10),
			Margin: strconv.FormatInt(x.Revenue-x.Cost, 10)}
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

type setMovementPolicyRequest struct {
	// StaleMovementAfter is a duration ("720h") or null; it is required, so a
	// missing field and an explicit null are told apart.
	StaleMovementAfter json.RawMessage `json:"stale_movement_after"`
}

// setMovementPolicy sets the ledger's stale_movement_after (ADR-019 §8).
func (h *handler) setMovementPolicy(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req setMovementPolicyRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.StaleMovementAfter == nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "stale_movement_after is required (a duration such as \"720h\", or null)")
		return
	}
	var after time.Duration
	if string(req.StaleMovementAfter) != "null" {
		var s string
		var err error
		if err = json.Unmarshal(req.StaleMovementAfter, &s); err == nil {
			after, err = time.ParseDuration(s)
		}
		if err != nil || after <= 0 {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "stale_movement_after must be a duration such as \"720h\", or null")
			return
		}
	}
	l, err := h.svc.SetMovementPolicy(r.Context(), tenantID, id, after)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newLedgerView(l))
}

type openMovementRequest struct {
	LedgerID       uuid.UUID    `json:"ledger_id"`
	IdempotencyKey string       `json:"idempotency_key"`
	Type           string       `json:"type"`
	Reference      string       `json:"reference"`
	FXQuoteID      *uuid.UUID   `json:"fx_quote_id"`
	Metadata       metadataBody `json:"metadata"`
	// ParentMovementID opens a return of a completed movement (ADR-019 §6).
	ParentMovementID *uuid.UUID `json:"parent_movement_id"`
}

func (h *handler) openMovement(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req openMovementRequest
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
	m, replayed, err := h.svc.OpenMovement(r.Context(), tenantID, app.OpenMovementInput{
		LedgerID: req.LedgerID, IdempotencyKey: req.IdempotencyKey, Type: req.Type, Reference: req.Reference,
		FXQuoteID: req.FXQuoteID, Metadata: md, ParentMovementID: req.ParentMovementID,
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
	httpx.WriteJSON(w, status, newMovementView(m))
}

func (h *handler) getMovement(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	m, err := h.svc.GetMovement(r.Context(), tenantID, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newMovementView(m))
}

type closeMovementRequest struct {
	Outcome domain.MovementStatus `json:"outcome"`
}

// closeMovement ends a movement (ADR-019 §2): idempotent by outcome, so it
// takes no idempotency key.
func (h *handler) closeMovement(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req closeMovementRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	m, err := h.svc.CloseMovement(r.Context(), tenantID, id, req.Outcome)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newMovementView(m))
}

// movementStatusFilter turns the status query value into the statuses it
// matches. "open" means every movement that has not ended (ADR-019 §8), so a
// movement already authorized or captured is as open as one that has just
// begun; any other status matches itself.
func movementStatusFilter(raw string) ([]domain.MovementStatus, bool) {
	if raw == "" {
		return nil, true
	}
	if raw == string(domain.MovementOpen) {
		return domain.NonTerminalMovementStatuses(), true
	}
	st := domain.MovementStatus(raw)
	return []domain.MovementStatus{st}, st.Valid()
}

func (h *handler) listMovements(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	page, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	var f app.MovementFilter
	if f.LedgerID, ok = optionalUUID(w, r, q.Get("ledger_id"), "ledger_id"); !ok {
		return
	}
	f.Type, f.Reference = q.Get("type"), q.Get("reference")
	if f.Statuses, ok = movementStatusFilter(q.Get("status")); !ok {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed,
			"status must be one of open|authorized|captured|dispatched|completed|failed|cancelled")
		return
	}
	for _, p := range []struct {
		name string
		dst  **time.Time
	}{{"opened_before", &f.OpenedBefore}, {"opened_after", &f.OpenedAfter}} {
		t, ok := optionalTime(w, r, q.Get(p.name), p.name)
		if !ok {
			return
		}
		if !t.IsZero() {
			*p.dst = &t
		}
	}
	movements, err := h.svc.ListMovements(r.Context(), tenantID, f, page)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	movements, next := httpx.Window(movements, limit, func(m domain.Movement) httpx.Cursor {
		return httpx.Cursor{CreatedAt: m.OpenedAt, ID: m.ID}
	})
	resp := listResponse[movementView]{Data: make([]movementView, len(movements)), NextCursor: next}
	for i, m := range movements {
		resp.Data[i] = newMovementView(m)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}
