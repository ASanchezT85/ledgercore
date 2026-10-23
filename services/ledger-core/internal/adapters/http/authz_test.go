// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

// R-006 / R-007 authorization tests for the ledger-core HTTP surface.
//
// These exercise the real middleware stack (ident.RequireAuthConfig with the
// ledger-core audience + ident.RequireScope) end to end against a locally
// served JWKS, with a no-op app.Store so no database is required. They prove:
//   - a token without ledger scopes is 403 on read routes (deny by default),
//   - a read-only token is 403 on write routes,
//   - a token minted for a different audience is 401,
//   - a correctly scoped token clears auth (neither 401 nor 403),
//   - no token is 401.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// fakeStore satisfies app.Store with zero-value/no-op behavior. The negative
// authz cases (401/403) are rejected by the middleware before any handler
// runs, so the store is never touched there; the positive case only needs the
// call not to be 401/403.
type fakeStore struct{}

func (fakeStore) CreateLedger(context.Context, domain.Ledger) error { return nil }
func (fakeStore) GetLedger(context.Context, uuid.UUID, uuid.UUID) (domain.Ledger, error) {
	return domain.Ledger{}, nil
}
func (fakeStore) ListLedgers(context.Context, uuid.UUID, app.Page) ([]domain.Ledger, error) {
	return nil, nil
}
func (fakeStore) CreateAccount(_ context.Context, a domain.Account) (domain.Account, error) {
	return a, nil
}
func (fakeStore) GetAccount(context.Context, uuid.UUID, uuid.UUID) (domain.Account, error) {
	return domain.Account{}, nil
}
func (fakeStore) ListAccounts(context.Context, uuid.UUID, app.AccountFilter, app.Page) ([]domain.Account, error) {
	return nil, nil
}
func (fakeStore) UpdateAccount(context.Context, uuid.UUID, uuid.UUID, domain.AccountUpdate, time.Time) (domain.Account, error) {
	return domain.Account{}, nil
}
func (fakeStore) FreezeSubtree(context.Context, uuid.UUID, uuid.UUID, domain.FreezeChange, time.Time) ([]domain.Account, error) {
	return nil, nil
}
func (fakeStore) ProviderCustody(context.Context, uuid.UUID, uuid.UUID, string) (domain.Account, error) {
	return domain.Account{}, nil
}
func (fakeStore) OnboardAccounts(context.Context, uuid.UUID, uuid.UUID, []domain.Account) ([]app.OnboardedAccount, error) {
	return nil, nil
}
func (fakeStore) SweepHolder(context.Context, uuid.UUID, uuid.UUID, domain.FreezeChange, time.Time) (app.DormantSweep, error) {
	return app.DormantSweep{}, nil
}
func (fakeStore) InactiveHolders(context.Context, uuid.UUID, uuid.UUID, time.Time, int) ([]app.InactiveHolder, error) {
	return nil, nil
}
func (fakeStore) FreezeProvider(context.Context, uuid.UUID, uuid.UUID, string, domain.FreezeChange, time.Time) ([]domain.Account, error) {
	return nil, nil
}
func (fakeStore) GetBalances(context.Context, uuid.UUID, uuid.UUID) (domain.Account, []domain.Balance, error) {
	return domain.Account{}, nil, nil
}
func (fakeStore) ListEntries(context.Context, uuid.UUID, uuid.UUID, string, *app.MetadataMatch, app.Page) ([]domain.Entry, error) {
	return nil, nil
}
func (fakeStore) CreateTransaction(context.Context, domain.Transaction) (domain.Transaction, bool, error) {
	return domain.Transaction{}, false, nil
}
func (fakeStore) GetTransaction(context.Context, uuid.UUID, uuid.UUID) (domain.Transaction, error) {
	return domain.Transaction{}, nil
}
func (fakeStore) ListTransactions(context.Context, uuid.UUID, app.TransactionFilter, app.Page) ([]domain.Transaction, error) {
	return nil, nil
}
func (fakeStore) PostTransaction(context.Context, uuid.UUID, uuid.UUID, time.Time) (domain.Transaction, error) {
	return domain.Transaction{}, nil
}
func (fakeStore) DiscardTransaction(context.Context, uuid.UUID, uuid.UUID, time.Time) (domain.Transaction, error) {
	return domain.Transaction{}, nil
}
func (fakeStore) ReverseTransaction(context.Context, uuid.UUID, uuid.UUID, string, string, string, map[string]string, *domain.MovementRef, domain.ReversalScope, time.Time) (domain.Transaction, bool, error) {
	return domain.Transaction{}, false, nil
}
func (fakeStore) CreateHold(context.Context, domain.Hold) (domain.Hold, bool, error) {
	return domain.Hold{}, false, nil
}
func (fakeStore) CaptureHold(context.Context, uuid.UUID, uuid.UUID, *money.Amount, *uuid.UUID, *domain.MovementRef, time.Time) (domain.Hold, error) {
	return domain.Hold{}, nil
}
func (fakeStore) ReleaseHold(context.Context, uuid.UUID, uuid.UUID, *domain.MovementRef, time.Time) (domain.Hold, error) {
	return domain.Hold{}, nil
}
func (fakeStore) GetHold(context.Context, uuid.UUID, uuid.UUID) (domain.Hold, error) {
	return domain.Hold{}, nil
}
func (fakeStore) ExtendHold(context.Context, uuid.UUID, uuid.UUID, time.Time, time.Time) (domain.Hold, bool, error) {
	return domain.Hold{}, false, nil
}
func (fakeStore) CreatePostingGroupRequest(context.Context, domain.PostingGroupRequest, domain.PostingGroup) (domain.PostingGroupRequest, bool, error) {
	return domain.PostingGroupRequest{}, false, nil
}
func (fakeStore) GetPostingGroupRequest(context.Context, uuid.UUID, uuid.UUID) (domain.PostingGroupRequest, error) {
	return domain.PostingGroupRequest{}, nil
}
func (fakeStore) ApprovePostingGroupRequest(context.Context, uuid.UUID, uuid.UUID, string, []byte, time.Time) (domain.PostingGroupRequest, error) {
	return domain.PostingGroupRequest{}, nil
}
func (fakeStore) ClosePostingGroupRequest(context.Context, uuid.UUID, uuid.UUID, domain.AdjustmentStatus, time.Time) (domain.PostingGroupRequest, error) {
	return domain.PostingGroupRequest{}, nil
}
func (fakeStore) ExecutePostingGroupRequest(context.Context, uuid.UUID, uuid.UUID, time.Time, func([]byte, time.Time) (domain.PostingGroup, error)) (domain.PostingGroup, bool, error) {
	return domain.PostingGroup{}, false, nil
}
func (fakeStore) ProviderLedgers(context.Context) ([]app.LedgerRef, error) { return nil, nil }
func (fakeStore) PublishBackingBreaks(context.Context, uuid.UUID, uuid.UUID, []domain.BackingBreak, time.Time) error {
	return nil
}
func (fakeStore) DueHolds(context.Context, time.Time, int) ([]app.HoldRef, error) { return nil, nil }
func (fakeStore) ExpireHold(context.Context, uuid.UUID, uuid.UUID, time.Time) (bool, error) {
	return false, nil
}
func (fakeStore) DueStaleMovements(context.Context, time.Time, int) ([]app.MovementRef, error) {
	return nil, nil
}
func (fakeStore) MarkMovementStale(context.Context, uuid.UUID, uuid.UUID, time.Time) (bool, error) {
	return false, nil
}
func (fakeStore) SetStepUpPolicy(context.Context, uuid.UUID, uuid.UUID, domain.StepUpThresholds) (domain.Ledger, error) {
	return domain.Ledger{}, nil
}
func (fakeStore) SetMovementPolicy(context.Context, uuid.UUID, uuid.UUID, time.Duration) (domain.Ledger, error) {
	return domain.Ledger{}, nil
}
func (fakeStore) TrialBalance(context.Context, uuid.UUID, uuid.UUID, *time.Time, *time.Time) (domain.TrialBalance, error) {
	return domain.TrialBalance{}, nil
}
func (fakeStore) Statement(context.Context, uuid.UUID, uuid.UUID, time.Time, time.Time, *app.MetadataMatch, app.Page) (domain.Statement, error) {
	return domain.Statement{}, nil
}
func (fakeStore) FXConversionNets(context.Context, uuid.UUID, uuid.UUID) ([]domain.AssetNet, error) {
	return nil, nil
}
func (fakeStore) IntercompanyDueAccounts(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}
func (fakeStore) ProviderAccountBalances(context.Context, uuid.UUID, uuid.UUID) ([]domain.ProviderAccountBalance, error) {
	return nil, nil
}
func (fakeStore) VerifyBalances(context.Context, uuid.UUID, uuid.UUID) ([]domain.BalanceDiscrepancy, error) {
	return nil, nil
}
func (fakeStore) CreatePeriod(_ context.Context, p domain.AccountingPeriod) (domain.AccountingPeriod, error) {
	return p, nil
}
func (fakeStore) ListPeriods(context.Context, uuid.UUID, uuid.UUID, app.Page) ([]domain.AccountingPeriod, error) {
	return nil, nil
}
func (fakeStore) TransitionPeriod(context.Context, uuid.UUID, uuid.UUID, domain.PeriodTransition, time.Time) (domain.AccountingPeriod, *domain.PeriodChecklist, error) {
	return domain.AccountingPeriod{}, nil, nil
}
func (fakeStore) PeriodChecklist(context.Context, uuid.UUID, uuid.UUID, time.Time) (domain.PeriodChecklist, error) {
	return domain.PeriodChecklist{}, nil
}
func (fakeStore) SetMetadataPolicy(context.Context, uuid.UUID, uuid.UUID, domain.MetadataPolicy) (domain.Ledger, error) {
	return domain.Ledger{}, nil
}
func (fakeStore) SetAdjustmentPolicy(context.Context, uuid.UUID, uuid.UUID, bool) (domain.Ledger, error) {
	return domain.Ledger{}, nil
}
func (fakeStore) SetFXPolicy(context.Context, uuid.UUID, uuid.UUID, bool) (domain.Ledger, error) {
	return domain.Ledger{}, nil
}
func (fakeStore) SetLossAllocation(context.Context, uuid.UUID, uuid.UUID, domain.LossAllocation) (domain.Ledger, error) {
	return domain.Ledger{}, nil
}
func (fakeStore) ProviderExposureData(context.Context, uuid.UUID, uuid.UUID, *time.Time) (domain.Ledger, []domain.ExposureAccount, error) {
	return domain.Ledger{}, nil, nil
}
func (fakeStore) ProviderTrace(context.Context, uuid.UUID, uuid.UUID, *time.Time) (map[uuid.UUID]domain.TraceAccount, []domain.TracePosting, error) {
	return nil, nil, nil
}
func (fakeStore) Coverage(context.Context, uuid.UUID, uuid.UUID, *time.Time) ([]domain.CoverageRow, error) {
	return nil, nil
}
func (fakeStore) CreateCoverageSnapshot(context.Context, uuid.UUID, uuid.UUID, time.Time, time.Time) (domain.CoverageSnapshot, error) {
	return domain.CoverageSnapshot{}, nil
}
func (fakeStore) GetCoverageSnapshot(context.Context, uuid.UUID, uuid.UUID) (domain.CoverageSnapshot, error) {
	return domain.CoverageSnapshot{}, nil
}
func (fakeStore) ListAuditLog(context.Context, uuid.UUID, audit.Filter) ([]audit.Entry, error) {
	return nil, nil
}
func (fakeStore) VerifyAuditChain(context.Context, uuid.UUID) (audit.Head, []audit.Break, error) {
	return audit.Head{}, nil, nil
}
func (fakeStore) ListCoverageSnapshots(context.Context, uuid.UUID, uuid.UUID, app.Page) ([]domain.CoverageSnapshot, error) {
	return nil, nil
}
func (fakeStore) CreateAdjustmentRequest(_ context.Context, r domain.AdjustmentRequest) (domain.AdjustmentRequest, bool, error) {
	return r, false, nil
}
func (fakeStore) GetAdjustmentRequest(context.Context, uuid.UUID, uuid.UUID) (domain.AdjustmentRequest, error) {
	return domain.AdjustmentRequest{}, nil
}
func (fakeStore) ListAdjustmentRequests(context.Context, uuid.UUID, uuid.UUID, *domain.AdjustmentStatus, app.Page) ([]domain.AdjustmentRequest, error) {
	return nil, nil
}
func (fakeStore) ApproveAdjustmentRequest(context.Context, uuid.UUID, uuid.UUID, string, []byte, time.Time) (domain.AdjustmentRequest, error) {
	return domain.AdjustmentRequest{}, nil
}
func (fakeStore) CloseAdjustmentRequest(context.Context, uuid.UUID, uuid.UUID, domain.AdjustmentStatus, time.Time) (domain.AdjustmentRequest, error) {
	return domain.AdjustmentRequest{}, nil
}
func (fakeStore) ExecuteAdjustmentRequest(context.Context, uuid.UUID, uuid.UUID, time.Time) (domain.Transaction, bool, error) {
	return domain.Transaction{}, false, nil
}
func (fakeStore) CreateFXQuote(_ context.Context, q domain.FXQuote) (domain.FXQuote, error) {
	return q, nil
}
func (fakeStore) GetFXQuote(context.Context, uuid.UUID, uuid.UUID) (domain.FXQuote, error) {
	return domain.FXQuote{}, nil
}
func (fakeStore) CreatePostingGroup(_ context.Context, g domain.PostingGroup) (domain.PostingGroup, bool, error) {
	return g, false, nil
}
func (fakeStore) GetPostingGroup(context.Context, uuid.UUID, uuid.UUID) (domain.PostingGroup, error) {
	return domain.PostingGroup{}, nil
}
func (fakeStore) CreatePostingRule(_ context.Context, r domain.PostingRule) (domain.PostingRule, error) {
	return r, nil
}
func (fakeStore) GetPostingRule(context.Context, uuid.UUID, uuid.UUID) (domain.PostingRule, error) {
	return domain.PostingRule{}, nil
}
func (fakeStore) ListPostingRules(context.Context, uuid.UUID, uuid.UUID, string, app.Page) ([]domain.PostingRule, error) {
	return nil, nil
}
func (fakeStore) BookPostingEvent(_ context.Context, ev domain.PostingEvent, _ int, t domain.Transaction) (domain.PostingEvent, domain.Transaction, bool, error) {
	return ev, t, false, nil
}
func (fakeStore) GetPostingEvent(context.Context, uuid.UUID, uuid.UUID) (domain.PostingEvent, domain.Transaction, error) {
	return domain.PostingEvent{}, domain.Transaction{}, nil
}
func (fakeStore) CreateLedgerTransfer(_ context.Context, t domain.LedgerTransfer) (domain.LedgerTransfer, bool, error) {
	return t, false, nil
}
func (fakeStore) ReverseLedgerTransfer(context.Context, uuid.UUID, uuid.UUID, string, string, string, map[string]string, *money.Amount, time.Time) (domain.LedgerTransferReversal, bool, error) {
	return domain.LedgerTransferReversal{}, false, nil
}
func (fakeStore) IntercompanyTenants(context.Context) ([]uuid.UUID, error) { return nil, nil }
func (fakeStore) CheckIntercompany(context.Context, uuid.UUID, time.Time) ([]domain.IntercompanyBreak, error) {
	return nil, nil
}
func (fakeStore) GetLedgerTransfer(context.Context, uuid.UUID, uuid.UUID) (domain.LedgerTransfer, error) {
	return domain.LedgerTransfer{}, nil
}
func (fakeStore) OpenMovement(_ context.Context, m domain.Movement) (domain.Movement, bool, error) {
	return m, false, nil
}
func (fakeStore) GetMovement(context.Context, uuid.UUID, uuid.UUID) (domain.Movement, error) {
	return domain.Movement{}, nil
}
func (fakeStore) ListMovements(context.Context, uuid.UUID, app.MovementFilter, app.Page) ([]domain.Movement, error) {
	return nil, nil
}
func (fakeStore) SummarizeMovements(context.Context, uuid.UUID, *uuid.UUID, *time.Time, *time.Time) ([]domain.MovementSummaryRow, error) {
	return nil, nil
}
func (fakeStore) CloseMovement(context.Context, uuid.UUID, uuid.UUID, domain.MovementStatus, time.Time) (domain.Movement, error) {
	return domain.Movement{}, nil
}

