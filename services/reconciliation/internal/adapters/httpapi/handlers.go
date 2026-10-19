// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// maxImportBytes caps a CSV upload at 10 MiB.
const maxImportBytes = 10 << 20

// tenant extracts the authenticated tenant. RequireAuth guarantees it exists
// on /v1 routes; the guard is defensive.
func tenant(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, ok := ident.TenantFromContext(r.Context())
	if !ok || id == uuid.Nil {
		httpx.WriteError(w, r, http.StatusUnauthorized, httpx.CodeUnauthorized, "request has no tenant context")
		return uuid.Nil, false
	}
	return id, true
}

// writeServiceError maps use-case errors to the platform error contract.
func writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		httpx.WriteError(w, r, http.StatusNotFound, httpx.CodeNotFound, "resource not found")
	case errors.Is(err, domain.ErrConflict):
		httpx.WriteError(w, r, http.StatusConflict, httpx.CodeConflict, err.Error())
	case errors.Is(err, app.ErrValidation):
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
	default:
		slog.Error("request failed",
			"error", err,
			"path", r.URL.Path,
			"request_id", httpx.RequestIDFromContext(r.Context()),
		)
		httpx.WriteError(w, r, http.StatusInternalServerError, httpx.CodeInternal, "an internal error occurred")
	}
}

func pathUUID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "path id must be a valid UUID")
		return uuid.Nil, false
	}
	return id, true
}

// ---- wire DTOs ---------------------------------------------------------------

type sourceJSON struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"created_at"`
}

func toSourceJSON(s domain.Source) sourceJSON {
	return sourceJSON{ID: s.ID, Name: s.Name, Kind: string(s.Kind), CreatedAt: s.CreatedAt}
}

type importJSON struct {
	ID        uuid.UUID `json:"id"`
	SourceID  uuid.UUID `json:"source_id"`
	Filename  string    `json:"filename"`
	Status    string    `json:"status"`
	RowCount  int       `json:"row_count"`
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func toImportJSON(i domain.Import) importJSON {
	return importJSON{
		ID: i.ID, SourceID: i.SourceID, Filename: i.Filename,
		Status: string(i.Status), RowCount: i.RowCount, Error: i.Error, CreatedAt: i.CreatedAt,
	}
}

type runJSON struct {
	ID             uuid.UUID  `json:"id"`
	SourceID       uuid.UUID  `json:"source_id"`
	RuleVersion    int        `json:"rule_version"`
	Status         string     `json:"status"`
	MatchedCount   int        `json:"matched_count"`
	UnmatchedCount int        `json:"unmatched_count"`
	StartedAt      time.Time  `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

func toRunJSON(r domain.Run) runJSON {
	return runJSON{
		ID: r.ID, SourceID: r.SourceID, RuleVersion: r.RuleVersion, Status: string(r.Status),
		MatchedCount: r.MatchedCount, UnmatchedCount: r.UnmatchedCount,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
	}
}

type discrepancyJSON struct {
	ID         uuid.UUID      `json:"id"`
	RunID      uuid.UUID      `json:"run_id"`
	Kind       string         `json:"kind"`
	Details    map[string]any `json:"details"`
	Status     string         `json:"status"`
	Severity   string         `json:"severity"`
	Owner      *string        `json:"owner"`
	DueAt      time.Time      `json:"due_at"`
	ResolvedAt *time.Time     `json:"resolved_at"`
	// AgeSeconds and SLABreached are computed at read time: the clock stops
	// at resolved_at.
	AgeSeconds  int64     `json:"age_seconds"`
	SLABreached bool      `json:"sla_breached"`
	CreatedAt   time.Time `json:"created_at"`
}

func toDiscrepancyJSON(d domain.Discrepancy, now time.Time) discrepancyJSON {
	details := d.Details
	if details == nil {
		details = map[string]any{}
	}
	var owner *string
	if d.Owner != "" {
		owner = &d.Owner
	}
	return discrepancyJSON{
		ID: d.ID, RunID: d.RunID, Kind: string(d.Kind),
		Details: details, Status: string(d.Status),
		Severity: string(d.Severity), Owner: owner, DueAt: d.DueAt, ResolvedAt: d.ResolvedAt,
		AgeSeconds: int64(d.Age(now) / time.Second), SLABreached: d.SLABreached(now),
		CreatedAt: d.CreatedAt,
	}
}

