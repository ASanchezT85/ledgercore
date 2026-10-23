// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// createAccount creates a permissive account and returns it as stored, with
// its derived Postable flag.
func createAccount(t *testing.T, s *Store, f fixture, ledgerID uuid.UUID, path string) (domain.Account, error) {
	t.Helper()
	provider, _ := domain.ProviderOf(path, nil) // the inference CreateAccount applies
	return s.CreateAccount(context.Background(), domain.Account{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: ledgerID,
		Name: path, Path: path, Provider: provider, Type: domain.AccountAsset, NormalBalance: domain.NormalDebit,
		Status: domain.AccountActive, AllowNegative: true, CreatedAt: time.Now().UTC(),
	})
}

func mustAccount(t *testing.T, s *Store, f fixture, path string) domain.Account {
	t.Helper()
	a, err := createAccount(t, s, f, f.ledger.ID, path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	return a
}

func TestParentAccountIsAnAggregate(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s) // includes the leaf assets:cash
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil {
		t.Fatalf("fund: %v", err)
	}

	// "assets" arrives after its child: it is born an aggregate.
	assets := mustAccount(t, s, f, "assets")
	if assets.Postable {
		t.Fatal("assets has a child (assets:cash) and must not be postable")
	}
	bank := mustAccount(t, s, f, "assets:bank")
	if !bank.Postable {
		t.Fatal("assets:bank has no children yet and must be postable")
	}
	usd := mustAccount(t, s, f, "assets:bank:usd")
	if got, _ := s.GetAccount(ctx, f.tenantID, bank.ID); got.Postable {
		t.Fatal("assets:bank gained a child and must stop being postable")
	}
	if !usd.Postable {
		t.Fatal("leaf assets:bank:usd must be postable")
	}

	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, usd, f.fees, 500)); err != nil {
		t.Fatalf("post to leaf: %v", err)
	}

	// Postings and holds on an aggregate are refused, and nothing is written.
	events0 := countOutbox(t, pool, f.tenantID, events.TopicTransactionPosted)
	for _, parent := range []domain.Account{assets, bank} {
		_, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, parent, f.fees, 1))
		if !errors.Is(err, domain.ErrNotPostable) {
			t.Errorf("post to %s = %v, want ErrNotPostable", parent.Path, err)
		}
		_, _, err = s.CreateTransaction(ctx, move(f, domain.TransactionDraft, parent, f.fees, 1))
		if !errors.Is(err, domain.ErrNotPostable) {
			t.Errorf("draft on %s = %v, want ErrNotPostable", parent.Path, err)
		}
		now := time.Now().UTC()
		_, _, err = s.CreateHold(ctx, domain.Hold{
			ID: uuid.New(), TenantID: f.tenantID, AccountID: parent.ID, IdempotencyKey: "h-" + uuid.NewString(),
			Amount: money.Amount{Asset: "USD", Units: 1}, Status: domain.HoldActive,
			ExpiresAt: now.Add(time.Hour), CreatedAt: now,
		})
		if !errors.Is(err, domain.ErrNotPostable) {
			t.Errorf("hold on %s = %v, want ErrNotPostable", parent.Path, err)
		}
	}
	if n := countOutbox(t, pool, f.tenantID, events.TopicTransactionPosted); n != events0 {
		t.Errorf("posted events = %d, want %d", n, events0)
	}

	// The aggregate balance is the sum of the subtree, read on demand.
	if b := balanceFor(t, s, f.tenantID, assets.ID, "USD"); b.PostedNet(domain.NormalDebit) != 10500 || b.Version != 2 {
		t.Errorf("assets = posted %d version %d, want 10500 (cash 10000 + bank:usd 500) and 2", b.PostedNet(domain.NormalDebit), b.Version)
	}
	if b := balanceFor(t, s, f.tenantID, bank.ID, "USD"); b.PostedNet(domain.NormalDebit) != 500 {
		t.Errorf("assets:bank = %d, want 500", b.PostedNet(domain.NormalDebit))
	}
	// A shared prefix without ":" is not part of the tree.
	sibling := mustAccount(t, s, f, "assetsx")
	if !sibling.Postable {
		t.Error("assetsx is not under assets and has no children")
	}

	// The trial balance stays leaf-only: aggregates would count twice.
	tb, err := s.TrialBalance(ctx, f.tenantID, f.ledger.ID, nil, nil)
	if err != nil {
		t.Fatalf("trial balance: %v", err)
	}
	for _, r := range tb.Rows {
		if r.AccountID == assets.ID || r.AccountID == bank.ID {
			t.Errorf("trial balance has a row for aggregate %s", r.AccountName)
		}
	}
	for _, tot := range tb.Totals {
		if !tot.Balanced {
			t.Errorf("trial balance %s unbalanced: %+v", tot.Asset, tot)
		}
	}
}

