// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/obs"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
)

// NewRouter assembles the full HTTP surface of ledger-core:
//   - /healthz (liveness) and /readyz (Postgres ping) outside auth,
//   - every /v1 route behind ident.RequireAuthConfig (JWT EdDSA against the
//     identity JWKS, validating iss + aud=ledger-core + bounded skew, or
//     X-Tenant-Id when auth is disabled in dev),
//   - each route additionally gated by a scope (LC-012 / R-006): read scope
//     for GETs, write scope for state changes, deny by default,
//   - request id, panic recovery and structured logging around everything.
func NewRouter(svc *app.Service, dbPing func(context.Context) error, jwksURL string, authDisabled bool) http.Handler {
	h := &handler{svc: svc}

	read := ident.RequireScope(ident.ScopeLedgerRead)
	writeScope := ident.RequireScope(ident.ScopeLedgerWrite)
	write := func(next http.Handler) http.Handler { return writeScope(stepUpGate(next)) }
	// post gates the routes that only book money; ledger:write implies it, so a
	// deposit-only key (ledger:post) cannot touch policies, accounts, periods,
	// freezes, reversals or approvals.
	postScope := ident.RequireScope(ident.ScopeLedgerPost)
	post := func(next http.Handler) http.Handler { return postScope(stepUpGate(next)) }

	api := http.NewServeMux()

	// Ledgers.
	api.Handle("POST /v1/ledgers", write(http.HandlerFunc(h.createLedger)))
	api.Handle("GET /v1/ledgers", read(http.HandlerFunc(h.listLedgers)))
	api.Handle("GET /v1/ledgers/{id}", read(http.HandlerFunc(h.getLedger)))
	api.Handle("PUT /v1/ledgers/{id}/metadata-policy", write(http.HandlerFunc(h.setMetadataPolicy)))
	api.Handle("PUT /v1/ledgers/{id}/fx-policy", write(http.HandlerFunc(h.setFXPolicy)))
	api.Handle("PUT /v1/ledgers/{id}/adjustment-policy", write(http.HandlerFunc(h.setAdjustmentPolicy)))
	api.Handle("PUT /v1/ledgers/{id}/custody-policy", write(http.HandlerFunc(h.setCustodyPolicy)))
	api.Handle("PUT /v1/ledgers/{id}/movement-policy", write(http.HandlerFunc(h.setMovementPolicy)))
	api.Handle("PUT /v1/ledgers/{id}/step-up-policy", write(http.HandlerFunc(h.setStepUpPolicy)))
	api.Handle("GET /v1/ledgers/{id}/provider-exposure", read(http.HandlerFunc(h.providerExposure)))
	api.Handle("GET /v1/ledgers/{id}/exposure-matrix", read(http.HandlerFunc(h.exposureMatrix)))
	api.Handle("GET /v1/ledgers/{id}/fx-position", read(http.HandlerFunc(h.fxPosition)))
	api.Handle("GET /v1/ledgers/{id}/coverage", read(http.HandlerFunc(h.coverage)))
	api.Handle("POST /v1/ledgers/{id}/coverage-snapshots", write(http.HandlerFunc(h.createCoverageSnapshot)))
	api.Handle("GET /v1/ledgers/{id}/coverage-snapshots", read(http.HandlerFunc(h.listCoverageSnapshots)))
	api.Handle("GET /v1/coverage-snapshots/{id}", read(http.HandlerFunc(h.getCoverageSnapshot)))

	// Accounts.
	api.Handle("POST /v1/accounts", write(http.HandlerFunc(h.createAccount)))
	api.Handle("GET /v1/accounts", read(http.HandlerFunc(h.listAccounts)))
	api.Handle("GET /v1/accounts/{id}", read(http.HandlerFunc(h.getAccount)))
	api.Handle("PATCH /v1/accounts/{id}", write(http.HandlerFunc(h.updateAccount)))
	api.Handle("POST /v1/accounts/{id}/freeze", write(h.changeFreeze((*app.Service).FreezeAccount)))
	api.Handle("POST /v1/accounts/{id}/unfreeze", write(h.changeFreeze((*app.Service).UnfreezeAccount)))
	api.Handle("POST /v1/accounts/{id}/close-holder", write(http.HandlerFunc(h.closeHolder)))
	api.Handle("GET /v1/ledgers/{id}/inactive-holders", read(http.HandlerFunc(h.inactiveHolders)))
	api.Handle("POST /v1/ledgers/{id}/holders", write(http.HandlerFunc(h.onboardHolder)))
	api.Handle("POST /v1/ledgers/{id}/providers", write(http.HandlerFunc(h.onboardProvider)))
	api.Handle("POST /v1/ledgers/{id}/providers/{provider}/freeze", write(h.changeProviderFreeze((*app.Service).FreezeProvider)))
	api.Handle("POST /v1/ledgers/{id}/providers/{provider}/unfreeze", write(h.changeProviderFreeze((*app.Service).UnfreezeProvider)))
	api.Handle("POST /v1/ledgers/{id}/providers/{provider}/holds", write(http.HandlerFunc(h.createProviderHold)))
	api.Handle("GET /v1/accounts/{id}/balances", read(http.HandlerFunc(h.getBalances)))
	api.Handle("GET /v1/accounts/{id}/entries", read(http.HandlerFunc(h.listEntries)))

	// Transactions.
	api.Handle("POST /v1/transactions", post(http.HandlerFunc(h.createTransaction)))
	api.Handle("GET /v1/transactions", read(http.HandlerFunc(h.listTransactions)))
	api.Handle("GET /v1/transactions/{id}", read(http.HandlerFunc(h.getTransaction)))
	api.Handle("POST /v1/transactions/{id}/post", post(http.HandlerFunc(h.postTransaction)))
	api.Handle("POST /v1/transactions/{id}/discard", write(http.HandlerFunc(h.discardTransaction)))
	api.Handle("POST /v1/transactions/{id}/reverse", write(http.HandlerFunc(h.reverseTransaction)))

	// Accounting periods.
	api.Handle("POST /v1/periods", write(http.HandlerFunc(h.createPeriod)))
	api.Handle("GET /v1/periods", read(http.HandlerFunc(h.listPeriods)))
	api.Handle("PATCH /v1/periods/{id}", write(http.HandlerFunc(h.transitionPeriod)))
	api.Handle("GET /v1/periods/{id}/close-checklist", read(http.HandlerFunc(h.periodChecklist)))

	// Adjustment requests (maker-checker): every adjustment goes through them.
	api.Handle("POST /v1/adjustment-requests", write(http.HandlerFunc(h.createAdjustmentRequest)))
	api.Handle("GET /v1/adjustment-requests", read(http.HandlerFunc(h.listAdjustmentRequests)))
	api.Handle("GET /v1/adjustment-requests/{id}", read(http.HandlerFunc(h.getAdjustmentRequest)))
	api.Handle("POST /v1/adjustment-requests/{id}/approve", write(http.HandlerFunc(h.approveAdjustmentRequest)))
	api.Handle("POST /v1/adjustment-requests/{id}/reject", write(h.closeAdjustmentRequest((*app.Service).RejectAdjustmentRequest)))
	api.Handle("POST /v1/adjustment-requests/{id}/cancel", write(h.closeAdjustmentRequest((*app.Service).CancelAdjustmentRequest)))
	api.Handle("POST /v1/adjustment-requests/{id}/execute", write(http.HandlerFunc(h.executeAdjustmentRequest)))

	// FX quotes and posting groups (ADR-013).
	api.Handle("POST /v1/fx-quotes", write(http.HandlerFunc(h.createFXQuote)))
	api.Handle("GET /v1/fx-quotes/{id}", read(http.HandlerFunc(h.getFXQuote)))
	api.Handle("POST /v1/posting-groups", post(http.HandlerFunc(h.createPostingGroup)))
	api.Handle("GET /v1/posting-groups/{id}", read(http.HandlerFunc(h.getPostingGroup)))
	// Posting group requests (maker-checker for large batches, 6.32).
	api.Handle("POST /v1/posting-group-requests", write(http.HandlerFunc(h.createPostingGroupRequest)))
	api.Handle("GET /v1/posting-group-requests/{id}", read(http.HandlerFunc(h.getPostingGroupRequest)))
	api.Handle("POST /v1/posting-group-requests/{id}/approve", write(http.HandlerFunc(h.approvePostingGroupRequest)))
	api.Handle("POST /v1/posting-group-requests/{id}/reject", write(h.closePostingGroupRequest((*app.Service).RejectPostingGroupRequest)))
	api.Handle("POST /v1/posting-group-requests/{id}/cancel", write(h.closePostingGroupRequest((*app.Service).CancelPostingGroupRequest)))
	api.Handle("POST /v1/posting-group-requests/{id}/execute", write(http.HandlerFunc(h.executePostingGroupRequest)))

	// Posting rules and the canonical events booked through them (ADR-014).
	api.Handle("POST /v1/posting-rules", write(http.HandlerFunc(h.createPostingRule)))
	api.Handle("GET /v1/posting-rules", read(http.HandlerFunc(h.listPostingRules)))
	api.Handle("GET /v1/posting-rules/{id}", read(http.HandlerFunc(h.getPostingRule)))
	api.Handle("POST /v1/posting-events", post(http.HandlerFunc(h.createPostingEvent)))
	api.Handle("GET /v1/posting-events/{id}", read(http.HandlerFunc(h.getPostingEvent)))

	// Transfers between ledgers (ADR-015): one transaction per ledger, correlated.
	api.Handle("POST /v1/ledger-transfers", write(http.HandlerFunc(h.createLedgerTransfer)))
	api.Handle("GET /v1/ledger-transfers/{id}", read(http.HandlerFunc(h.getLedgerTransfer)))
	api.Handle("POST /v1/ledger-transfers/{id}/reverse", write(http.HandlerFunc(h.reverseLedgerTransfer)))

	// Staged movements (ADR-019): one operation from open to a terminal status.
	api.Handle("POST /v1/movements", post(http.HandlerFunc(h.openMovement)))
	api.Handle("GET /v1/movements", read(http.HandlerFunc(h.listMovements)))
	api.Handle("GET /v1/movements/summary", read(http.HandlerFunc(h.summarizeMovements)))
	api.Handle("GET /v1/movements/{id}", read(http.HandlerFunc(h.getMovement)))
	api.Handle("POST /v1/movements/{id}/close", post(http.HandlerFunc(h.closeMovement)))

	// Holds.
	api.Handle("POST /v1/holds", post(http.HandlerFunc(h.createHold)))
	api.Handle("GET /v1/holds/{id}", read(http.HandlerFunc(h.getHold)))
	api.Handle("POST /v1/holds/{id}/capture", post(http.HandlerFunc(h.captureHold)))
	api.Handle("POST /v1/holds/{id}/release", post(http.HandlerFunc(h.releaseHold)))
	api.Handle("POST /v1/holds/{id}/extend", post(http.HandlerFunc(h.extendHold)))

	// Audit trail (hash chain, roadmap 6.35).
	api.Handle("GET /v1/audit-log", read(http.HandlerFunc(h.listAuditLog)))
	api.Handle("GET /v1/audit-log/verify", read(http.HandlerFunc(h.verifyAuditLog)))

	// Reports.
	api.Handle("GET /v1/trial-balance", read(http.HandlerFunc(h.trialBalance)))
	api.Handle("GET /v1/trial-balance/consolidated", read(http.HandlerFunc(h.consolidatedTrialBalance)))
	api.Handle("GET /v1/statements", read(http.HandlerFunc(h.statement)))
	api.Handle("GET /v1/provider-positions", read(http.HandlerFunc(h.providerPositions)))

	// Query parameters are as strict as bodies: anything a route does not list
	// here is a 400 validation_failed (a route absent from the map takes none).
	strict := httpx.StrictQuery(api, map[string][]string{
		"GET /v1/audit-log":                       {"from", "to", "action", "resource_type", "resource_id", "limit", "cursor"},
		"GET /v1/ledgers":                         httpx.WithPage(),
		"GET /v1/ledgers/{id}/coverage":           {"as_of"},
		"GET /v1/ledgers/{id}/fx-position":        {"reporting_asset", "quote_id"},
		"GET /v1/ledgers/{id}/provider-exposure":  {"as_of"},
		"GET /v1/ledgers/{id}/exposure-matrix":    {"as_of"},
		"GET /v1/ledgers/{id}/coverage-snapshots": httpx.WithPage(),
		"GET /v1/accounts":                        httpx.WithPage("ledger_id", "type"),
		"GET /v1/accounts/{id}/entries":           httpx.WithPage("asset", "metadata_key", "metadata_value"),
		"GET /v1/transactions":                    httpx.WithPage("ledger_id", "status", "account_id", "metadata_key", "metadata_value"),
		"GET /v1/periods":                         httpx.WithPage("ledger_id"),
		"GET /v1/adjustment-requests":             httpx.WithPage("ledger_id", "status"),
		"GET /v1/posting-rules":                   httpx.WithPage("ledger_id", "event_type"),
		"GET /v1/movements":                       httpx.WithPage("ledger_id", "status", "type", "reference", "opened_before", "opened_after"),
		"GET /v1/movements/summary":               {"ledger_id", "from", "to"},
		"GET /v1/trial-balance":                   {"ledger_id", "from", "as_of"},
		"GET /v1/trial-balance/consolidated":      {"ledger_id", "from", "as_of"},
		"GET /v1/provider-positions":              {"ledger_id"},
		"GET /v1/statements":                      httpx.WithPage("account_id", "from", "to", "metadata_key", "metadata_value"),
	})

	auth := ident.RequireAuthConfig(ident.AuthConfig{
		JWKSURL:          jwksURL,
		AuthDisabled:     authDisabled,
		ExpectedIssuer:   ident.DefaultIssuer,
		ExpectedAudience: ident.AudienceLedgerCore,
	})

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	root.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := dbPing(ctx); err != nil {
			httpx.WriteError(w, r, http.StatusServiceUnavailable, httpx.CodeServiceUnavailable, "database is unreachable")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	root.Handle("/v1/", auth(obs.Route(strict)))

	var handler http.Handler = root
	// CORS must wrap the auth middleware: browser preflights (OPTIONS) carry
	// no Authorization header and would otherwise die with 401 before the
	// CORS handler could answer them. The console is a cross-origin browser
	// client in every deployment.
	handler = httpx.CORS(handler)
	return httpx.SecurityHeaders(httpx.RequestID(httpx.Recover(httpx.Logger(handler))))
}