type matchRuleJSON struct {
	ID              uuid.UUID  `json:"id"`
	SourceID        uuid.UUID  `json:"source_id"`
	Version         int        `json:"version"`
	Cardinality     string     `json:"cardinality"`
	GroupBy         string     `json:"group_by"`
	MetadataKey     *string    `json:"metadata_key"`
	AccountID       *uuid.UUID `json:"account_id"`
	AmountTolerance string     `json:"amount_tolerance"` // minor units, string-encoded
	CreatedAt       time.Time  `json:"created_at"`
}

func toMatchRuleJSON(r domain.MatchRule) matchRuleJSON {
	var key *string
	if r.MetadataKey != "" {
		key = &r.MetadataKey
	}
	return matchRuleJSON{
		ID: r.ID, SourceID: r.SourceID, Version: r.Version, Cardinality: string(r.Cardinality),
		GroupBy: string(r.GroupBy), MetadataKey: key, AccountID: r.AccountID,
		AmountTolerance: strconv.FormatInt(r.AmountTolerance, 10), CreatedAt: r.CreatedAt,
	}
}

type summaryJSON struct {
	SourceID          uuid.UUID `json:"source_id"`
	SourceName        string    `json:"source_name"`
	Matched           int       `json:"matched"`
	Unmatched         int       `json:"unmatched"`
	Disputed          int       `json:"disputed"`
	OpenDiscrepancies int       `json:"open_discrepancies"`
	// OverdueDiscrepancies counts unresolved exceptions past their SLA.
	OverdueDiscrepancies int `json:"overdue_discrepancies"`
}

// ---- handlers ------------------------------------------------------------------

func (s *Server) createSource(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	src, err := s.svc.CreateSource(r.Context(), tenantID, body.Name, domain.SourceKind(body.Kind))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toSourceJSON(src))
}

func (s *Server) listSources(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	page, ok := httpx.ParsePage(w, r)
	if !ok {
		return
	}
	sources, err := s.svc.ListSources(r.Context(), tenantID, page.FetchLimit(), page.Cursor)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	sources, next := httpx.Window(sources, page.Limit, func(src domain.Source) httpx.Cursor {
		return httpx.Cursor{CreatedAt: src.CreatedAt, ID: src.ID}
	})
	resp := httpx.ListResponse[sourceJSON]{Data: make([]sourceJSON, 0, len(sources)), NextCursor: next}
	for _, src := range sources {
		resp.Data = append(resp.Data, toSourceJSON(src))
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// createImport accepts multipart/form-data with fields:
//   - source_id: UUID of a registered source
//   - file: the CSV statement (external_ref,amount,asset,occurred_at)
func (s *Server) createImport(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed,
			"body must be multipart/form-data with fields source_id and file (max 10 MiB)")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	sourceID, err := uuid.Parse(r.FormValue("source_id"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "source_id must be a valid UUID")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "multipart field \"file\" is required")
		return
	}
	defer file.Close()

	imp, err := s.svc.ImportStatement(r.Context(), tenantID, sourceID, header.Filename, file)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toImportJSON(imp))
}