func TestChildUnderAccountWithActivityIsRejected(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil {
		t.Fatalf("fund: %v", err)
	}

	// assets:cash has postings: it can never become a parent, at any depth.
	for _, path := range []string{"assets:cash:usd", "assets:cash:usd:sub"} {
		if _, err := createAccount(t, s, f, f.ledger.ID, path); !errors.Is(err, domain.ErrParentHasActivity) {
			t.Errorf("create %s = %v, want ErrParentHasActivity", path, err)
		}
	}
	if got, _ := s.GetAccount(ctx, f.tenantID, f.cash.ID); !got.Postable {
		t.Error("a rejected child must not turn assets:cash into an aggregate")
	}

	// A draft is activity too: posting it later must still be possible.
	float := mustAccount(t, s, f, "assets:float")
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionDraft, float, f.fees, 10)); err != nil {
		t.Fatalf("draft: %v", err)
	}
	if _, err := createAccount(t, s, f, f.ledger.ID, "assets:float:x"); !errors.Is(err, domain.ErrParentHasActivity) {
		t.Errorf("child of an account with a draft = %v, want ErrParentHasActivity", err)
	}

	// An account with no activity can be slotted in between existing ones.
	leaf := mustAccount(t, s, f, "equity:pool:a")
	pool := mustAccount(t, s, f, "equity:pool")
	if pool.Postable {
		t.Error("equity:pool sits above equity:pool:a and must not be postable")
	}
	if got, _ := s.GetAccount(ctx, f.tenantID, leaf.ID); !got.Postable {
		t.Error("equity:pool:a stays a leaf")
	}
}

// A posting to X and the creation of X:child race. Whatever the interleaving,
// at most one of them may win: never a parent with postings.
func TestConcurrentChildAndPostingSerialise(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	for i := range 20 {
		x := mustAccount(t, s, f, fmt.Sprintf("race:%d", i))
		var wg sync.WaitGroup
		var postErr, childErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, postErr = s.CreateTransaction(ctx, move(f, domain.TransactionPosted, x, f.fees, 1))
		}()
		go func() {
			defer wg.Done()
			_, childErr = createAccount(t, s, f, f.ledger.ID, x.Path+":child")
		}()
		wg.Wait()
		switch {
		case postErr == nil && childErr == nil:
			t.Fatalf("round %d: both the posting and the child committed", i)
		case postErr == nil && !errors.Is(childErr, domain.ErrParentHasActivity):
			t.Fatalf("round %d: child = %v, want ErrParentHasActivity", i, childErr)
		case childErr == nil && !errors.Is(postErr, domain.ErrNotPostable):
			t.Fatalf("round %d: posting = %v, want ErrNotPostable", i, postErr)
		case postErr != nil && childErr != nil:
			t.Fatalf("round %d: both failed: %v / %v", i, postErr, childErr)
		}
	}
}

func TestPostingCannotCrossLedgersInDatabase(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	other := domain.Ledger{ID: uuid.New(), TenantID: f.tenantID, Name: "other", Environment: "sandbox", CreatedAt: time.Now().UTC()}
	if err := s.CreateLedger(ctx, other); err != nil {
		t.Fatalf("create ledger: %v", err)
	}
	alien, err := createAccount(t, s, f, other.ID, "assets:alien")
	if err != nil {
		t.Fatalf("create alien: %v", err)
	}

	// The API path refuses it before the database is asked.
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, alien, f.fees, 1)); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("cross-ledger via store = %v, want ErrValidation", err)
	}

	// Direct SQL: a draft in f.ledger (drafts skip the balance guard, so the
	// only thing judging the posting is the schema).
	insert := func(postingLedger, accountID uuid.UUID, withLedger bool) error {
		return pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
			txID := uuid.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO transactions (id, tenant_id, ledger_id, idempotency_key, status, effective_at, created_at)
				VALUES ($1, $2, $3, $4, 'draft', now(), now())`,
				txID, f.tenantID, f.ledger.ID, "direct-"+uuid.NewString()); err != nil {
				return err
			}
			if !withLedger {
				_, err := tx.Exec(ctx, `
					INSERT INTO postings (id, tenant_id, transaction_id, account_id, direction, asset, amount, created_at)
					VALUES ($1, $2, $3, $4, 'DEBIT', 'USD', 100, now())`,
					uuid.New(), f.tenantID, txID, accountID)
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO postings (id, tenant_id, ledger_id, transaction_id, account_id, direction, asset, amount, created_at)
				VALUES ($1, $2, $3, $4, $5, 'DEBIT', 'USD', 100, now())`,
				uuid.New(), f.tenantID, postingLedger, txID, accountID)
			return err
		})
	}
	wantPg := func(name, code, constraint string, err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != code || (constraint != "" && pgErr.ConstraintName != constraint) {
			t.Errorf("%s: got %v, want SQLSTATE %s on %q", name, err, code, constraint)
		}
	}
	wantPg("account of another ledger", "23503", "postings_account_ledger_fkey",
		insert(f.ledger.ID, alien.ID, true))
	wantPg("ledger_id of the account, not the transaction", "23503", "postings_transaction_ledger_fkey",
		insert(other.ID, alien.ID, true))
	wantPg("ledger_id omitted", "23502", "", insert(uuid.Nil, alien.ID, false))

	// Positive control: same ledger everywhere commits.
	if err := insert(f.ledger.ID, f.cash.ID, true); err != nil {
		t.Fatalf("same-ledger direct insert: %v", err)
	}
}
