// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Staged movements, step 2 (ADR-019): the `movement` object on the write
// endpoints reaches the store, and the movement errors have their codes.

// taggedStore records the movement each write carries and answers every write
// with err.
type taggedStore struct {
	fakeStore
	err   error
	seen  map[string]*domain.MovementRef
	holds int
}

func (s *taggedStore) saw(op string, ref *domain.MovementRef) {
	if s.seen == nil {
		s.seen = map[string]*domain.MovementRef{}
	}
	s.seen[op] = ref
}

func (s *taggedStore) CreateTransaction(_ context.Context, t domain.Transaction) (domain.Transaction, bool, error) {
	s.saw("transaction", t.Movement)
	return t, false, s.err
}

func (s *taggedStore) ReverseTransaction(_ context.Context, _, _ uuid.UUID, _, _, _ string, _ map[string]string, m *domain.MovementRef, _ domain.ReversalScope, _ time.Time) (domain.Transaction, bool, error) {
	s.saw("reverse", m)
	return domain.Transaction{Movement: m}, false, s.err
}

func (s *taggedStore) CreateHold(_ context.Context, h domain.Hold) (domain.Hold, bool, error) {
	s.saw("hold", h.Movement)
	return h, false, s.err
}

func (s *taggedStore) CaptureHold(_ context.Context, _, _ uuid.UUID, _ *money.Amount, _ *uuid.UUID, m *domain.MovementRef, _ time.Time) (domain.Hold, error) {
	s.saw("capture", m)
	return domain.Hold{Movement: m}, s.err
}

func (s *taggedStore) ReleaseHold(_ context.Context, _, _ uuid.UUID, m *domain.MovementRef, _ time.Time) (domain.Hold, error) {
	s.saw("release", m)
	return domain.Hold{Movement: m}, s.err
}

func (s *taggedStore) CreatePostingGroup(_ context.Context, g domain.PostingGroup) (domain.PostingGroup, bool, error) {
	s.saw("group", g.Movement)
	for _, t := range g.Transactions {
		if t.Movement == nil || *t.Movement != *g.Movement {
			return g, false, errors.New("a member lost the group's movement")
		}
	}
	return g, false, s.err
}

func (s *taggedStore) BookPostingEvent(_ context.Context, ev domain.PostingEvent, _ int, t domain.Transaction) (domain.PostingEvent, domain.Transaction, bool, error) {
	s.saw("event", t.Movement)
	return ev, t, false, s.err
}

func doJSON(t *testing.T, store app.Store, method, path, body string) (int, string, map[string]any) {
	t.Helper()
	handler := NewRouter(app.NewService(store), func(context.Context) error { return nil }, "", true)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Tenant-Id", uuid.NewString())
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	code := ""
	if e, ok := out["error"].(map[string]any); ok {
		code, _ = e["code"].(string)
	}
	return rec.Code, code, out
}

