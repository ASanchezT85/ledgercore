// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// TestMapErrKeepsSchemaNamesOut: the driver's message and constraint name name
// tables and columns; mapErr must keep them out of the error a client can see.
func TestMapErrKeepsSchemaNamesOut(t *testing.T) {
	cases := []struct {
		pg   pgconn.PgError
		want error
	}{
		{pgconn.PgError{Code: "23505", ConstraintName: "accounts_tenant_code_key", Message: `duplicate key value violates unique constraint "accounts_tenant_code_key"`}, app.ErrConflict},
		{pgconn.PgError{Code: "23503", ConstraintName: "postings_account_fk", Message: `insert violates foreign key "postings_account_fk"`}, app.ErrNotFound},
		{pgconn.PgError{Code: "23514", ConstraintName: "some_unmapped_check", Message: `new row for relation "ledger.accounts" violates check constraint`}, app.ErrValidation},
		{pgconn.PgError{Code: "23514", ConstraintName: "transaction_period_closed", Message: `new row for relation "ledger.transactions" violates check constraint`}, domain.ErrPeriodClosed},
	}
	for _, c := range cases {
		pg := c.pg
		got := mapErr(&pg)
		if !errors.Is(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.pg.ConstraintName, got, c.want)
		}
		for _, leak := range []string{"ledger.", "_key", "_fk", "some_unmapped_check", "violates"} {
			if strings.Contains(got.Error(), leak) {
				t.Errorf("%s: error %q leaks %q", c.pg.ConstraintName, got, leak)
			}
		}
	}
}
