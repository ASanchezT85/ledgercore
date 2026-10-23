// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// move builds a two-leg USD transaction: debit `from`, credit `to`. In the
// fixture the wallet is credit-normal, so debiting it spends from it.
func move(f fixture, status domain.TransactionStatus, from, to domain.Account, units int64) domain.Transaction {
	now := time.Now().UTC()
	t := domain.Transaction{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
		IdempotencyKey: "mv-" + uuid.NewString(), Status: status,
		EffectiveAt: now, CreatedAt: now,
		Postings: []domain.Posting{
			{ID: uuid.New(), AccountID: from.ID, Direction: domain.DirectionDebit,
				Amount: money.Amount{Asset: "USD", Units: units}},
			{ID: uuid.New(), AccountID: to.ID, Direction: domain.DirectionCredit,
				Amount: money.Amount{Asset: "USD", Units: units}},
		},
	}
	if status == domain.TransactionPosted {
		t.PostedAt = &now
	}
	return t
}

func setAccountStatus(t *testing.T, pool *pgxpool.Pool, f fixture, a domain.Account, status string) {
	t.Helper()
	err := pgxutil.WithTenantTx(context.Background(), pool, f.tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `UPDATE accounts SET status = $2 WHERE id = $1`, a.ID, status)
		return err
	})
	if err != nil {
		t.Fatalf("set status %s: %v", status, err)
	}
}

func extraAccount(t *testing.T, s *Store, f fixture, name string, typ domain.AccountType, nb domain.NormalBalance, allowNegative bool) domain.Account {
	t.Helper()
	provider, _ := domain.ProviderOf(name, nil) // the inference CreateAccount applies
	a := domain.Account{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
		Name: name, Path: name, Provider: provider, Type: typ, NormalBalance: nb,
		Status: domain.AccountActive, AllowNegative: allowNegative, CreatedAt: time.Now().UTC(),
	}
	if _, err := s.CreateAccount(context.Background(), a); err != nil {
		t.Fatalf("create account %s: %v", name, err)
	}
	return a
}

func TestOverdraftPolicyOnPost(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s) // every fixture account has allow_negative = false
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil {
		t.Fatalf("fund: %v", err)
	}
	// Wallet: 9700. Spending exactly all of it is fine.
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 9700)); err != nil {
		t.Fatalf("spend to zero: %v", err)
	}
	events0 := countOutbox(t, pool, f.tenantID, events.TopicTransactionPosted)

	// One more unit is rejected, and nothing of it is written.
	_, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 1))
	if !errors.Is(err, domain.ErrOverdraft) {
		t.Fatalf("overdraft = %v, want ErrOverdraft", err)
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.PostedNet(domain.NormalCredit) != 0 {
		t.Errorf("wallet posted = %d after rejected spend, want 0", b.PostedNet(domain.NormalCredit))
	}
	if n := countOutbox(t, pool, f.tenantID, events.TopicTransactionPosted); n != events0 {
		t.Errorf("posted events = %d, want %d (rejected tx emits nothing)", n, events0)
	}

	// An account that allows it can go negative.
	world := extraAccount(t, s, f, "liabilities:world", domain.AccountLiability, domain.NormalCredit, true)
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, world, f.fees, 500)); err != nil {
		t.Fatalf("permissive overdraft: %v", err)
	}
	if b := balanceFor(t, s, f.tenantID, world.ID, "USD"); b.PostedNet(domain.NormalCredit) != -500 {
		t.Errorf("world posted = %d, want -500", b.PostedNet(domain.NormalCredit))
	}
}

func TestOverdraftPolicyOnDraftPostAndReverse(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	fund, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)) // wallet 9700
	if err != nil {
		t.Fatalf("fund: %v", err)
	}

	// A draft does not move posted money, so it is accepted; posting it is not.
	draft, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionDraft, f.wallet, f.cash, 9800))
	if err != nil {
		t.Fatalf("draft: %v", err)
	}
	if _, err := s.PostTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC()); !errors.Is(err, domain.ErrOverdraft) {
		t.Fatalf("post overdrawing draft = %v, want ErrOverdraft", err)
	}
	if got, _ := s.GetTransaction(ctx, f.tenantID, draft.ID); got.Status != domain.TransactionDraft {
		t.Errorf("draft status = %s after rejected post, want draft", got.Status)
	}

	// Spend the wallet, then reversing the funding would take it negative.
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 9000)); err != nil {
		t.Fatalf("spend: %v", err)
	}
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, fund.ID, "", "", "", nil, nil, domain.ReversalScope{}, time.Now().UTC()); !errors.Is(err, domain.ErrOverdraft) {
		t.Fatalf("reverse into overdraft = %v, want ErrOverdraft", err)
	}
	if got, _ := s.GetTransaction(ctx, f.tenantID, fund.ID); got.Status != domain.TransactionPosted {
		t.Errorf("original status = %s after rejected reversal, want posted", got.Status)
	}
}

