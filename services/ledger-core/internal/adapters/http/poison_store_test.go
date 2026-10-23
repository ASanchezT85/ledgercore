// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// errPoison looks like what a database driver puts in an error: SQL, schema
// names and a driver prefix. None of it may ever reach a response body (7.10).
var errPoison = errors.New(`ERROR: relation "ledger.accounts" does not exist (SQLSTATE 42P01) SELECT secret_column FROM ledger.accounts`)

// poisonStore fails every call with errPoison. Generated from fakeStore: when
// app.Store grows a method, add it to both (the compiler says which).
type poisonStore struct{}

func (poisonStore) CreateLedger(context.Context, domain.Ledger) error { return errPoison }
func (poisonStore) GetLedger(context.Context, uuid.UUID, uuid.UUID) (r0 domain.Ledger, err error) {
	return r0, errPoison
}
func (poisonStore) ListLedgers(context.Context, uuid.UUID, app.Page) (r0 []domain.Ledger, err error) {
	return r0, errPoison
}
func (poisonStore) CreateAccount(_ context.Context, a domain.Account) (r0 domain.Account, err error) {
	return r0, errPoison
}
func (poisonStore) GetAccount(context.Context, uuid.UUID, uuid.UUID) (r0 domain.Account, err error) {
	return r0, errPoison
}
func (poisonStore) ListAccounts(context.Context, uuid.UUID, app.AccountFilter, app.Page) (r0 []domain.Account, err error) {
	return r0, errPoison
}
func (poisonStore) UpdateAccount(context.Context, uuid.UUID, uuid.UUID, domain.AccountUpdate, time.Time) (r0 domain.Account, err error) {
	return r0, errPoison
}
func (poisonStore) FreezeSubtree(context.Context, uuid.UUID, uuid.UUID, domain.FreezeChange, time.Time) (r0 []domain.Account, err error) {
	return r0, errPoison
}
func (poisonStore) ProviderCustody(context.Context, uuid.UUID, uuid.UUID, string) (r0 domain.Account, err error) {
	return r0, errPoison
}
func (poisonStore) OnboardAccounts(context.Context, uuid.UUID, uuid.UUID, []domain.Account) (r0 []app.OnboardedAccount, err error) {
	return r0, errPoison
}
func (poisonStore) SweepHolder(context.Context, uuid.UUID, uuid.UUID, domain.FreezeChange, time.Time) (r0 app.DormantSweep, err error) {
	return r0, errPoison
}
func (poisonStore) InactiveHolders(context.Context, uuid.UUID, uuid.UUID, time.Time, int) (r0 []app.InactiveHolder, err error) {
	return r0, errPoison
}
func (poisonStore) FreezeProvider(context.Context, uuid.UUID, uuid.UUID, string, domain.FreezeChange, time.Time) (r0 []domain.Account, err error) {
	return r0, errPoison
}
func (poisonStore) GetBalances(context.Context, uuid.UUID, uuid.UUID) (r0 domain.Account, r1 []domain.Balance, err error) {
	return r0, r1, errPoison
}
func (poisonStore) ListEntries(context.Context, uuid.UUID, uuid.UUID, string, *app.MetadataMatch, app.Page) (r0 []domain.Entry, err error) {
	return r0, errPoison
}
func (poisonStore) CreateTransaction(context.Context, domain.Transaction) (r0 domain.Transaction, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) GetTransaction(context.Context, uuid.UUID, uuid.UUID) (r0 domain.Transaction, err error) {
	return r0, errPoison
}
func (poisonStore) ListTransactions(context.Context, uuid.UUID, app.TransactionFilter, app.Page) (r0 []domain.Transaction, err error) {
	return r0, errPoison
}
func (poisonStore) PostTransaction(context.Context, uuid.UUID, uuid.UUID, time.Time) (r0 domain.Transaction, err error) {
	return r0, errPoison
}
func (poisonStore) DiscardTransaction(context.Context, uuid.UUID, uuid.UUID, time.Time) (r0 domain.Transaction, err error) {
	return r0, errPoison
}
func (poisonStore) ReverseTransaction(context.Context, uuid.UUID, uuid.UUID, string, string, string, map[string]string, *domain.MovementRef, domain.ReversalScope, time.Time) (r0 domain.Transaction, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) CreateHold(context.Context, domain.Hold) (r0 domain.Hold, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) CaptureHold(context.Context, uuid.UUID, uuid.UUID, *money.Amount, *uuid.UUID, *domain.MovementRef, time.Time) (r0 domain.Hold, err error) {
	return r0, errPoison
}
func (poisonStore) ReleaseHold(context.Context, uuid.UUID, uuid.UUID, *domain.MovementRef, time.Time) (r0 domain.Hold, err error) {
	return r0, errPoison
}
func (poisonStore) ExtendHold(context.Context, uuid.UUID, uuid.UUID, time.Time, time.Time) (r0 domain.Hold, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) CreatePostingGroupRequest(context.Context, domain.PostingGroupRequest, domain.PostingGroup) (r0 domain.PostingGroupRequest, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) GetPostingGroupRequest(context.Context, uuid.UUID, uuid.UUID) (r0 domain.PostingGroupRequest, err error) {
	return r0, errPoison
}
func (poisonStore) ApprovePostingGroupRequest(context.Context, uuid.UUID, uuid.UUID, string, []byte, time.Time) (r0 domain.PostingGroupRequest, err error) {
	return r0, errPoison
}
func (poisonStore) ClosePostingGroupRequest(context.Context, uuid.UUID, uuid.UUID, domain.AdjustmentStatus, time.Time) (r0 domain.PostingGroupRequest, err error) {
	return r0, errPoison
}
func (poisonStore) ExecutePostingGroupRequest(context.Context, uuid.UUID, uuid.UUID, time.Time, func([]byte, time.Time) (domain.PostingGroup, error)) (r0 domain.PostingGroup, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) GetHold(context.Context, uuid.UUID, uuid.UUID) (r0 domain.Hold, err error) {
	return r0, errPoison
}
func (poisonStore) ProviderLedgers(context.Context) (r0 []app.LedgerRef, err error) {
	return r0, errPoison
}
func (poisonStore) PublishBackingBreaks(context.Context, uuid.UUID, uuid.UUID, []domain.BackingBreak, time.Time) error {
	return errPoison
}
func (poisonStore) DueHolds(context.Context, time.Time, int) (r0 []app.HoldRef, err error) {
	return r0, errPoison
}
func (poisonStore) ExpireHold(context.Context, uuid.UUID, uuid.UUID, time.Time) (r0 bool, err error) {
	return r0, errPoison
}
func (poisonStore) DueStaleMovements(context.Context, time.Time, int) (r0 []app.MovementRef, err error) {
	return r0, errPoison
}
func (poisonStore) MarkMovementStale(context.Context, uuid.UUID, uuid.UUID, time.Time) (r0 bool, err error) {
	return r0, errPoison
}
func (poisonStore) SetStepUpPolicy(context.Context, uuid.UUID, uuid.UUID, domain.StepUpThresholds) (r0 domain.Ledger, err error) {
	return r0, errPoison
}
func (poisonStore) SetMovementPolicy(context.Context, uuid.UUID, uuid.UUID, time.Duration) (r0 domain.Ledger, err error) {
	return r0, errPoison
}
func (poisonStore) TrialBalance(context.Context, uuid.UUID, uuid.UUID, *time.Time, *time.Time) (r0 domain.TrialBalance, err error) {
	return r0, errPoison
}
func (poisonStore) Statement(context.Context, uuid.UUID, uuid.UUID, time.Time, time.Time, *app.MetadataMatch, app.Page) (r0 domain.Statement, err error) {
	return r0, errPoison
}
func (poisonStore) FXConversionNets(context.Context, uuid.UUID, uuid.UUID) (r0 []domain.AssetNet, err error) {
	return r0, errPoison
}
func (poisonStore) IntercompanyDueAccounts(context.Context, uuid.UUID) (r0 []uuid.UUID, err error) {
	return r0, errPoison
}
func (poisonStore) ProviderAccountBalances(context.Context, uuid.UUID, uuid.UUID) (r0 []domain.ProviderAccountBalance, err error) {
	return r0, errPoison
}
func (poisonStore) VerifyBalances(context.Context, uuid.UUID, uuid.UUID) (r0 []domain.BalanceDiscrepancy, err error) {
	return r0, errPoison
}
func (poisonStore) CreatePeriod(_ context.Context, p domain.AccountingPeriod) (r0 domain.AccountingPeriod, err error) {
	return r0, errPoison
}
func (poisonStore) ListPeriods(context.Context, uuid.UUID, uuid.UUID, app.Page) (r0 []domain.AccountingPeriod, err error) {
	return r0, errPoison
}
func (poisonStore) TransitionPeriod(context.Context, uuid.UUID, uuid.UUID, domain.PeriodTransition, time.Time) (r0 domain.AccountingPeriod, r1 *domain.PeriodChecklist, err error) {
	return r0, r1, errPoison
}
func (poisonStore) PeriodChecklist(context.Context, uuid.UUID, uuid.UUID, time.Time) (r0 domain.PeriodChecklist, err error) {
	return r0, errPoison
}
func (poisonStore) SetMetadataPolicy(context.Context, uuid.UUID, uuid.UUID, domain.MetadataPolicy) (r0 domain.Ledger, err error) {
	return r0, errPoison
}
func (poisonStore) SetAdjustmentPolicy(context.Context, uuid.UUID, uuid.UUID, bool) (r0 domain.Ledger, err error) {
	return r0, errPoison
}
func (poisonStore) SetFXPolicy(context.Context, uuid.UUID, uuid.UUID, bool) (r0 domain.Ledger, err error) {
	return r0, errPoison
}
func (poisonStore) SetLossAllocation(context.Context, uuid.UUID, uuid.UUID, domain.LossAllocation) (r0 domain.Ledger, err error) {
	return r0, errPoison
}
func (poisonStore) ProviderExposureData(context.Context, uuid.UUID, uuid.UUID, *time.Time) (r0 domain.Ledger, r1 []domain.ExposureAccount, err error) {
	return r0, r1, errPoison
}
func (poisonStore) ProviderTrace(context.Context, uuid.UUID, uuid.UUID, *time.Time) (r0 map[uuid.UUID]domain.TraceAccount, r1 []domain.TracePosting, err error) {
	return r0, r1, errPoison
}
func (poisonStore) Coverage(context.Context, uuid.UUID, uuid.UUID, *time.Time) (r0 []domain.CoverageRow, err error) {
	return r0, errPoison
}
func (poisonStore) CreateCoverageSnapshot(context.Context, uuid.UUID, uuid.UUID, time.Time, time.Time) (r0 domain.CoverageSnapshot, err error) {
	return r0, errPoison
}
func (poisonStore) GetCoverageSnapshot(context.Context, uuid.UUID, uuid.UUID) (r0 domain.CoverageSnapshot, err error) {
	return r0, errPoison
}
func (poisonStore) ListAuditLog(context.Context, uuid.UUID, audit.Filter) (r0 []audit.Entry, err error) {
	return r0, errPoison
}
func (poisonStore) VerifyAuditChain(context.Context, uuid.UUID) (r0 audit.Head, r1 []audit.Break, err error) {
	return r0, r1, errPoison
}
func (poisonStore) ListCoverageSnapshots(context.Context, uuid.UUID, uuid.UUID, app.Page) (r0 []domain.CoverageSnapshot, err error) {
	return r0, errPoison
}
func (poisonStore) CreateAdjustmentRequest(_ context.Context, r domain.AdjustmentRequest) (r0 domain.AdjustmentRequest, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) GetAdjustmentRequest(context.Context, uuid.UUID, uuid.UUID) (r0 domain.AdjustmentRequest, err error) {
	return r0, errPoison
}
func (poisonStore) ListAdjustmentRequests(context.Context, uuid.UUID, uuid.UUID, *domain.AdjustmentStatus, app.Page) (r0 []domain.AdjustmentRequest, err error) {
	return r0, errPoison
}
func (poisonStore) ApproveAdjustmentRequest(context.Context, uuid.UUID, uuid.UUID, string, []byte, time.Time) (r0 domain.AdjustmentRequest, err error) {
	return r0, errPoison
}
func (poisonStore) CloseAdjustmentRequest(context.Context, uuid.UUID, uuid.UUID, domain.AdjustmentStatus, time.Time) (r0 domain.AdjustmentRequest, err error) {
	return r0, errPoison
}
func (poisonStore) ExecuteAdjustmentRequest(context.Context, uuid.UUID, uuid.UUID, time.Time) (r0 domain.Transaction, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) CreateFXQuote(_ context.Context, q domain.FXQuote) (r0 domain.FXQuote, err error) {
	return r0, errPoison
}
func (poisonStore) GetFXQuote(context.Context, uuid.UUID, uuid.UUID) (r0 domain.FXQuote, err error) {
	return r0, errPoison
}
func (poisonStore) CreatePostingGroup(_ context.Context, g domain.PostingGroup) (r0 domain.PostingGroup, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) GetPostingGroup(context.Context, uuid.UUID, uuid.UUID) (r0 domain.PostingGroup, err error) {
	return r0, errPoison
}
func (poisonStore) CreatePostingRule(_ context.Context, r domain.PostingRule) (r0 domain.PostingRule, err error) {
	return r0, errPoison
}
func (poisonStore) GetPostingRule(context.Context, uuid.UUID, uuid.UUID) (r0 domain.PostingRule, err error) {
	return r0, errPoison
}
func (poisonStore) ListPostingRules(context.Context, uuid.UUID, uuid.UUID, string, app.Page) (r0 []domain.PostingRule, err error) {
	return r0, errPoison
}
func (poisonStore) BookPostingEvent(_ context.Context, ev domain.PostingEvent, _ int, t domain.Transaction) (r0 domain.PostingEvent, r1 domain.Transaction, r2 bool, err error) {
	return r0, r1, r2, errPoison
}
func (poisonStore) GetPostingEvent(context.Context, uuid.UUID, uuid.UUID) (r0 domain.PostingEvent, r1 domain.Transaction, err error) {
	return r0, r1, errPoison
}
func (poisonStore) CreateLedgerTransfer(_ context.Context, t domain.LedgerTransfer) (r0 domain.LedgerTransfer, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) ReverseLedgerTransfer(context.Context, uuid.UUID, uuid.UUID, string, string, string, map[string]string, *money.Amount, time.Time) (r0 domain.LedgerTransferReversal, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) IntercompanyTenants(context.Context) (r0 []uuid.UUID, err error) {
	return r0, errPoison
}
func (poisonStore) CheckIntercompany(context.Context, uuid.UUID, time.Time) (r0 []domain.IntercompanyBreak, err error) {
	return r0, errPoison
}
func (poisonStore) GetLedgerTransfer(context.Context, uuid.UUID, uuid.UUID) (r0 domain.LedgerTransfer, err error) {
	return r0, errPoison
}
func (poisonStore) OpenMovement(_ context.Context, m domain.Movement) (r0 domain.Movement, r1 bool, err error) {
	return r0, r1, errPoison
}
func (poisonStore) GetMovement(context.Context, uuid.UUID, uuid.UUID) (r0 domain.Movement, err error) {
	return r0, errPoison
}
func (poisonStore) ListMovements(context.Context, uuid.UUID, app.MovementFilter, app.Page) (r0 []domain.Movement, err error) {
	return r0, errPoison
}
func (poisonStore) SummarizeMovements(context.Context, uuid.UUID, *uuid.UUID, *time.Time, *time.Time) (r0 []domain.MovementSummaryRow, err error) {
	return r0, errPoison
}
func (poisonStore) CloseMovement(context.Context, uuid.UUID, uuid.UUID, domain.MovementStatus, time.Time) (r0 domain.Movement, err error) {
	return r0, errPoison
}