func TestTaggedWritesCarryTheMovementToTheStore(t *testing.T) {
	mv := uuid.New()
	ref := func(stage string) string { return fmt.Sprintf(`"movement":{"id":%q,"stage":%q}`, mv, stage) }
	postings := fmt.Sprintf(`"postings":[{"account_id":%q,"direction":"DEBIT","amount":{"asset":"USD","amount":"100"}},
		{"account_id":%q,"direction":"CREDIT","amount":{"asset":"USD","amount":"100"}}]`, uuid.New(), uuid.New())
	ledger := fmt.Sprintf(`"ledger_id":%q`, uuid.New())
	hold := uuid.NewString()

	cases := []struct {
		op, method, path, body, stage string
		want                          int
	}{
		{"transaction", "POST", "/v1/transactions", `{` + ledger + `,"idempotency_key":"k",` + ref("capture") + `,` + postings + `}`, "capture", 201},
		{"reverse", "POST", "/v1/transactions/" + uuid.NewString() + "/reverse", `{` + ref("fail") + `}`, "fail", 201},
		{"hold", "POST", "/v1/holds", fmt.Sprintf(`{"account_id":%q,"idempotency_key":"h","amount":{"asset":"USD","amount":"5"},%s}`, uuid.New(), ref("authorize")), "authorize", 201},
		{"capture", "POST", "/v1/holds/" + hold + "/capture", `{` + ref("capture") + `}`, "capture", 200},
		{"release", "POST", "/v1/holds/" + hold + "/release", `{` + ref("fail") + `}`, "fail", 200},
		{"group", "POST", "/v1/posting-groups", `{` + ledger + `,"idempotency_key":"g",` + ref("complete") + `,"transactions":[{` + postings + `},{` + postings + `}]}`, "complete", 201},
		{"event", "POST", "/v1/posting-events", `{` + ledger + `,"event_type":"deposit.settled","idempotency_key":"e",` + ref("dispatch") + `,"asset":"USD","amounts":{"gross":"1"}}`, "dispatch", 201},
	}
	for _, c := range cases {
		t.Run(c.op, func(t *testing.T) {
			store := &taggedStore{}
			status, code, out := doJSON(t, store, c.method, c.path, c.body)
			if status != c.want {
				t.Fatalf("status = %d (%s), want %d: %v", status, code, c.want, out)
			}
			got := store.seen[c.op]
			if got == nil || got.ID != mv || string(got.Stage) != c.stage {
				t.Errorf("the store saw %+v, want movement %s at %s", got, mv, c.stage)
			}
			// The view echoes the movement back.
			if m, _ := out["movement"].(map[string]any); m == nil || m["id"] != mv.String() || m["stage"] != c.stage {
				if c.op != "event" && c.op != "group" { // these echo it inside the transaction(s)
					t.Errorf("response movement = %v", out["movement"])
				}
			}
		})
	}

	t.Run("release with no body is a plain write", func(t *testing.T) {
		store := &taggedStore{}
		if status, code, _ := doJSON(t, store, "POST", "/v1/holds/"+hold+"/release", ``); status != 200 {
			t.Fatalf("status = %d (%s)", status, code)
		}
		if got, ok := store.seen["release"]; !ok || got != nil {
			t.Errorf("the store saw %+v, want no movement", got)
		}
	})
}

func TestMovementReferenceIsValidated(t *testing.T) {
	postings := fmt.Sprintf(`"postings":[{"account_id":%q,"direction":"DEBIT","amount":{"asset":"USD","amount":"100"}},
		{"account_id":%q,"direction":"CREDIT","amount":{"asset":"USD","amount":"100"}}]`, uuid.New(), uuid.New())
	tx := func(extra string) string {
		return fmt.Sprintf(`{"ledger_id":%q,"idempotency_key":"k",%s,%s}`, uuid.New(), extra, postings)
	}
	for name, body := range map[string]string{
		"unknown stage":      tx(fmt.Sprintf(`"movement":{"id":%q,"stage":"settle"}`, uuid.New())),
		"correct, no reason": tx(fmt.Sprintf(`"movement":{"id":%q,"stage":"correct"}`, uuid.New())),
		"reason off correct": tx(fmt.Sprintf(`"movement":{"id":%q,"stage":"complete","reason":"why"}`, uuid.New())),
		"no stage":           tx(fmt.Sprintf(`"movement":{"id":%q}`, uuid.New())),
		"no id":              tx(`"movement":{"stage":"capture"}`),
		"close not terminal": tx(fmt.Sprintf(`"movement":{"id":%q,"stage":"capture","close":"captured"}`, uuid.New())),
		"correct and close":  tx(fmt.Sprintf(`"movement":{"id":%q,"stage":"correct","reason":"x","close":"failed"}`, uuid.New())),
		"a draft has none":   tx(fmt.Sprintf(`"status":"draft","movement":{"id":%q,"stage":"capture"}`, uuid.New())),
		"movement is not id": tx(`"movement":"abc"`),
	} {
		t.Run(name, func(t *testing.T) {
			store := &taggedStore{}
			status, code, out := doJSON(t, store, "POST", "/v1/transactions", body)
			if status != 400 || code != httpx.CodeValidationFailed {
				t.Errorf("status = %d (%s), want 400 validation_failed: %v", status, code, out)
			}
			if _, reached := store.seen["transaction"]; reached {
				t.Error("the store was reached")
			}
		})
	}
}