func TestOverdraftPolicyRespectsHolds(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil { // wallet 9700
		t.Fatalf("fund: %v", err)
	}
	now := time.Now().UTC()
	if _, _, err := s.CreateHold(ctx, domain.Hold{
		ID: uuid.New(), TenantID: f.tenantID, AccountID: f.wallet.ID, IdempotencyKey: "auth",
		Amount: money.Amount{Asset: "USD", Units: 5000}, Status: domain.HoldActive,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}); err != nil {
		t.Fatalf("hold: %v", err)
	}
	// Available is 4700: a 4800 spend would eat reserved funds.
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 4800)); !errors.Is(err, domain.ErrOverdraft) {
		t.Fatalf("spend into held funds = %v, want ErrOverdraft", err)
	}
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 4700)); err != nil {
		t.Fatalf("spend exactly available: %v", err)
	}
}

func TestPaymentSettlesItsHold(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil { // wallet 9700
		t.Fatalf("fund: %v", err)
	}
	newHold := func(key string, units int64) domain.Hold {
		now := time.Now().UTC()
		h, _, err := s.CreateHold(ctx, domain.Hold{
			ID: uuid.New(), TenantID: f.tenantID, AccountID: f.wallet.ID, IdempotencyKey: key,
			Amount: money.Amount{Asset: "USD", Units: units}, Status: domain.HoldActive,
			ExpiresAt: now.Add(time.Hour), CreatedAt: now,
		})
		if err != nil {
			t.Fatalf("hold %s: %v", key, err)
		}
		return h
	}
	hold := newHold("auth", 9700) // available 0

	// Without the link the payment would spend reserved funds.
	pay := move(f, domain.TransactionPosted, f.wallet, f.cash, 6000)
	if _, _, err := s.CreateTransaction(ctx, pay); !errors.Is(err, domain.ErrOverdraft) {
		t.Fatalf("unlinked payment = %v, want ErrOverdraft", err)
	}
	// A transaction that does not draw on the held account cannot settle it.
	unrelated := move(f, domain.TransactionPosted, f.cash, f.fees, 1)
	unrelated.HoldID = &hold.ID
	if _, _, err := s.CreateTransaction(ctx, unrelated); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("unrelated settlement = %v, want ErrValidation", err)
	}

	// Linked, it captures the hold in the same commit: partial capture, the
	// remainder of the reservation is released.
	captured0 := countOutbox(t, pool, f.tenantID, events.TopicHoldCaptured)
	pay.HoldID = &hold.ID
	paid, _, err := s.CreateTransaction(apiContext(t, "req-settle", "api_key:payer"), pay)
	if err != nil {
		t.Fatalf("settling payment: %v", err)
	}
	b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD")
	if b.Held != 0 || b.PostedNet(domain.NormalCredit) != 3700 {
		t.Errorf("wallet held=%d posted=%d, want held=0 posted=3700", b.Held, b.PostedNet(domain.NormalCredit))
	}
	got, err := s.GetHold(ctx, f.tenantID, hold.ID)
	if err != nil || got.Status != domain.HoldCaptured || got.CapturedTransactionID == nil || *got.CapturedTransactionID != paid.ID {
		t.Errorf("hold after settlement = %+v (%v), want captured and linked to %s", got, err, paid.ID)
	}
	if n := countOutbox(t, pool, f.tenantID, events.TopicHoldCaptured); n != captured0+1 {
		t.Errorf("hold.captured events = %d, want %d", n, captured0+1)
	}

	// Replay is idempotent; the same key with another hold is a conflict.
	if _, replayed, err := s.CreateTransaction(ctx, pay); err != nil || !replayed {
		t.Errorf("replay = (%v, %v), want replayed", replayed, err)
	}

	// The settlement is audited like a direct capture, once (the replay adds
	// nothing), by the caller, in the request.
	var captures []audit.Entry
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "hold.capture" && e.ResourceID == hold.ID.String() {
			captures = append(captures, e)
		}
	}
	if len(captures) != 1 {
		t.Fatalf("hold.capture audit rows = %d, want 1", len(captures))
	}
	c := captures[0]
	if c.Actor != "api_key:payer" || c.RequestID == nil || *c.RequestID != "req-settle" ||
		jsonField(t, c.Before, "status") != "active" || jsonField(t, c.After, "status") != "captured" ||
		jsonField(t, c.After, "transaction_id") != paid.ID.String() {
		t.Errorf("hold.capture row = %+v (before %s, after %s)", c, c.Before, c.After)
	}
	other := newHold("auth-2", 100)
	conflicting := pay
	conflicting.HoldID = &other.ID
	if _, _, err := s.CreateTransaction(ctx, conflicting); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, other hold = %v, want ErrIdempotencyConflict", err)
	}

	// A captured hold cannot be settled or captured again.
	again := move(f, domain.TransactionPosted, f.wallet, f.cash, 1)
	again.HoldID = &hold.ID
	if _, _, err := s.CreateTransaction(ctx, again); !errors.Is(err, app.ErrInvalidState) {
		t.Errorf("second settlement = %v, want ErrInvalidState", err)
	}
	if _, err := s.CaptureHold(ctx, f.tenantID, hold.ID, nil, nil, nil, time.Now().UTC()); !errors.Is(err, app.ErrInvalidState) {
		t.Errorf("capture after settlement = %v, want ErrInvalidState", err)
	}
}