func newAuthzHarness(t *testing.T) (http.Handler, func(scopes []string, aud []string) string) {
	t.Helper()
	return newAuthzHarnessWith(t, fakeStore{})
}

// newAuthzHarnessWith is newAuthzHarness over another store.
func newAuthzHarnessWith(t *testing.T, store app.Store) (http.Handler, func(scopes []string, aud []string) string) {
	t.Helper()
	handler, mint := newAuthzHarnessClaims(t, store)
	return handler, func(scopes []string, aud []string) string { return mint(scopes, aud, nil) }
}

// newAuthzHarnessClaims mints tokens whose claims extra overrides (e.g. sub).
func newAuthzHarnessClaims(t *testing.T, store app.Store) (http.Handler, func(scopes []string, aud []string, extra jwt.MapClaims) string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "ledger-authz-key"
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{
				"kty": "OKP", "crv": "Ed25519", "kid": kid,
				"x": base64.RawURLEncoding.EncodeToString(pub),
			}},
		})
	}))
	t.Cleanup(jwks.Close)

	svc := app.NewService(store)
	dbPing := func(context.Context) error { return nil }
	handler := NewRouter(svc, dbPing, jwks.URL, false)

	mint := func(scopes []string, aud []string, extra jwt.MapClaims) string {
		claims := jwt.MapClaims{
			"sub":       "api_key:" + uuid.NewString(),
			"iss":       ident.DefaultIssuer,
			"aud":       aud,
			"tenant_id": uuid.NewString(),
			"env":       ident.EnvSandbox,
			"scopes":    scopes,
			"exp":       time.Now().Add(time.Hour).Unix(),
			"iat":       time.Now().Unix(),
		}
		for k, v := range extra {
			claims[k] = v
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
		tok.Header["kid"] = kid
		signed, err := tok.SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	return handler, mint
}

func TestLedgerAuthorization(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	goodAud := ident.DefaultAudiences()

	call := func(method, path, token string) int {
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	t.Run("write route with read-only token is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		if code := call(http.MethodPost, "/v1/ledgers", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("account update with read-only token is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		if code := call(http.MethodPatch, "/v1/periods/"+uuid.NewString(), tok); code != http.StatusForbidden {
			t.Fatalf("PATCH /v1/periods with read-only scope = %d, want 403", code)
		}
		if code := call(http.MethodPatch, "/v1/accounts/"+uuid.NewString(), tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("fx policy with read-only token is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		if code := call(http.MethodPut, "/v1/ledgers/"+uuid.NewString()+"/fx-policy", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("custody policy with read-only token is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		if code := call(http.MethodPut, "/v1/ledgers/"+uuid.NewString()+"/custody-policy", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("movement policy with read-only token is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		if code := call(http.MethodPut, "/v1/ledgers/"+uuid.NewString()+"/movement-policy", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("metadata policy with read-only token is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		if code := call(http.MethodPut, "/v1/ledgers/"+uuid.NewString()+"/metadata-policy", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("adjustment request steps with read-only token are 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		id := uuid.NewString()
		for _, path := range []string{"/v1/adjustment-requests", "/v1/adjustment-requests/" + id + "/approve",
			"/v1/adjustment-requests/" + id + "/reject", "/v1/adjustment-requests/" + id + "/cancel",
			"/v1/adjustment-requests/" + id + "/execute"} {
			if code := call(http.MethodPost, path, tok); code != http.StatusForbidden {
				t.Errorf("POST %s with read-only scope = %d, want 403", path, code)
			}
		}
	})

	t.Run("fx quotes, posting groups, rules and events with read-only token are 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		for _, path := range []string{"/v1/fx-quotes", "/v1/posting-groups", "/v1/posting-group-requests", "/v1/posting-rules", "/v1/posting-events", "/v1/ledger-transfers"} {
			if code := call(http.MethodPost, path, tok); code != http.StatusForbidden {
				t.Errorf("POST %s with read-only scope = %d, want 403", path, code)
			}
		}
	})

	t.Run("coverage without ledger scopes is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeReconRead}, goodAud)
		if code := call(http.MethodGet, "/v1/ledgers/"+uuid.NewString()+"/coverage", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("creating a coverage snapshot with a read-only token is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		if code := call(http.MethodPost, "/v1/ledgers/"+uuid.NewString()+"/coverage-snapshots", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("coverage takes as_of and nothing else", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		base := "/v1/ledgers/" + uuid.NewString() + "/coverage"
		for _, q := range []string{"?date=2026-09-30T00:00:00Z", "?as_of=yesterday"} {
			if code := call(http.MethodGet, base+q, tok); code != http.StatusBadRequest {
				t.Errorf("GET coverage%s = %d, want 400", q, code)
			}
		}
		if code := call(http.MethodGet, base+"?as_of=2026-09-30T23:59:59Z", tok); code != http.StatusOK {
			t.Errorf("GET coverage?as_of = %d, want 200", code)
		}
	})

	t.Run("read route without ledger scopes is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeReconRead}, goodAud)
		if code := call(http.MethodGet, "/v1/ledgers", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("wrong audience is 401", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, []string{ident.AudienceReconciliation})
		if code := call(http.MethodGet, "/v1/ledgers", tok); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", code)
		}
	})

	t.Run("correctly scoped read token clears auth", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		code := call(http.MethodGet, "/v1/ledgers", tok)
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			t.Fatalf("correctly scoped token rejected: status = %d", code)
		}
	})

	t.Run("no token is 401", func(t *testing.T) {
		if code := call(http.MethodGet, "/v1/ledgers", ""); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", code)
		}
	})
}

// TestLedgerPostScope: ledger:post is the deposit-only key. It books money and
// nothing else; ledger:write (every existing key) keeps both.
func TestLedgerPostScope(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	aud := ident.DefaultAudiences()
	call := func(method, path, token string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	id := uuid.NewString()
	posting := []string{"/v1/transactions", "/v1/transactions/" + id + "/post", "/v1/movements", "/v1/movements/" + id + "/close",
		"/v1/holds", "/v1/holds/" + id + "/capture", "/v1/holds/" + id + "/release", "/v1/holds/" + id + "/extend",
		"/v1/posting-events", "/v1/posting-groups"}
	other := []struct{ method, path string }{
		{http.MethodPost, "/v1/ledgers"}, {http.MethodPost, "/v1/accounts"}, {http.MethodPatch, "/v1/accounts/" + id},
		{http.MethodPost, "/v1/accounts/" + id + "/freeze"}, {http.MethodPut, "/v1/ledgers/" + id + "/movement-policy"},
		{http.MethodPost, "/v1/periods"}, {http.MethodPost, "/v1/transactions/" + id + "/reverse"},
		{http.MethodPost, "/v1/transactions/" + id + "/discard"}, {http.MethodPost, "/v1/adjustment-requests/" + id + "/approve"},
		{http.MethodPost, "/v1/ledger-transfers"}, {http.MethodGet, "/v1/ledgers"}, {http.MethodGet, "/v1/transactions"},
	}

	post := mint([]string{ident.ScopeLedgerPost}, aud)
	for _, path := range posting {
		if code := call(http.MethodPost, path, post); code == http.StatusUnauthorized || code == http.StatusForbidden {
			t.Errorf("POST %s with ledger:post = %d, want it to clear auth", path, code)
		}
	}
	for _, o := range other {
		if code := call(o.method, o.path, post); code != http.StatusForbidden {
			t.Errorf("%s %s with ledger:post = %d, want 403", o.method, o.path, code)
		}
	}

	write := mint([]string{ident.ScopeLedgerWrite}, aud)
	for _, path := range posting {
		if code := call(http.MethodPost, path, write); code == http.StatusUnauthorized || code == http.StatusForbidden {
			t.Errorf("POST %s with ledger:write = %d, want it to clear auth (existing keys unchanged)", path, code)
		}
	}
	read := mint([]string{ident.ScopeLedgerRead}, aud)
	for _, path := range posting {
		if code := call(http.MethodPost, path, read); code != http.StatusForbidden {
			t.Errorf("POST %s with ledger:read = %d, want 403", path, code)
		}
	}
	if code := call(http.MethodGet, "/v1/ledgers", read); code == http.StatusForbidden {
		t.Errorf("GET /v1/ledgers with ledger:read = 403, want 200-class")
	}
}
