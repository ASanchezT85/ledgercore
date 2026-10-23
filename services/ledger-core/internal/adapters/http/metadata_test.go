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

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// recordingStore is fakeStore that keeps the last transaction it was asked to
// create, to see the metadata that reached the store.
type recordingStore struct {
	fakeStore
	last *domain.Transaction
}

func (s *recordingStore) CreateTransaction(_ context.Context, t domain.Transaction) (domain.Transaction, bool, error) {
	*s.last = t
	return t, false, nil
}

func postTransaction(t *testing.T, store app.Store, metadata string) (int, string) {
	t.Helper()
	handler := NewRouter(app.NewService(store), func(context.Context) error { return nil }, "", true)
	body := `{"ledger_id":"` + uuid.NewString() + `","idempotency_key":"k1","metadata":` + metadata + `,
		"postings":[{"account_id":"` + uuid.NewString() + `","direction":"DEBIT","amount":{"asset":"USD","amount":"100"}},
		            {"account_id":"` + uuid.NewString() + `","direction":"CREDIT","amount":{"asset":"USD","amount":"100"}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/transactions", strings.NewReader(body))
	req.Header.Set("X-Tenant-Id", uuid.NewString())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var resp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp.Error.Code + "\n" + rec.Body.String()
}

func TestTransactionMetadataRejections(t *testing.T) {
	cases := []struct {
		name, metadata, secret, code string
	}{
		{"nested object", `{"customer":{"id":"c1"}}`, `"id"`, httpx.CodeMetadataNotScalar},
		{"array", `{"tags":["a","b"]}`, `"a"`, httpx.CodeMetadataNotScalar},
		{"null", `{"note":null}`, "", httpx.CodeMetadataNotScalar},
		{"email", `{"note":"ana.perez@example.com"}`, "ana.perez@example.com", httpx.CodeMetadataPII},
		{"card", `{"note":"4111 1111 1111 1111"}`, "4111", httpx.CodeMetadataPII},
		{"card as a number", `{"note":4111111111111111}`, "4111", httpx.CodeMetadataPII},
		{"phone", `{"note":"+1 (555) 123-4567"}`, "555", httpx.CodeMetadataPII},
		{"iban", `{"note":"DE89 3704 0044 0532 0130 00"}`, "DE89", httpx.CodeMetadataPII},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, out := postTransaction(t, fakeStore{}, c.metadata)
			code, body, _ := strings.Cut(out, "\n")
			if status != http.StatusUnprocessableEntity || code != c.code {
				t.Fatalf("status %d code %q, want 422 %q: %s", status, code, c.code, body)
			}
			if c.secret != "" && strings.Contains(body, c.secret) {
				t.Fatalf("response echoes the rejected value: %s", body)
			}
		})
	}
}

func TestTransactionMetadataScalarsBecomeStrings(t *testing.T) {
	var got domain.Transaction
	status, out := postTransaction(t, &recordingStore{last: &got}, `{"order":"ord_1","amount":10.50,"retry":true}`)
	if status != http.StatusCreated {
		t.Fatalf("status %d: %s", status, out)
	}
	want := map[string]string{"order": "ord_1", "amount": "10.50", "retry": "true"}
	for k, v := range want {
		if got.Metadata[k] != v {
			t.Errorf("metadata[%s] = %q, want %q", k, got.Metadata[k], v)
		}
	}
}
