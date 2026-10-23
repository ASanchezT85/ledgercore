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

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// movementStore records what reaches the store and can answer "already opened".
type movementStore struct {
	fakeStore
	replay bool
	opened *domain.Movement
	filter *app.MovementFilter
}

func (s *movementStore) OpenMovement(_ context.Context, m domain.Movement) (domain.Movement, bool, error) {
	s.opened = &m
	return m, s.replay, nil
}

func (s *movementStore) ListMovements(_ context.Context, _ uuid.UUID, f app.MovementFilter, _ app.Page) ([]domain.Movement, error) {
	s.filter = &f
	return nil, nil
}

func postMovement(t *testing.T, h http.Handler, token, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/movements", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestMovementsAuthorization(t *testing.T) {
	h, mint := newAuthzHarness(t)
	readOnly := mint([]string{ident.ScopeLedgerRead}, ident.DefaultAudiences())
	if rec := postMovement(t, h, readOnly, `{}`, nil); rec.Code != http.StatusForbidden {
		t.Errorf("POST /v1/movements with a read-only token = %d, want 403", rec.Code)
	}
	noScope := mint([]string{ident.ScopeReconRead}, ident.DefaultAudiences())
	for _, path := range []string{"/v1/movements", "/v1/movements/" + uuid.NewString()} {
		if code, _ := getAs(t, h, noScope, path); code != http.StatusForbidden {
			t.Errorf("GET %s without ledger scopes = %d, want 403", path, code)
		}
	}
}

func TestOpenMovementRequest(t *testing.T) {
	store := &movementStore{}
	h, mint := newAuthzHarnessWith(t, store)
	write := mint([]string{ident.ScopeLedgerWrite}, ident.DefaultAudiences())
	ledger := uuid.NewString()
	body := func(extra string) string {
		return `{"ledger_id":"` + ledger + `","idempotency_key":"k-1","type":"remittance"` + extra + `}`
	}

	t.Run("opens and echoes the movement", func(t *testing.T) {
		rec := postMovement(t, h, write, body(`,"reference":"order-1","metadata":{"corridor":"US-MX","amount_usd":10.5,"urgent":true}`), nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		var v map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if v["status"] != "open" || v["type"] != "remittance" || v["reference"] != "order-1" || v["ledger_id"] != ledger ||
			v["closed_at"] != nil || v["fx_quote_id"] != nil {
			t.Errorf("view = %v", v)
		}
		if md, _ := v["metadata"].(map[string]any); md["amount_usd"] != "10.5" || md["urgent"] != "true" {
			t.Errorf("metadata = %v, want scalars as text", v["metadata"])
		}
		if rec.Header().Get(idempotencyReplayHeader) != "" {
			t.Error("a new movement is marked as a replay")
		}
	})

	t.Run("a replay is 200 and says so", func(t *testing.T) {
		store.replay = true
		defer func() { store.replay = false }()
		rec := postMovement(t, h, write, body(``), nil)
		if rec.Code != http.StatusOK || rec.Header().Get(idempotencyReplayHeader) != "true" {
			t.Errorf("replay = %d, replay header %q", rec.Code, rec.Header().Get(idempotencyReplayHeader))
		}
	})

	t.Run("the key may come in the header", func(t *testing.T) {
		rec := postMovement(t, h, write, `{"ledger_id":"`+ledger+`","type":"remittance"}`, map[string]string{"Idempotency-Key": "from-header"})
		if rec.Code != http.StatusCreated || store.opened.IdempotencyKey != "from-header" {
			t.Errorf("status %d, key %q", rec.Code, store.opened.IdempotencyKey)
		}
	})

	t.Run("a return names its parent", func(t *testing.T) {
		parent := uuid.New()
		rec := postMovement(t, h, write, body(`,"parent_movement_id":"`+parent.String()+`"`), nil)
		if rec.Code != http.StatusCreated || store.opened.ParentMovementID == nil || *store.opened.ParentMovementID != parent {
			t.Errorf("status %d, parent %v", rec.Code, store.opened.ParentMovementID)
		}
		if !strings.Contains(rec.Body.String(), `"parent_movement_id":"`+parent.String()+`"`) {
			t.Errorf("view = %s, want the parent", rec.Body)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		long := strings.Repeat("x", domain.MaxMovementReference+1)
		for name, tc := range map[string]struct {
			body string
			want int
			code string
		}{
			"no key":              {`{"ledger_id":"` + ledger + `","type":"remittance"}`, 400, "validation_failed"},
			"no ledger":           {`{"idempotency_key":"k","type":"remittance"}`, 400, "validation_failed"},
			"no type":             {`{"ledger_id":"` + ledger + `","idempotency_key":"k"}`, 400, "validation_failed"},
			"type in capitals":    {`{"ledger_id":"` + ledger + `","idempotency_key":"k","type":"Remittance"}`, 400, "validation_failed"},
			"reference too long":  {body(`,"reference":"` + long + `"`), 400, "validation_failed"},
			"unknown field":       {body(`,"status":"completed"`), 400, "validation_failed"},
			"nil parent":          {body(`,"parent_movement_id":"00000000-0000-0000-0000-000000000000"`), 400, "validation_failed"},
			"nil quote":           {body(`,"fx_quote_id":"00000000-0000-0000-0000-000000000000"`), 400, "validation_failed"},
			"metadata not scalar": {body(`,"metadata":{"a":{"b":1}}`), 422, "metadata_not_scalar"},
			"metadata with email": {body(`,"metadata":{"who":"a@b.co"}`), 422, "metadata_pii_detected"},
		} {
			rec := postMovement(t, h, write, tc.body, nil)
			if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.code) {
				t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, tc.want, tc.code)
			}
		}
	})
}