// TestNoInternalDetailsInErrors drives every read route over a store that
// fails with a driver-looking error and checks that the response is the
// opaque 500 and nothing else leaks (SQL, schema names, stack traces).
func TestNoInternalDetailsInErrors(t *testing.T) {
	handler, mint := newAuthzHarnessWith(t, poisonStore{})
	tok := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, ident.DefaultAudiences())
	id := uuid.NewString()
	paths := []string{
		"/v1/ledgers", "/v1/ledgers/" + id, "/v1/ledgers/" + id + "/coverage",
		"/v1/ledgers/" + id + "/provider-exposure", "/v1/ledgers/" + id + "/exposure-matrix", "/v1/ledgers/" + id + "/fx-position",
		"/v1/ledgers/" + id + "/coverage-snapshots", "/v1/coverage-snapshots/" + id,
		"/v1/accounts", "/v1/accounts/" + id, "/v1/accounts/" + id + "/balances", "/v1/accounts/" + id + "/entries",
		"/v1/transactions", "/v1/transactions/" + id, "/v1/periods", "/v1/adjustment-requests",
		"/v1/adjustment-requests/" + id, "/v1/fx-quotes/" + id, "/v1/posting-groups/" + id, "/v1/posting-group-requests/" + id,
		"/v1/posting-rules", "/v1/posting-rules/" + id, "/v1/posting-events/" + id, "/v1/ledger-transfers/" + id,
		"/v1/movements", "/v1/movements/" + id, "/v1/holds/" + id,
		"/v1/trial-balance?ledger_id=" + id, "/v1/statements?account_id=" + id, "/v1/provider-positions?ledger_id=" + id,
	}
	for _, p := range paths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		body := rec.Body.String()
		for _, leak := range []string{"SQLSTATE", "SELECT", "ledger.accounts", "secret_column", "goroutine ", ".go:"} {
			if strings.Contains(body, leak) {
				t.Errorf("GET %s leaked %q: %s", p, leak, body)
			}
		}
		if rec.Code != http.StatusInternalServerError && rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 500 (or 400 for a rejected query)", p, rec.Code)
		}
	}
}

func TestWriteErrUnknownIsOpaque(t *testing.T) {
	rec := httptest.NewRecorder()
	writeErr(rec, httptest.NewRequest(http.MethodGet, "/", nil), errPoison)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "SQLSTATE") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}
