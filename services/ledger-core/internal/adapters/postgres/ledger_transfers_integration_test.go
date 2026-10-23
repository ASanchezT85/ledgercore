// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

type transferFixture struct {
	a, b     fixture
	svc      *app.Service
	dueFromB domain.Account // ledger a: asset, what b owes a
	dueToA   domain.Account // ledger b: liability, what b owes a
}

// newTransferFixture: two ledgers of one tenant, each with its inter-ledger
// account; ledger a's cash holds 500.00.
func newTransferFixture(t *testing.T, s *Store) transferFixture {
	t.Helper()
	ctx := context.Background()
	f := transferFixture{a: newFixture(t, s), svc: app.NewService(s)}
	f.b = newLedgerFixture(t, s, f.a.tenantID, "subsidiary")
	if _, _, err := s.CreateTransaction(ctx, move(f.a, domain.TransactionPosted, f.a.cash, f.a.wallet, 50000)); err != nil {
		t.Fatalf("fund a's cash: %v", err)
	}
	f.dueFromB = mustAccount(t, s, f.a, "assets:due-from:subsidiary")
	var err error
	f.dueToA, err = s.CreateAccount(ctx, domain.Account{
		ID: uuid.New(), TenantID: f.a.tenantID, LedgerID: f.b.ledger.ID, Name: "liabilities:due-to:main",
		Path: "liabilities:due-to:main", Type: domain.AccountLiability, NormalBalance: domain.NormalCredit,
		Status: domain.AccountActive, CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("create due-to: %v", err)
	}
	return f
}

// pay: ledger a pays out of its cash into ledger b's cash; b now owes a.
func (f transferFixture) pay(key string, out, in int64) app.CreateLedgerTransferInput {
	return app.CreateLedgerTransferInput{
		IdempotencyKey: key, Reference: "intercompany-1",
		Source: app.TransferSideInput{LedgerID: f.a.ledger.ID, DueAccountID: f.dueFromB.ID, Postings: []app.PostingInput{
			legIn(f.dueFromB.ID, domain.DirectionDebit, "USD", out), legIn(f.a.cash.ID, domain.DirectionCredit, "USD", out)}},
		Target: app.TransferSideInput{LedgerID: f.b.ledger.ID, DueAccountID: f.dueToA.ID, Postings: []app.PostingInput{
			legIn(f.b.cash.ID, domain.DirectionDebit, "USD", in), legIn(f.dueToA.ID, domain.DirectionCredit, "USD", in)}},
	}
}

func TestLedgerTransferIsACorrelatedPair(t *testing.T) {
	s, pool := newTestStore(t)
	f := newTransferFixture(t, s)
	ctx := context.Background()

	tr, replayed, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("ic-1", 10000, 10000))
	if err != nil || replayed {
		t.Fatalf("create = (%v, %v)", replayed, err)
	}
	for name, side := range map[string]domain.TransferSide{"source": tr.Source, "target": tr.Target} {
		tx := side.Transaction
		if tx.TransferID == nil || *tx.TransferID != tr.ID || tx.LedgerID != side.LedgerID ||
			tx.IdempotencyKey != "ic-1/"+name || tx.Status != domain.TransactionPosted {
			t.Errorf("%s side = %+v", name, tx)
		}
	}
	if b := balanceFor(t, s, f.a.tenantID, f.dueFromB.ID, "USD"); b.PostedNet(domain.NormalDebit) != 10000 {
		t.Errorf("due from b = %d, want 10000", b.PostedNet(domain.NormalDebit))
	}
	if b := balanceFor(t, s, f.a.tenantID, f.dueToA.ID, "USD"); b.PostedNet(domain.NormalCredit) != 10000 {
		t.Errorf("due to a = %d, want 10000", b.PostedNet(domain.NormalCredit))
	}

	again, replayed, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("ic-1", 10000, 10000))
	if err != nil || !replayed || again.ID != tr.ID || again.Target.Transaction.ID != tr.Target.Transaction.ID {
		t.Fatalf("replay = (%+v, %v, %v)", again, replayed, err)
	}
	if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("ic-1", 500, 500)); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Fatalf("reused key = %v, want ErrIdempotencyConflict", err)
	}
	got, err := f.svc.GetLedgerTransfer(ctx, f.a.tenantID, tr.ID)
	if err != nil || got.Source.Transaction.ID != tr.Source.Transaction.ID || got.Target.DueAccountID != f.dueToA.ID {
		t.Fatalf("get = (%+v, %v)", got, err)
	}

	// Correlation is in the hash of both sides; both chains verify.
	for _, side := range []domain.TransferSide{tr.Source, tr.Target} {
		var canonical string
		if err := pgxutil.WithTenantTx(ctx, pool, f.a.tenantID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT entry_canonical(id, journal_number, prev_hash) FROM transactions WHERE id = $1`,
				side.Transaction.ID).Scan(&canonical)
		}); err != nil {
			t.Fatalf("canonical: %v", err)
		}
		if !strings.HasPrefix(canonical, "ledgercore.entry.v5\n") || !strings.Contains(canonical, "\nreverses=\ntransfer="+tr.ID.String()+"\nreference=") {
			t.Errorf("canonical form:\n%s", canonical)
		}
		if _, breaks, err := s.VerifyChain(ctx, f.a.tenantID, side.LedgerID); err != nil || len(breaks) != 0 {
			t.Errorf("verify chain = (%v, %v)", breaks, err)
		}
	}
}

func TestLedgerTransferRejectsWithoutWriting(t *testing.T) {
	s, pool := newTestStore(t)
	f := newTransferFixture(t, s)
	ctx := context.Background()

	oneLedger := f.pay("one", 100, 100)
	oneLedger.Target = oneLedger.Source
	foreign := f.pay("foreign", 100, 100)
	foreign.Source.Postings[1].AccountID = f.b.cash.ID // an account of ledger b in ledger a's side
	for name, c := range map[string]struct {
		in   app.CreateLedgerTransferInput
		want error
	}{
		"sides differ by a unit":      {f.pay("off", 10000, 9999), domain.ErrTransferUnbalanced},
		"one ledger":                  {oneLedger, domain.ErrInvalidTransfer},
		"posting in the other ledger": {foreign, app.ErrValidation},
	} {
		if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	var n int
	if err := pgxutil.WithTenantTx(ctx, pool, f.a.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM ledger_transfers`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("transfers written = %d (%v), want 0", n, err)
	}
}

