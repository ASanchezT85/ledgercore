// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

// LC-012 / LC-013 authorization tests for the reconciliation HTTP surface.
//
// These exercise the real middleware stack (ident.RequireAuthConfig +
// ident.RequireScope) end to end against a locally served JWKS, with a fake
// app.Store so no database is required. They prove:
//   - a token missing reconciliation:write is 403 on write routes,
//   - a token with no reconciliation scopes is 403 on read routes,
//   - a token minted for a different audience is 401,
//   - a correctly scoped token clears auth (not 401/403).

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// fakeTxStore satisfies app.TxStore with empty/no-op behavior.
type fakeTxStore struct{}

func (fakeTxStore) RecordAudit(context.Context, audit.Event) error { return nil }

func (fakeTxStore) InsertSource(context.Context, domain.Source) error { return nil }
func (fakeTxStore) ListSources(context.Context, int, httpx.Cursor) ([]domain.Source, error) {
	return nil, nil
}
func (fakeTxStore) GetSource(context.Context, uuid.UUID) (domain.Source, error) {
	return domain.Source{}, domain.ErrNotFound
}
func (fakeTxStore) InsertImport(context.Context, domain.Import) error { return nil }
func (fakeTxStore) InsertExternalTransactions(context.Context, []domain.ExternalTransaction) error {
	return nil
}
func (fakeTxStore) ListUnmatchedExternals(context.Context, uuid.UUID) ([]domain.ExternalTransaction, error) {
	return nil, nil
}
func (fakeTxStore) ListMirrorEntries(context.Context, *uuid.UUID) ([]domain.MirrorEntry, error) {
	return nil, nil
}
func (fakeTxStore) InsertMatch(context.Context, domain.MatchRecord) error { return nil }
func (fakeTxStore) GetCallback(context.Context, uuid.UUID, string) (domain.Callback, error) {
	return domain.Callback{}, domain.ErrNotFound
}
func (fakeTxStore) InsertCallback(context.Context, domain.Callback) error { return nil }
func (fakeTxStore) MarkCallbackDuplicate(context.Context, uuid.UUID) (domain.Callback, error) {
	return domain.Callback{}, nil
}
func (fakeTxStore) ListCallbacks(context.Context, uuid.UUID, domain.CallbackStatus, int, httpx.Cursor) ([]domain.Callback, error) {
	return nil, nil
}
func (fakeTxStore) PutCallbackSecret(context.Context, uuid.UUID, uuid.UUID, string, time.Time, time.Time) (bool, error) {
	return true, nil
}
func (fakeTxStore) GetCallbackSecrets(context.Context, uuid.UUID) (domain.CallbackSecrets, error) {
	return domain.CallbackSecrets{}, domain.ErrNotFound
}
func (fakeTxStore) MirrorBalance(context.Context, uuid.UUID, string, time.Time) (int64, error) {
	return 0, nil
}
func (fakeTxStore) InsertCustodyBalance(context.Context, domain.CustodyBalance) error { return nil }
func (fakeTxStore) ListCustodyBalances(context.Context, uuid.UUID, int, httpx.Cursor) ([]domain.CustodyBalance, error) {
	return nil, nil
}
func (fakeTxStore) InsertSettlementBatch(context.Context, domain.SettlementBatch) error { return nil }
func (fakeTxStore) ListSettlementBatches(context.Context, uuid.UUID, domain.BatchStatus, int, httpx.Cursor) ([]domain.SettlementBatch, error) {
	return nil, nil
}
func (fakeTxStore) OpenSettlementBatches(context.Context, uuid.UUID) ([]domain.SettlementBatch, error) {
	return nil, nil
}
func (fakeTxStore) UpdateSettlementBatch(context.Context, domain.SettlementBatch) error { return nil }
func (fakeTxStore) BatchReversed(context.Context, domain.SettlementBatch) (int64, error) {
	return 0, nil
}
func (fakeTxStore) BatchCaptured(context.Context, domain.SettlementBatch) (int64, error) {
	return 0, nil
}
func (fakeTxStore) ExternalsByRef(context.Context, uuid.UUID, string) ([]domain.ExternalTransaction, error) {
	return nil, nil
}
func (fakeTxStore) InsertMatchRule(context.Context, domain.MatchRule) (domain.MatchRule, error) {
	return domain.MatchRule{}, nil
}
func (fakeTxStore) ListMatchRules(context.Context, uuid.UUID) ([]domain.MatchRule, error) {
	return nil, nil
}
func (fakeTxStore) GetMatchRule(context.Context, uuid.UUID, int) (domain.MatchRule, error) {
	return domain.MatchRule{}, domain.ErrNotFound
}
func (fakeTxStore) MarkExternalDisputed(context.Context, uuid.UUID) error { return nil }
func (fakeTxStore) InsertRun(context.Context, domain.Run) error           { return nil }
func (fakeTxStore) UpdateRun(context.Context, domain.Run) error           { return nil }
func (fakeTxStore) GetRun(context.Context, uuid.UUID) (domain.Run, error) {
	return domain.Run{}, domain.ErrNotFound
}
func (fakeTxStore) InsertDiscrepancy(context.Context, domain.Discrepancy) error { return nil }
func (fakeTxStore) ListDiscrepancies(context.Context, domain.DiscrepancyFilter, int, httpx.Cursor) ([]domain.Discrepancy, error) {
	return nil, nil
}
func (fakeTxStore) GetDiscrepancy(context.Context, uuid.UUID) (domain.Discrepancy, error) {
	return domain.Discrepancy{}, domain.ErrNotFound
}
func (fakeTxStore) UpdateDiscrepancy(context.Context, domain.Discrepancy) error { return nil }
func (fakeTxStore) SourceSummaries(context.Context) ([]domain.SourceSummary, error) {
	return nil, nil
}
func (fakeTxStore) CloseItems(context.Context, time.Time) ([]domain.SourceCloseItems, error) {
	return nil, nil
}
func (fakeTxStore) EnsureSource(_ context.Context, s domain.Source) (domain.Source, error) {
	return s, nil
}
func (fakeTxStore) UnresolvedForRows(context.Context, uuid.UUID, []uuid.UUID, []uuid.UUID) ([]domain.Discrepancy, error) {
	return nil, nil
}
func (fakeTxStore) UnresolvedBalanceMismatches(context.Context, uuid.UUID, uuid.UUID, string, time.Time) ([]domain.Discrepancy, error) {
	return nil, nil
}
func (fakeTxStore) UnresolvedIntercompanyBreaks(context.Context) ([]domain.Discrepancy, error) {
	return nil, nil
}
func (fakeTxStore) UnresolvedBackingBreaks(context.Context, uuid.UUID) ([]domain.Discrepancy, error) {
	return nil, nil
}
func (fakeTxStore) HasOpenDiscrepancy(context.Context, domain.DiscrepancyKind, string) (bool, error) {
	return false, nil
}
func (fakeTxStore) FindDiscrepancyByKey(context.Context, domain.DiscrepancyKind, string) (domain.Discrepancy, error) {
	return domain.Discrepancy{}, domain.ErrNotFound
}
func (fakeTxStore) InsertOutboxEnvelope(context.Context, events.Envelope) error { return nil }