func TestListMovementsQuery(t *testing.T) {
	store := &movementStore{}
	h, mint := newAuthzHarnessWith(t, store)
	read := mint([]string{ident.ScopeLedgerRead}, ident.DefaultAudiences())
	ledger := uuid.NewString()

	t.Run("filters reach the store", func(t *testing.T) {
		code, body := getAs(t, h, read, "/v1/movements?ledger_id="+ledger+"&type=remittance&reference=order-1&status=completed"+
			"&opened_before=2026-10-01T00:00:00Z&opened_after=2026-09-01T00:00:00Z&limit=5")
		if code != http.StatusOK {
			t.Fatalf("status = %d, body %s", code, body)
		}
		f := store.filter
		if f.LedgerID == nil || f.LedgerID.String() != ledger || f.Type != "remittance" || f.Reference != "order-1" ||
			len(f.Statuses) != 1 || f.Statuses[0] != domain.MovementCompleted ||
			f.OpenedBefore == nil || f.OpenedBefore.Month() != 10 || f.OpenedAfter == nil || f.OpenedAfter.Month() != 9 {
			t.Errorf("filter = %+v", f)
		}
	})

	t.Run("open means not terminal", func(t *testing.T) {
		if code, body := getAs(t, h, read, "/v1/movements?status=open"); code != http.StatusOK {
			t.Fatalf("status = %d, body %s", code, body)
		}
		got := store.filter.Statuses
		want := domain.NonTerminalMovementStatuses()
		if len(got) != len(want) {
			t.Fatalf("statuses = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("statuses = %v, want %v", got, want)
			}
		}
	})

	t.Run("no filter means every status", func(t *testing.T) {
		if code, _ := getAs(t, h, read, "/v1/movements"); code != http.StatusOK || len(store.filter.Statuses) != 0 {
			t.Errorf("status %d, statuses %v", code, store.filter.Statuses)
		}
	})

	for name, target := range map[string]string{
		"unknown status":     "/v1/movements?status=paused",
		"status in capitals": "/v1/movements?status=OPEN",
		"bad ledger":         "/v1/movements?ledger_id=7",
		"bad date":           "/v1/movements?opened_before=yesterday",
		"unknown parameter":  "/v1/movements?older_than=30d",
		"bad cursor":         "/v1/movements?cursor=zzz",
	} {
		code, body := getAs(t, h, read, target)
		if code != http.StatusBadRequest || !(strings.Contains(body, "validation_failed") || strings.Contains(body, "invalid_cursor")) {
			t.Errorf("%s: %d %s, want 400", name, code, body)
		}
	}
}

func TestSummarizeMovementsQuery(t *testing.T) {
	h, mint := newAuthzHarnessWith(t, &movementStore{})
	read := mint([]string{ident.ScopeLedgerRead}, ident.DefaultAudiences())
	if code, body := getAs(t, h, read, "/v1/movements/summary?from=2026-10-01T00:00:00Z&to=2026-11-01T00:00:00Z"); code != http.StatusOK || !strings.Contains(body, `"data":[]`) {
		t.Errorf("summary = %d %s, want 200 with an empty list", code, body)
	}
	for _, q := range []string{"?from=2026-11-01T00:00:00Z&to=2026-10-01T00:00:00Z", "?from=yesterday", "?ledger_id=x"} {
		if code, body := getAs(t, h, read, "/v1/movements/summary"+q); code != http.StatusBadRequest {
			t.Errorf("summary%s = %d %s, want 400", q, code, body)
		}
	}
}
