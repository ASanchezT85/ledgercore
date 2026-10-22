// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

type exposureStore struct {
	fakeStore
	rule domain.LossAllocation
}

func (s exposureStore) ProviderExposureData(context.Context, uuid.UUID, uuid.UUID, *time.Time) (domain.Ledger, []domain.ExposureAccount, error) {
	return domain.Ledger{LossAllocation: s.rule}, nil, nil
}

func (s exposureStore) SetLossAllocation(_ context.Context, _, id uuid.UUID, r domain.LossAllocation) (domain.Ledger, error) {
	return domain.Ledger{ID: id, LossAllocation: r}, nil
}

// ADR-020 §6: a ledger with no loss_allocation has the provider level but no
// owner matrix (409 loss_allocation_not_configured, no default); by_provider is
// accepted but answers 501 not_available_yet until ADR-019 step 2; the rule is
// returned on the ledger view, null while unset.
func TestExposureViewsAndCustodyPolicy(t *testing.T) {
	call := func(store exposureStore, method, path, body string) (int, map[string]any) {
		handler, mint := newAuthzHarnessWith(t, store)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, ident.DefaultAudiences()))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	id := uuid.NewString()
	code := func(out map[string]any) any {
		e, _ := out["error"].(map[string]any)
		return e["code"]
	}

	status, out := call(exposureStore{}, http.MethodGet, "/v1/ledgers/"+id+"/provider-exposure", "")
	if status != http.StatusOK || out["loss_allocation"] != nil || out["backed"] != true {
		t.Errorf("provider level with no rule = %d %v, want 200, loss_allocation null, backed", status, out)
	}
	status, out = call(exposureStore{}, http.MethodGet, "/v1/ledgers/"+id+"/exposure-matrix", "")
	if status != http.StatusConflict || code(out) != "loss_allocation_not_configured" {
		t.Errorf("matrix with no rule = %d %v, want 409 loss_allocation_not_configured", status, out)
	}
	status, out = call(exposureStore{rule: domain.LossByProvider}, http.MethodGet, "/v1/ledgers/"+id+"/exposure-matrix", "")
	if status != http.StatusNotImplemented || code(out) != "not_available_yet" {
		t.Errorf("by_provider matrix = %d %v, want 501 not_available_yet", status, out)
	}
	status, out = call(exposureStore{rule: domain.LossProRataPool}, http.MethodGet, "/v1/ledgers/"+id+"/exposure-matrix", "")
	if status != http.StatusOK || out["loss_allocation"] != "pro_rata_pool" {
		t.Errorf("pool matrix = %d %v, want 200", status, out)
	}

	for _, c := range []struct {
		body string
		want int
	}{
		{`{"loss_allocation":"pro_rata_pool"}`, http.StatusOK},
		{`{"loss_allocation":"by_provider"}`, http.StatusOK},
		{`{}`, http.StatusBadRequest},
		{`{"loss_allocation":"lifo"}`, http.StatusBadRequest},
		{`{"loss_allocation":"pro_rata_pool","default":true}`, http.StatusBadRequest},
	} {
		if status, out := call(exposureStore{}, http.MethodPut, "/v1/ledgers/"+id+"/custody-policy", c.body); status != c.want {
			t.Errorf("PUT custody-policy %s = %d %v, want %d", c.body, status, out, c.want)
		}
	}
	if status, out := call(exposureStore{}, http.MethodGet, "/v1/ledgers/"+id+"/exposure-matrix?bogus=1", ""); status != http.StatusBadRequest {
		t.Errorf("unknown query parameter = %d %v, want 400", status, out)
	}
}
