// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// stepUpStore answers like the real store: a person who has not stepped up
// may not change the policy.
type stepUpStore struct{ fakeStore }

func (stepUpStore) SetStepUpPolicy(ctx context.Context, _, id uuid.UUID, t domain.StepUpThresholds) (domain.Ledger, error) {
	if app.StepUpPending(ctx) {
		return domain.Ledger{}, app.ErrStepUpRequired
	}
	return domain.Ledger{ID: id, StepUpThresholds: t}, nil
}

// ADR-030: the gate follows the token — machine credentials pass, a console
// user needs step_up_at — and a refusal is 403 step_up_required.
func TestStepUpPolicyGate(t *testing.T) {
	handler, mint := newAuthzHarnessClaims(t, stepUpStore{})
	machine := mint([]string{ident.ScopeLedgerWrite}, ident.DefaultAudiences(), nil)
	user := func(steppedUp bool) string {
		extra := jwt.MapClaims{"sub": "user:" + uuid.NewString()}
		if steppedUp {
			extra["step_up_at"] = time.Now().Unix()
		}
		return mint([]string{ident.ScopeLedgerWrite}, ident.DefaultAudiences(), extra)
	}
	path := "/v1/ledgers/" + uuid.NewString() + "/step-up-policy"
	put := func(tok, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := put(machine, `{"thresholds":{"USD":100000}}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"step_up_thresholds":{"USD":100000}`) {
		t.Fatalf("machine: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{`{}`, `{"thresholds":{"USD":0}}`, `{"thresholds":{"usd":1}}`} {
		if rec := put(machine, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", body, rec.Code)
		}
	}
	if rec := put(user(false), `{"thresholds":{}}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "step_up_required") {
		t.Fatalf("user without step-up: %d %s", rec.Code, rec.Body)
	}
	if rec := put(user(true), `{"thresholds":{}}`); rec.Code != http.StatusOK {
		t.Fatalf("user with step-up: %d %s", rec.Code, rec.Body)
	}
}