func TestMovementErrorsHaveTheirOwnCodes(t *testing.T) {
	mv := uuid.New()
	body := fmt.Sprintf(`{"movement":{"id":%q,"stage":"fail"}}`, mv)
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: wrapped", domain.ErrMovementStageInvalid), 409, httpx.CodeMovementStageInvalid},
		{fmt.Errorf("%w: wrapped", domain.ErrMovementClosed), 409, httpx.CodeMovementClosed},
		{fmt.Errorf("%w: wrapped", domain.ErrMovementRequired), 422, httpx.CodeMovementRequired},
		{fmt.Errorf("%w: wrapped", domain.ErrMovementTransitOverdrawn), 422, httpx.CodeMovementTransitOverdrawn},
		{fmt.Errorf("movement %s: %w", mv, app.ErrNotFound), 404, httpx.CodeNotFound},
		{fmt.Errorf("%w: movement belongs to another ledger", app.ErrValidation), 400, httpx.CodeValidationFailed},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			status, code, _ := doJSON(t, &taggedStore{err: c.err}, "POST", "/v1/transactions/"+uuid.NewString()+"/reverse", body)
			if status != c.status || code != c.code {
				t.Errorf("status = %d %q, want %d %q", status, code, c.status, c.code)
			}
		})
	}
}

// closeStore answers a close with a movement closed holding a residual.
type closeStore struct {
	fakeStore
	outcome domain.MovementStatus
}

func (s *closeStore) CloseMovement(_ context.Context, _, id uuid.UUID, outcome domain.MovementStatus, now time.Time) (domain.Movement, error) {
	s.outcome = outcome
	return domain.Movement{ID: id, Status: outcome, ClosedAt: &now,
		TransitResidual: []money.Amount{{Asset: "USD", Units: 400}}}, nil
}

// Step 3: POST /v1/movements/{id}/close takes an outcome and returns the
// movement with its residual; the hold writes take neither close nor correct.
func TestCloseMovementEndpoint(t *testing.T) {
	id := uuid.NewString()
	store := &closeStore{}
	status, code, out := doJSON(t, store, "POST", "/v1/movements/"+id+"/close", `{"outcome":"failed"}`)
	if status != 200 || store.outcome != domain.MovementFailed {
		t.Fatalf("close = %d (%s), store saw %q", status, code, store.outcome)
	}
	residual, _ := out["transit_residual"].([]any)
	if out["status"] != "failed" || len(residual) != 1 || residual[0].(map[string]any)["amount"] != "400" {
		t.Errorf("response = %v", out)
	}
	for _, body := range []string{`{"outcome":"captured"}`, `{}`, `{"outcome":"failed","extra":1}`} {
		store := &closeStore{}
		if status, code, _ := doJSON(t, store, "POST", "/v1/movements/"+id+"/close", body); status != 400 || code != httpx.CodeValidationFailed || store.outcome != "" {
			t.Errorf("%s: %d (%s), store saw %q", body, status, code, store.outcome)
		}
	}
	mv := uuid.New()
	for name, body := range map[string]string{
		"close":   fmt.Sprintf(`{"account_id":%q,"idempotency_key":"h","amount":{"asset":"USD","amount":"1"},"movement":{"id":%q,"stage":"authorize","close":"cancelled"}}`, uuid.New(), mv),
		"correct": fmt.Sprintf(`{"account_id":%q,"idempotency_key":"h","amount":{"asset":"USD","amount":"1"},"movement":{"id":%q,"stage":"correct","reason":"x"}}`, uuid.New(), mv),
	} {
		store := &taggedStore{}
		if status, code, _ := doJSON(t, store, "POST", "/v1/holds", body); status != 400 || code != httpx.CodeValidationFailed {
			t.Errorf("hold with %s: %d (%s), want 400", name, status, code)
		}
	}
}
