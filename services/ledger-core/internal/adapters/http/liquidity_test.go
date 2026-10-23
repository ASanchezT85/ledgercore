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

// liquidity is liquid or claim, and a claim is for assets only: both are 400
// before the store is reached.
func TestAccountLiquidityIsValidated(t *testing.T) {
	handler, mint := newAuthzHarness(t)
	token := mint([]string{ident.ScopeLedgerRead, ident.ScopeLedgerWrite}, ident.DefaultAudiences())
	account := func(typ, liquidity string) string {
		return `{"ledger_id":"` + uuid.NewString() + `","name":"x:acct","type":"` + typ + `","normal_balance":"DEBIT","liquidity":"` + liquidity + `"}`
	}

	cases := []struct {
		name string
		body string
		want int
	}{
		{"claim on an asset", account("asset", "claim"), http.StatusCreated},
		{"liquid liability", account("liability", "liquid"), http.StatusCreated},
		{"claim on a liability", account("liability", "claim"), http.StatusBadRequest},
		{"unknown liquidity", account("asset", "maybe"), http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/accounts", strings.NewReader(c.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}
