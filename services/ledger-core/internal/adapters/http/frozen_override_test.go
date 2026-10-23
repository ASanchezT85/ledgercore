// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
)

// frozen_override needs its own scope and a reason: a write-only token is 403,
// a missing or oversized reason is 400, and a bad request never reaches the store.
func TestFrozenOverrideScopeAndReason(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	aud := ident.DefaultAudiences()
	writeOnly := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, aud)
	withOverride := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite, ident.ScopeLedgerFrozenOverride}, aud)

	acct1, acct2 := uuid.NewString(), uuid.NewString()
	create := func(extra string) string {
		return `{"ledger_id":"` + uuid.NewString() + `","idempotency_key":"k-` + uuid.NewString() + `",` + extra + `
			"postings":[
				{"account_id":"` + acct1 + `","direction":"debit","amount":{"asset":"USD","amount":"100"}},
				{"account_id":"` + acct2 + `","direction":"credit","amount":{"asset":"USD","amount":"100"}}]}`
	}
	post := func(token, path, body string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	reversePath := "/v1/transactions/" + uuid.NewString() + "/reverse"

	cases := []struct {
		name  string
		token string
		path  string
		body  string
		want  int
	}{
		{"transaction without the scope", writeOnly, "/v1/transactions", create(`"frozen_override":{"reason":"bank paid it"},`), http.StatusForbidden},
		{"transaction with the scope", withOverride, "/v1/transactions", create(`"frozen_override":{"reason":"bank paid it"},`), http.StatusCreated},
		{"transaction without override needs no scope", writeOnly, "/v1/transactions", create(``), http.StatusCreated},
		{"transaction with a missing reason", withOverride, "/v1/transactions", create(`"frozen_override":{},`), http.StatusBadRequest},
		{"transaction with a blank reason", withOverride, "/v1/transactions", create(`"frozen_override":{"reason":"   "},`), http.StatusBadRequest},
		{"transaction with an oversized reason", withOverride, "/v1/transactions", create(`"frozen_override":{"reason":"` + strings.Repeat("x", 1025) + `"},`), http.StatusBadRequest},
		{"transaction with a reason at the limit", withOverride, "/v1/transactions", create(`"frozen_override":{"reason":"` + strings.Repeat("x", 1024) + `"},`), http.StatusCreated},
		{"draft with override", withOverride, "/v1/transactions", create(`"status":"draft","frozen_override":{"reason":"bank paid it"},`), http.StatusBadRequest},
		{"reverse without the scope", writeOnly, reversePath, `{"frozen_override":{"reason":"chargeback"}}`, http.StatusForbidden},
		{"reverse with the scope", withOverride, reversePath, `{"frozen_override":{"reason":"chargeback"}}`, http.StatusCreated},
		{"reverse with a missing reason", withOverride, reversePath, `{"frozen_override":{}}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := post(c.token, c.path, c.body); got != c.want {
				t.Errorf("status = %d, want %d", got, c.want)
			}
		})
	}
}