type fakeStore struct{}

func (fakeStore) Within(ctx context.Context, _ uuid.UUID, fn func(app.TxStore) error) error {
	return fn(fakeTxStore{})
}

func newAuthzHarness(t *testing.T) (http.Handler, func(scopes []string, aud []string) string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "recon-authz-key"
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{
				"kty": "OKP", "crv": "Ed25519", "kid": kid,
				"x": base64.RawURLEncoding.EncodeToString(pub),
			}},
		})
	})).URL
	t.Cleanup(func() {})

	svc := app.NewService(fakeStore{}, slog.Default())
	handler := NewHandler(svc, nil, jwks, false)

	mint := func(scopes []string, aud []string) string {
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

func TestReconAuthorization(t *testing.T) {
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
		tok := mint([]string{ident.ScopeReconRead}, goodAud)
		if code := call(http.MethodPost, "/v1/reconciliation/runs", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("read route without recon scopes is 403", func(t *testing.T) {
		tok := mint([]string{ident.ScopeLedgerRead}, goodAud)
		if code := call(http.MethodGet, "/v1/reconciliation/sources", tok); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
	})

	t.Run("wrong audience is 401", func(t *testing.T) {
		tok := mint([]string{ident.ScopeReconRead}, []string{"some-other-service"})
		if code := call(http.MethodGet, "/v1/reconciliation/sources", tok); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", code)
		}
	})

	t.Run("correctly scoped read token clears auth", func(t *testing.T) {
		tok := mint([]string{ident.ScopeReconRead}, goodAud)
		// GET /sources reaches the handler (fake store -> 200). The point is
		// that it is neither 401 nor 403.
		code := call(http.MethodGet, "/v1/reconciliation/sources", tok)
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			t.Fatalf("correctly scoped token rejected: status = %d", code)
		}
	})

	t.Run("no token is 401", func(t *testing.T) {
		if code := call(http.MethodGet, "/v1/reconciliation/sources", ""); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", code)
		}
	})
}

// TestPublicCallbackRouteBypassesJWT: the signed provider route (ADR-017) is
// reached without a token and answers its own uniform 401, while the secret
// management route stays behind reconciliation:write.
func TestPublicCallbackRouteBypassesJWT(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	call := func(method, path, token string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body.Error.Code + "|" + body.Error.Message
	}
	public := "/v1/reconciliation/public/" + uuid.NewString() + "/sources/" + uuid.NewString() + "/callbacks"

	code, unknown := call(http.MethodPost, public, "")
	if code != http.StatusUnauthorized || !strings.Contains(unknown, "callback signature") {
		t.Fatalf("public route without token = %d %q; want the signature 401, not the JWT one", code, unknown)
	}
	code, malformed := call(http.MethodPost, "/v1/reconciliation/public/not-a-uuid/sources/x/callbacks", "")
	if code != http.StatusUnauthorized || malformed != unknown {
		t.Fatalf("malformed ids = %d %q; want the same 401 as an unknown source (%q)", code, malformed, unknown)
	}
	if code, msg := call(http.MethodGet, public, ""); code != http.StatusUnauthorized || msg == unknown {
		t.Fatalf("GET on the public path = %d %q; want the JWT 401 (only POST is public)", code, msg)
	}

	secretPath := "/v1/reconciliation/sources/" + uuid.NewString() + "/callback-secret"
	if code, _ := call(http.MethodPost, secretPath, ""); code != http.StatusUnauthorized {
		t.Fatalf("secret route without token = %d; want 401", code)
	}
	if code, _ := call(http.MethodPost, secretPath, mint([]string{ident.ScopeReconRead}, ident.DefaultAudiences())); code != http.StatusForbidden {
		t.Fatalf("secret route with read scope = %d; want 403", code)
	}
	// Write scope clears auth; the fake store has no such source.
	if code, _ := call(http.MethodPost, secretPath, mint([]string{ident.ScopeReconWrite}, ident.DefaultAudiences())); code != http.StatusNotFound {
		t.Fatalf("secret route with write scope = %d; want 404 from the handler", code)
	}
}
