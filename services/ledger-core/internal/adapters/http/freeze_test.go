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

// freeze and unfreeze need the write scope and a reason; the mode is checked
// before anything reaches the store.
func TestFreezeRequestValidation(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	aud := ident.DefaultAudiences()
	readOnly := mint([]string{ident.ScopeLedgerRead}, aud)
	write := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, aud)
	post := func(token, action, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/accounts/"+uuid.NewString()+"/"+action, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	cases := []struct {
		name         string
		token        string
		action, body string
		want         int
	}{
		{"freeze with a read-only token", readOnly, "freeze", `{"reason":"court order"}`, http.StatusForbidden},
		{"unfreeze with a read-only token", readOnly, "unfreeze", `{"reason":"cleared"}`, http.StatusForbidden},
		{"freeze all by default", write, "freeze", `{"reason":"court order"}`, http.StatusOK},
		{"freeze debits", write, "freeze", `{"mode":"debits","reason":"court order","case_ref":"CASE-7"}`, http.StatusOK},
		{"freeze credits in capitals", write, "freeze", `{"mode":"CREDITS","reason":"court order"}`, http.StatusOK},
		{"freeze without a reason", write, "freeze", `{"mode":"all"}`, http.StatusBadRequest},
		{"freeze with a blank reason", write, "freeze", `{"reason":"   "}`, http.StatusBadRequest},
		{"freeze with an oversized reason", write, "freeze", `{"reason":"` + strings.Repeat("x", 1025) + `"}`, http.StatusBadRequest},
		{"freeze with a reason at the limit", write, "freeze", `{"reason":"` + strings.Repeat("x", 1024) + `"}`, http.StatusOK},
		{"freeze with an unknown mode", write, "freeze", `{"mode":"outflows","reason":"court order"}`, http.StatusBadRequest},
		{"freeze with an oversized case_ref", write, "freeze", `{"reason":"r","case_ref":"` + strings.Repeat("c", 129) + `"}`, http.StatusBadRequest},
		{"freeze with an unknown field", write, "freeze", `{"reason":"r","status":"frozen"}`, http.StatusBadRequest},
		{"unfreeze", write, "unfreeze", `{"reason":"cleared","case_ref":"CASE-7"}`, http.StatusOK},
		{"unfreeze without a reason", write, "unfreeze", `{}`, http.StatusBadRequest},
		{"unfreeze takes no mode", write, "unfreeze", `{"mode":"debits","reason":"cleared"}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := post(c.token, c.action, c.body); got != c.want {
				t.Errorf("status = %d, want %d", got, c.want)
			}
		})
	}
}

// The provider freeze takes the same body and the same scope as the account
// freeze, plus a provider in the path.
func TestFreezeProviderRequestValidation(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	aud := ident.DefaultAudiences()
	readOnly := mint([]string{ident.ScopeLedgerRead}, aud)
	write := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, aud)
	post := func(token, ledger, action, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/ledgers/"+ledger+"/providers/psp_z/"+action, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	id := uuid.NewString()
	cases := []struct {
		name                  string
		token, ledger, action string
		body                  string
		want                  int
	}{
		{"freeze with a read-only token", readOnly, id, "freeze", `{"reason":"insolvency"}`, http.StatusForbidden},
		{"unfreeze with a read-only token", readOnly, id, "unfreeze", `{"reason":"cleared"}`, http.StatusForbidden},
		{"freeze all by default", write, id, "freeze", `{"reason":"insolvency"}`, http.StatusOK},
		{"freeze debits with a case", write, id, "freeze", `{"mode":"debits","reason":"insolvency","case_ref":"CASE-12"}`, http.StatusOK},
		{"freeze without a reason", write, id, "freeze", `{"mode":"all"}`, http.StatusBadRequest},
		{"freeze with an unknown mode", write, id, "freeze", `{"mode":"outflows","reason":"r"}`, http.StatusBadRequest},
		{"freeze with an unknown field", write, id, "freeze", `{"reason":"r","status":"frozen"}`, http.StatusBadRequest},
		{"freeze on a ledger that is not a uuid", write, "nope", "freeze", `{"reason":"r"}`, http.StatusBadRequest},
		{"unfreeze", write, id, "unfreeze", `{"reason":"cleared"}`, http.StatusOK},
		{"unfreeze without a reason", write, id, "unfreeze", `{}`, http.StatusBadRequest},
		{"unfreeze takes no mode", write, id, "unfreeze", `{"mode":"debits","reason":"cleared"}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := post(c.token, c.ledger, c.action, c.body); got != c.want {
				t.Errorf("status = %d, want %d", got, c.want)
			}
		})
	}
}

// The provider hold (6.4) needs the write scope and takes no account: the route
// picks custody(P), so account_id and ledger_id in the body are refused.
func TestProviderHoldRequestValidation(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	aud := ident.DefaultAudiences()
	readOnly := mint([]string{ident.ScopeLedgerRead}, aud)
	write := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, aud)
	post := func(token, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/ledgers/"+uuid.NewString()+"/providers/psp_z/holds", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	ok := `"idempotency_key":"d-1","amount":{"asset":"USD","amount":"100"}`
	cases := []struct {
		name, token, body string
		want              int
	}{
		{"read-only token", readOnly, `{` + ok + `}`, http.StatusForbidden},
		{"account_id is the route's job", write, `{"account_id":"` + uuid.NewString() + `",` + ok + `}`, http.StatusBadRequest},
		{"ledger_id is the route's job", write, `{"ledger_id":"` + uuid.NewString() + `",` + ok + `}`, http.StatusBadRequest},
		{"unknown field", write, `{"provider":"x",` + ok + `}`, http.StatusBadRequest},
		{"bad amount", write, `{"idempotency_key":"d-1","amount":{"asset":"USD","amount":"1.5"}}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := post(c.token, c.body); got != c.want {
				t.Errorf("status = %d, want %d", got, c.want)
			}
		})
	}
}
