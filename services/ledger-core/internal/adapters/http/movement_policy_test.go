// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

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

type movementPolicyStore struct{ fakeStore }

func (movementPolicyStore) SetMovementPolicy(_ context.Context, _, id uuid.UUID, d time.Duration) (domain.Ledger, error) {
	return domain.Ledger{ID: id, StaleMovementAfter: d}, nil
}

// ADR-019 §8: stale_movement_after is a duration or null (off), required, at
// least a minute, and the ledger view returns it without trailing zero units.
func TestSetMovementPolicy(t *testing.T) {
	handler, mint := newAuthzHarnessWith(t, movementPolicyStore{})
	tok := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, ident.DefaultAudiences())
	path := "/v1/ledgers/" + uuid.NewString() + "/movement-policy"
	for _, c := range []struct {
		body string
		want int
		view any
	}{
		{`{"stale_movement_after":"720h"}`, http.StatusOK, "720h"},
		{`{"stale_movement_after":"90m"}`, http.StatusOK, "1h30m"},
		{`{"stale_movement_after":null}`, http.StatusOK, nil},
		{`{}`, http.StatusBadRequest, nil},
		{`{"stale_movement_after":"30d"}`, http.StatusBadRequest, nil},
		{`{"stale_movement_after":2592000}`, http.StatusBadRequest, nil},
		{`{"stale_movement_after":"-1h"}`, http.StatusBadRequest, nil},
		{`{"stale_movement_after":"30s"}`, http.StatusBadRequest, nil},
		{`{"stale_movement_after":"1m1.5s"}`, http.StatusBadRequest, nil},
		{`{"stale_movement_after":"87601h"}`, http.StatusBadRequest, nil},
	} {
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != c.want {
			t.Errorf("PUT movement-policy %s = %d %v, want %d", c.body, rec.Code, out, c.want)
			continue
		}
		if c.want == http.StatusOK && out["stale_movement_after"] != c.view {
			t.Errorf("PUT movement-policy %s: stale_movement_after = %v, want %v", c.body, out["stale_movement_after"], c.view)
		}
	}
}
