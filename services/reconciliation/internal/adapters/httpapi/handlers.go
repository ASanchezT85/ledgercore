// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/keycrypt"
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
	SourceID   uuid.UUID      `json:"source_id"`
	RunID      *uuid.UUID     `json:"run_id"`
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
		ID: d.ID, SourceID: d.SourceID, RunID: d.RunID, Kind: string(d.Kind),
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

type custodyBalanceJSON struct {
	ID            uuid.UUID  `json:"id"`
	SourceID      uuid.UUID  `json:"source_id"`
	AccountID     uuid.UUID  `json:"account_id"`
	Asset         string     `json:"asset"`
	AsOf          time.Time  `json:"as_of"`
	Reported      string     `json:"reported"`
	Ledger        string     `json:"ledger"`
	Difference    string     `json:"difference"`
	DiscrepancyID *uuid.UUID `json:"discrepancy_id"`
	CreatedAt     time.Time  `json:"created_at"`
}

func toCustodyBalanceJSON(c domain.CustodyBalance) custodyBalanceJSON {
	return custodyBalanceJSON{
		ID: c.ID, SourceID: c.SourceID, AccountID: c.AccountID, Asset: c.Asset, AsOf: c.AsOf,
		Reported: strconv.FormatInt(c.Reported, 10), Ledger: strconv.FormatInt(c.Ledger, 10),
		Difference: strconv.FormatInt(c.Difference(), 10), DiscrepancyID: c.DiscrepancyID, CreatedAt: c.CreatedAt,
	}
}

type settlementBatchJSON struct {
	ID               uuid.UUID  `json:"id"`
	SourceID         uuid.UUID  `json:"source_id"`
	BatchRef         string     `json:"batch_ref"`
	AccountID        uuid.UUID  `json:"account_id"`
	MetadataKey      string     `json:"metadata_key"`
	Asset            string     `json:"asset"`
	Gross            string     `json:"gross"`
	Fees             string     `json:"fees"`
	Chargebacks      string     `json:"chargebacks"`
	Refunds          string     `json:"refunds"`
	Net              string     `json:"net"`
	Status           string     `json:"status"`
	Captured         *string    `json:"captured"`
	Reversed         *string    `json:"reversed"`
	PayoutExternalID *uuid.UUID `json:"payout_external_id"`
	DiscrepancyID    *uuid.UUID `json:"discrepancy_id"`
	EvaluatedAt      *time.Time `json:"evaluated_at"`
	CreatedAt        time.Time  `json:"created_at"`
}

func toSettlementBatchJSON(b domain.SettlementBatch) settlementBatchJSON {
	str := func(n *int64) *string {
		if n == nil {
			return nil
		}
		s := strconv.FormatInt(*n, 10)
		return &s
	}
	return settlementBatchJSON{
		ID: b.ID, SourceID: b.SourceID, BatchRef: b.BatchRef, AccountID: b.AccountID, MetadataKey: b.MetadataKey,
		Asset: b.Asset, Gross: strconv.FormatInt(b.Gross, 10), Fees: strconv.FormatInt(b.Fees, 10),
		Chargebacks: strconv.FormatInt(b.Chargebacks, 10), Refunds: strconv.FormatInt(b.Refunds, 10),
		Net: strconv.FormatInt(b.Net(), 10), Status: string(b.Status), Captured: str(b.Captured), Reversed: str(b.Reversed),
		PayoutExternalID: b.PayoutExternalID, DiscrepancyID: b.DiscrepancyID, EvaluatedAt: b.EvaluatedAt, CreatedAt: b.CreatedAt,
	}
}

// parseUnits reads a string-encoded integer amount in minor units.
func parseUnits(w http.ResponseWriter, r *http.Request, field, v string) (int64, bool) {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed,
			field+" must be an integer in minor units, string-encoded")
		return 0, false
	}
	return n, true
}

type callbackJSON struct {
	ID              uuid.UUID       `json:"id"`
	SourceID        uuid.UUID       `json:"source_id"`
	EventID         string          `json:"event_id"`
	EventType       string          `json:"event_type"`
	OccurredAt      time.Time       `json:"occurred_at"`
	Data            json.RawMessage `json:"data"`
	Status          string          `json:"status"`
	ExternalID      *uuid.UUID      `json:"external_id"`
	Duplicates      int             `json:"duplicates"`
	LastDuplicateAt *time.Time      `json:"last_duplicate_at"`
	ReceivedAt      time.Time       `json:"received_at"`
}