func TestInactiveAccountsRejectMovements(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	fund, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000))
	if err != nil {
		t.Fatalf("fund: %v", err)
	}
	draft, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionDraft, f.wallet, f.cash, 100))
	if err != nil {
		t.Fatalf("draft: %v", err)
	}

	for _, status := range []string{domain.AccountFrozen, domain.AccountClosed} {
		t.Run(status, func(t *testing.T) {
			setAccountStatus(t, pool, f, f.wallet, status)
			defer setAccountStatus(t, pool, f, f.wallet, domain.AccountActive)

			now := time.Now().UTC()
			cases := map[string]error{}
			_, _, cases["create posted"] = s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 1))
			_, _, cases["create draft"] = s.CreateTransaction(ctx, move(f, domain.TransactionDraft, f.cash, f.wallet, 1))
			_, cases["post draft"] = s.PostTransaction(ctx, f.tenantID, draft.ID, now)
			_, _, cases["reverse"] = s.ReverseTransaction(ctx, f.tenantID, fund.ID, "", "", "", nil, nil, domain.ReversalScope{}, now)
			_, _, cases["hold"] = s.CreateHold(ctx, domain.Hold{
				ID: uuid.New(), TenantID: f.tenantID, AccountID: f.wallet.ID, IdempotencyKey: "h-" + status,
				Amount: money.Amount{Asset: "USD", Units: 1}, Status: domain.HoldActive,
				ExpiresAt: now.Add(time.Hour), CreatedAt: now,
			})
			for op, err := range cases {
				if !errors.Is(err, domain.ErrAccountInactive) {
					t.Errorf("%s on %s account = %v, want ErrAccountInactive", op, status, err)
				}
			}
		})
	}
	// Reactivated, the same draft posts normally.
	if _, err := s.PostTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC()); err != nil {
		t.Fatalf("post after reactivation: %v", err)
	}
}

// Two (or twenty) transactions racing for the same funds: the balance-row lock
// taken by the write serialises them, and each one judges the balance the
// previous winner left behind.
func TestConcurrentSpendsCannotShareABalance(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	payee := extraAccount(t, s, f, "liabilities:merchant", domain.AccountLiability, domain.NormalCredit, false)
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.cash, f.wallet, 1000)); err != nil {
		t.Fatalf("fund: %v", err)
	}

	const racers = 20
	var wg sync.WaitGroup
	errs := make(chan error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, payee, 600))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	accepted := 0
	for err := range errs {
		switch {
		case err == nil:
			accepted++
		case !errors.Is(err, domain.ErrOverdraft):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if accepted != 1 {
		t.Errorf("accepted = %d spends of 600 against 1000, want exactly 1", accepted)
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.PostedNet(domain.NormalCredit) != 400 {
		t.Errorf("wallet posted = %d, want 400", b.PostedNet(domain.NormalCredit))
	}
}

// Transfers in opposite directions between the same two accounts lock their
// balance rows in the same (sorted) order, so they never deadlock.
func TestOppositeTransfersDoNotDeadlock(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	a := extraAccount(t, s, f, "liabilities:a", domain.AccountLiability, domain.NormalCredit, true)
	b := extraAccount(t, s, f, "liabilities:b", domain.AccountLiability, domain.NormalCredit, true)

	const racers = 40
	var wg sync.WaitGroup
	errs := make(chan error, racers)
	for i := 0; i < racers; i++ {
		from, to := a, b
		if i%2 == 1 {
			from, to = b, a
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx := move(f, domain.TransactionPosted, from, to, 10)
			// Two legs per account, in caller order, to widen the window.
			tx.Postings = append(tx.Postings,
				domain.Posting{ID: uuid.New(), AccountID: to.ID, Direction: domain.DirectionDebit,
					Amount: money.Amount{Asset: "USD", Units: 1}},
				domain.Posting{ID: uuid.New(), AccountID: from.ID, Direction: domain.DirectionCredit,
					Amount: money.Amount{Asset: "USD", Units: 1}})
			_, _, err := s.CreateTransaction(ctx, tx)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("transfer failed: %v", err)
		}
	}
	if got := balanceFor(t, s, f.tenantID, a.ID, "USD").PostedNet(domain.NormalCredit); got != 0 {
		t.Errorf("a posted = %d, want 0 after symmetric transfers", got)
	}
}