func TestLedgerTransferDatabaseGuards(t *testing.T) {
	s, pool := newTestStore(t)
	f := newTransferFixture(t, s)
	ctx := context.Background()
	tr, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("guards", 100, 100))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	exec := func(stmts ...string) error {
		return pgxutil.WithTenantTx(ctx, pool, f.a.tenantID, func(tx pgx.Tx) error {
			for _, sql := range stmts {
				if _, err := tx.Exec(ctx, sql); err != nil {
					return err
				}
			}
			return nil
		})
	}
	wantConstraint := func(name, constraint string, err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != constraint {
			t.Errorf("%s: %v, want %s", name, err, constraint)
		}
	}
	id := "'" + tr.ID.String() + "'"
	for name, sql := range map[string]string{
		"edit transfer":   `UPDATE ledger_transfers SET reference = 'x' WHERE id = ` + id,
		"delete transfer": `DELETE FROM ledger_transfers WHERE id = ` + id,
		"leave transfer":  `UPDATE transactions SET transfer_id = NULL WHERE transfer_id = ` + id,
	} {
		if err := exec(sql); err == nil {
			t.Errorf("%s: committed, want refused", name)
		}
	}

	// A third member, written directly: the pair check refuses it at COMMIT.
	wantConstraint("third member", "ledger_transfer_pair", exec(`
		INSERT INTO transactions (id, tenant_id, ledger_id, idempotency_key, status, effective_at, created_at, transfer_id)
		VALUES (gen_random_uuid(), '`+f.a.tenantID.String()+`', '`+f.a.ledger.ID.String()+`', 'third-`+uuid.NewString()+`',
			'draft', now(), now(), `+id+`)`))

	// A header with no members, written directly.
	wantConstraint("lonely header", "ledger_transfer_pair", exec(`
		INSERT INTO ledger_transfers (id, tenant_id, idempotency_key, request_hash, source_ledger_id, source_due_account_id,
			target_ledger_id, target_due_account_id)
		VALUES (gen_random_uuid(), '`+f.a.tenantID.String()+`', 'lonely-`+uuid.NewString()+`', '\x00',
			'`+f.a.ledger.ID.String()+`', '`+f.dueFromB.ID.String()+`', '`+f.b.ledger.ID.String()+`', '`+f.dueToA.ID.String()+`')`))
}