func (s *Server) createRun(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	var body struct {
		SourceID    uuid.UUID `json:"source_id"`
		RuleVersion int       `json:"rule_version"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	run, err := s.svc.StartRun(r.Context(), tenantID, body.SourceID, body.RuleVersion)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toRunJSON(run))
}

func (s *Server) createMatchRule(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var body struct {
		Cardinality     string     `json:"cardinality"`
		GroupBy         string     `json:"group_by"`
		MetadataKey     string     `json:"metadata_key"`
		AccountID       *uuid.UUID `json:"account_id"`
		AmountTolerance string     `json:"amount_tolerance"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	rule := domain.MatchRule{
		SourceID: sourceID, Cardinality: domain.Cardinality(body.Cardinality),
		GroupBy: domain.GroupBy(body.GroupBy), MetadataKey: body.MetadataKey, AccountID: body.AccountID,
	}
	if rule.GroupBy == "" {
		rule.GroupBy = domain.GroupByReference
	}
	if body.AmountTolerance != "" {
		tol, err := strconv.ParseInt(body.AmountTolerance, 10, 64)
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed,
				"amount_tolerance must be an integer in minor units, string-encoded")
			return
		}
		rule.AmountTolerance = tol
	}
	out, err := s.svc.CreateMatchRule(r.Context(), tenantID, rule)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toMatchRuleJSON(out))
}

func (s *Server) listMatchRules(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	rules, err := s.svc.ListMatchRules(r.Context(), tenantID, sourceID)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := make([]matchRuleJSON, 0, len(rules))
	for _, rule := range rules {
		out = append(out, toMatchRuleJSON(rule))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	run, err := s.svc.GetRun(r.Context(), tenantID, id)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toRunJSON(run))
}

func (s *Server) getReports(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	summaries, err := s.svc.Report(r.Context(), tenantID)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := make([]summaryJSON, 0, len(summaries))
	totalMatched, totalUnmatched, totalDisputed, totalOpen, totalOverdue := 0, 0, 0, 0, 0
	for _, sum := range summaries {
		out = append(out, summaryJSON{
			SourceID: sum.SourceID, SourceName: sum.SourceName,
			Matched: sum.Matched, Unmatched: sum.Unmatched,
			Disputed: sum.Disputed, OpenDiscrepancies: sum.OpenDiscrepancies,
			OverdueDiscrepancies: sum.OverdueDiscrepancies,
		})
		totalMatched += sum.Matched
		totalUnmatched += sum.Unmatched
		totalDisputed += sum.Disputed
		totalOpen += sum.OpenDiscrepancies
		totalOverdue += sum.OverdueDiscrepancies
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"data": out,
		"totals": map[string]int{
			"matched":               totalMatched,
			"unmatched":             totalUnmatched,
			"disputed":              totalDisputed,
			"open_discrepancies":    totalOpen,
			"overdue_discrepancies": totalOverdue,
		},
	})
}

func (s *Server) listDiscrepancies(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	page, ok := httpx.ParsePage(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := domain.DiscrepancyFilter{
		Status:   domain.DiscrepancyStatus(q.Get("status")),
		Severity: domain.Severity(q.Get("severity")),
		Owner:    q.Get("owner"),
	}
	switch q.Get("overdue") {
	case "", "false":
	case "true":
		f.Overdue = true
	default:
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "overdue must be true or false")
		return
	}
	discrepancies, err := s.svc.ListDiscrepancies(r.Context(), tenantID, f, page.FetchLimit(), page.Cursor)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	discrepancies, next := httpx.Window(discrepancies, page.Limit, func(d domain.Discrepancy) httpx.Cursor {
		return httpx.Cursor{CreatedAt: d.CreatedAt, ID: d.ID}
	})
	resp := httpx.ListResponse[discrepancyJSON]{Data: make([]discrepancyJSON, 0, len(discrepancies)), NextCursor: next}
	now := time.Now().UTC()
	for _, d := range discrepancies {
		resp.Data = append(resp.Data, toDiscrepancyJSON(d, now))
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) patchDiscrepancy(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var body struct {
		Status         *domain.DiscrepancyStatus `json:"status"`
		Severity       *domain.Severity          `json:"severity"`
		Owner          *string                   `json:"owner"`
		ResolutionNote string                    `json:"resolution_note"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	d, err := s.svc.UpdateDiscrepancy(r.Context(), tenantID, id, app.DiscrepancyPatch{
		Status: body.Status, Severity: body.Severity, Owner: body.Owner, ResolutionNote: body.ResolutionNote,
	})
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toDiscrepancyJSON(d, time.Now().UTC()))
}