func toCallbackJSON(c domain.Callback) callbackJSON {
	return callbackJSON{
		ID: c.ID, SourceID: c.SourceID, EventID: c.EventID, EventType: c.EventType, OccurredAt: c.OccurredAt,
		Data: c.Data, Status: string(c.Status), ExternalID: c.ExternalID, Duplicates: c.Duplicates,
		LastDuplicateAt: c.LastDuplicateAt, ReceivedAt: c.ReceivedAt,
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

func (s *Server) createCustodyBalance(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var body struct {
		AccountID uuid.UUID `json:"account_id"`
		Asset     string    `json:"asset"`
		AsOf      time.Time `json:"as_of"`
		Balance   string    `json:"balance"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	reported, ok := parseUnits(w, r, "balance", body.Balance)
	if !ok {
		return
	}
	c, err := s.svc.RecordCustodyBalance(r.Context(), tenantID, domain.CustodyBalance{
		SourceID: sourceID, AccountID: body.AccountID, Asset: body.Asset, AsOf: body.AsOf.UTC(), Reported: reported,
	})
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toCustodyBalanceJSON(c))
}

func (s *Server) listCustodyBalances(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	page, ok := httpx.ParsePage(w, r)
	if !ok {
		return
	}
	items, err := s.svc.ListCustodyBalances(r.Context(), tenantID, sourceID, page.FetchLimit(), page.Cursor)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	items, next := httpx.Window(items, page.Limit, func(c domain.CustodyBalance) httpx.Cursor {
		return httpx.Cursor{CreatedAt: c.CreatedAt, ID: c.ID}
	})
	resp := httpx.ListResponse[custodyBalanceJSON]{Data: make([]custodyBalanceJSON, 0, len(items)), NextCursor: next}
	for _, c := range items {
		resp.Data = append(resp.Data, toCustodyBalanceJSON(c))
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) createSettlementBatch(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var body struct {
		BatchRef    string    `json:"batch_ref"`
		AccountID   uuid.UUID `json:"account_id"`
		MetadataKey string    `json:"metadata_key"`
		Asset       string    `json:"asset"`
		Gross       string    `json:"gross"`
		Fees        string    `json:"fees"`
		Chargebacks string    `json:"chargebacks"`
		Refunds     string    `json:"refunds"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	gross, ok := parseUnits(w, r, "gross", body.Gross)
	if !ok {
		return
	}
	if body.Fees == "" {
		body.Fees = "0"
	}
	fees, ok := parseUnits(w, r, "fees", body.Fees)
	if !ok {
		return
	}
	if body.Chargebacks == "" {
		body.Chargebacks = "0"
	}
	chargebacks, ok := parseUnits(w, r, "chargebacks", body.Chargebacks)
	if !ok {
		return
	}
	if body.Refunds == "" {
		body.Refunds = "0"
	}
	refunds, ok := parseUnits(w, r, "refunds", body.Refunds)
	if !ok {
		return
	}
	b, err := s.svc.CreateSettlementBatch(r.Context(), tenantID, domain.SettlementBatch{
		SourceID: sourceID, BatchRef: body.BatchRef, AccountID: body.AccountID, MetadataKey: body.MetadataKey,
		Asset: body.Asset, Gross: gross, Fees: fees, Chargebacks: chargebacks, Refunds: refunds,
	})
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toSettlementBatchJSON(b))
}

func (s *Server) listSettlementBatches(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	page, ok := httpx.ParsePage(w, r)
	if !ok {
		return
	}
	items, err := s.svc.ListSettlementBatches(r.Context(), tenantID, sourceID, r.URL.Query().Get("status"), page.FetchLimit(), page.Cursor)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	items, next := httpx.Window(items, page.Limit, func(b domain.SettlementBatch) httpx.Cursor {
		return httpx.Cursor{CreatedAt: b.CreatedAt, ID: b.ID}
	})
	resp := httpx.ListResponse[settlementBatchJSON]{Data: make([]settlementBatchJSON, 0, len(items)), NextCursor: next}
	for _, b := range items {
		resp.Data = append(resp.Data, toSettlementBatchJSON(b))
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// receiveCallback answers 201 for a new event and 200 for a redelivery of a
// known one (same canonical payload), so a provider retry is harmless.
func (s *Server) receiveCallback(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	s.acceptCallback(w, r, tenantID, sourceID)
}

// publicCallbackRejected is the one answer to every public callback that
// fails authentication, whatever the reason, so the route is not an oracle.
func publicCallbackRejected(w http.ResponseWriter, r *http.Request) {
	httpx.WriteError(w, r, http.StatusUnauthorized, httpx.CodeUnauthorized, "callback signature is missing or invalid")
}

// receivePublicCallback is the provider-facing inbox route (ADR-017): no
// JWT; the source's signing secret authenticates the raw body, which then
// goes through the same path as receiveCallback.
func (s *Server) receivePublicCallback(w http.ResponseWriter, r *http.Request) {
	tenantID, err1 := uuid.Parse(r.PathValue("tenant_id"))
	sourceID, err2 := uuid.Parse(r.PathValue("source_id"))
	if err1 != nil || err2 != nil {
		publicCallbackRejected(w, r)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpx.MaxBodyBytes))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "request body exceeds the size limit or could not be read")
		return
	}
	err = s.svc.AuthenticateCallback(r.Context(), tenantID, sourceID,
		r.Header.Get("LedgerCore-Timestamp"), r.Header.Get("LedgerCore-Signature"), raw)
	if errors.Is(err, domain.ErrUnauthenticated) {
		publicCallbackRejected(w, r)
		return
	}
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	s.acceptCallback(w, r, tenantID, sourceID)
}

// rotateCallbackSecret returns a new signing secret once: 201 the first time,
// 200 on a rotation (the old secret verifies until previous_expires_at).
func (s *Server) rotateCallbackSecret(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	secret, created, prevExpiresAt, err := s.svc.RotateCallbackSecret(r.Context(), tenantID, sourceID)
	if errors.Is(err, keycrypt.ErrNoMasterKey) {
		httpx.WriteError(w, r, http.StatusServiceUnavailable, httpx.CodeServiceUnavailable, "callback secrets need LEDGERCORE_MASTER_KEY")
		return
	}
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	httpx.WriteJSON(w, status, map[string]any{
		"source_id": sourceID, "secret": secret, "previous_expires_at": prevExpiresAt,
	})
}

// acceptCallback decodes a canonical callback and puts it in the inbox.
func (s *Server) acceptCallback(w http.ResponseWriter, r *http.Request, tenantID, sourceID uuid.UUID) {
	var body struct {
		EventID    string          `json:"event_id"`
		EventType  string          `json:"event_type"`
		OccurredAt time.Time       `json:"occurred_at"`
		Data       json.RawMessage `json:"data"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	c, duplicate, err := s.svc.ReceiveCallback(r.Context(), tenantID, domain.Callback{
		SourceID: sourceID, EventID: body.EventID, EventType: body.EventType, OccurredAt: body.OccurredAt, Data: body.Data,
	})
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	status := http.StatusCreated
	if duplicate {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, toCallbackJSON(c))
}

func (s *Server) listCallbacks(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	sourceID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	page, ok := httpx.ParsePage(w, r)
	if !ok {
		return
	}
	items, err := s.svc.ListCallbacks(r.Context(), tenantID, sourceID, r.URL.Query().Get("status"), page.FetchLimit(), page.Cursor)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	items, next := httpx.Window(items, page.Limit, func(c domain.Callback) httpx.Cursor {
		return httpx.Cursor{CreatedAt: c.ReceivedAt, ID: c.ID}
	})
	resp := httpx.ListResponse[callbackJSON]{Data: make([]callbackJSON, 0, len(items)), NextCursor: next}
	for _, c := range items {
		resp.Data = append(resp.Data, toCallbackJSON(c))
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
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

type closeItemsJSON struct {
	Count            int        `json:"count"`
	OldestAt         *time.Time `json:"oldest_at"`
	OldestAgeSeconds *int64     `json:"oldest_age_seconds"`
}

func newCloseItemsJSON(n int, oldest *time.Time, now time.Time) closeItemsJSON {
	c := closeItemsJSON{Count: n, OldestAt: oldest}
	if oldest != nil {
		age := int64(now.Sub(*oldest) / time.Second)
		c.OldestAgeSeconds = &age
	}
	return c
}

type sourceCloseItemsJSON struct {
	SourceID              uuid.UUID      `json:"source_id"`
	SourceName            string         `json:"source_name"`
	UnmatchedRows         closeItemsJSON `json:"unmatched_rows"`
	OpenSettlementBatches closeItemsJSON `json:"open_settlement_batches"`
}

// closeChecklist is reconciliation's half of the period close checklist
// (6.19): per source, what is still open at as_of (the period end).
func (s *Server) closeChecklist(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenant(w, r)
	if !ok {
		return
	}
	asOf, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("as_of"))
	if err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "as_of query parameter is required (RFC 3339)")
		return
	}
	items, err := s.svc.CloseChecklist(r.Context(), tenantID, asOf)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	now := time.Now().UTC()
	out := make([]sourceCloseItemsJSON, 0, len(items))
	for _, c := range items {
		out = append(out, sourceCloseItemsJSON{SourceID: c.SourceID, SourceName: c.SourceName,
			UnmatchedRows:         newCloseItemsJSON(c.UnmatchedRows, c.OldestUnmatchedAt, now),
			OpenSettlementBatches: newCloseItemsJSON(c.OpenBatches, c.OldestOpenBatchAt, now)})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"as_of": asOf.UTC(), "generated_at": now, "clear": len(out) == 0, "data": out,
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
