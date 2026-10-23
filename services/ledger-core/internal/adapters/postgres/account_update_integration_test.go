// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

func statusTo(s string) domain.AccountUpdate { return domain.AccountUpdate{Status: &s} }

// lastAccountUpdated returns the payload of the newest ledger.account.updated
// event of the tenant.
func lastAccountUpdated(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) app.AccountUpdatedEvent {
	t.Helper()
	var body []byte
	err := pgxutil.WithSystemTx(context.Background(), pool, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT envelope FROM outbox WHERE tenant_id = $1 AND topic = $2 ORDER BY id DESC LIMIT 1`,
			tenantID, events.TopicAccountUpdated).Scan(&body)
	})
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	var env events.Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	var ev app.AccountUpdatedEvent
	if err := json.Unmarshal(env.Data, &ev); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return ev
}

func TestUpdateAccountFreezeAndPolicy(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s) // fixture accounts: active, allow_negative = false
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil {
		t.Fatalf("fund: %v", err)
	}
	now := time.Now().UTC()

	frozen, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, statusTo(domain.AccountFrozen), now)
	if err != nil || frozen.Status != domain.AccountFrozen {
		t.Fatalf("freeze = (%s, %v), want frozen", frozen.Status, err)
	}
	if got, _ := s.GetAccount(ctx, f.tenantID, f.wallet.ID); got.Status != domain.AccountFrozen {
		t.Errorf("stored status = %s, want frozen", got.Status)
	}
	ev := lastAccountUpdated(t, pool, f.tenantID)
	if ev.AccountID != f.wallet.ID || ev.LedgerID != f.ledger.ID ||
		ev.Status != domain.AccountFrozen || ev.PreviousStatus != domain.AccountActive ||
		ev.AllowNegative || ev.PreviousAllowNegative || !ev.UpdatedAt.Equal(now) {
		t.Errorf("event payload = %+v", ev)
	}
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 1)); !errors.Is(err, domain.ErrAccountInactive) {
		t.Errorf("payment from frozen wallet = %v, want ErrAccountInactive", err)
	}

	// Freezing again changes nothing and emits nothing.
	n := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)
	if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, statusTo(domain.AccountFrozen), now); err != nil {
		t.Fatalf("repeat freeze: %v", err)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated); got != n {
		t.Errorf("no-op update emitted %d events", got-n)
	}

	if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, statusTo(domain.AccountActive), now); err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 1)); err != nil {
		t.Errorf("payment after unfreeze: %v", err)
	}

	// The wallet is strict; opening its overdraft takes effect on the next
	// posting. The counterpart allows negatives, so only the wallet is judged.
	world := extraAccount(t, s, f, "assets:world", domain.AccountAsset, domain.NormalDebit, true)
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, world, 100000)); !errors.Is(err, domain.ErrOverdraft) {
		t.Fatalf("overdraft on strict wallet = %v, want ErrOverdraft", err)
	}
	allow := true
	a, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, domain.AccountUpdate{AllowNegative: &allow}, now)
	if err != nil || !a.AllowNegative {
		t.Fatalf("allow negative = (%v, %v)", a.AllowNegative, err)
	}
	if ev := lastAccountUpdated(t, pool, f.tenantID); !ev.AllowNegative || ev.PreviousAllowNegative || ev.Status != domain.AccountActive {
		t.Errorf("policy event payload = %+v", ev)
	}
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, world, 100000)); err != nil {
		t.Errorf("overdraft after allow_negative=true: %v", err)
	}

	if _, err := s.UpdateAccount(ctx, f.tenantID, uuid.New(), statusTo(domain.AccountFrozen), now); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown account = %v, want ErrNotFound", err)
	}
	// Another tenant cannot see, let alone freeze, the account (RLS).
	if _, err := s.UpdateAccount(ctx, uuid.New(), f.wallet.ID, statusTo(domain.AccountFrozen), now); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("cross-tenant update = %v, want ErrNotFound", err)
	}

	// A parent receives no movements, so its controls would govern nothing.
	parent, err := s.GetAccount(ctx, f.tenantID,
		extraAccount(t, s, f, "customer:c1", domain.AccountLiability, domain.NormalCredit, false).ID)
	if err != nil || parent.Postable {
		t.Fatalf("customer:c1 should be born a parent of %s", f.wallet.Path)
	}
	if _, err := s.UpdateAccount(ctx, f.tenantID, parent.ID, statusTo(domain.AccountFrozen), now); !errors.Is(err, domain.ErrNotPostable) {
		t.Errorf("freeze a parent = %v, want ErrNotPostable", err)
	}
}

func TestCloseAccountRequiresAnEmptyAccount(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	now := time.Now().UTC()
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.cash, f.wallet, 1000)); err != nil {
		t.Fatalf("fund: %v", err)
	}
	closeWallet := func() error {
		_, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, statusTo(domain.AccountClosed), now)
		return err
	}

	if err := closeWallet(); !errors.Is(err, domain.ErrAccountNotEmpty) {
		t.Fatalf("close funded wallet = %v, want ErrAccountNotEmpty", err)
	}

	// Spent to zero, but with funds still reserved by a hold.
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 600)); err != nil {
		t.Fatalf("spend: %v", err)
	}
	hold, _, err := s.CreateHold(ctx, domain.Hold{
		ID: uuid.New(), TenantID: f.tenantID, AccountID: f.wallet.ID, IdempotencyKey: "h-close",
		Amount: money.Amount{Asset: "USD", Units: 400}, Status: domain.HoldActive,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	pay := move(f, domain.TransactionPosted, f.wallet, f.cash, 400)
	pay.HoldID = &hold.ID
	if _, _, err := s.CreateTransaction(ctx, pay); err != nil {
		t.Fatalf("settle hold: %v", err)
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.PostedNet(domain.NormalCredit) != 0 || b.Held != 0 {
		t.Fatalf("wallet not empty after settling: %+v", b)
	}

	// A draft still waiting on the account blocks the close too.
	draft, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionDraft, f.cash, f.wallet, 50))
	if err != nil {
		t.Fatalf("draft: %v", err)
	}
	if err := closeWallet(); !errors.Is(err, domain.ErrAccountNotEmpty) {
		t.Fatalf("close with a pending draft = %v, want ErrAccountNotEmpty", err)
	}
	if _, err := s.PostTransaction(ctx, f.tenantID, draft.ID, now); err != nil {
		t.Fatalf("post draft: %v", err)
	}
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 50)); err != nil {
		t.Fatalf("drain: %v", err)
	}

	n := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated)
	if err := closeWallet(); err != nil {
		t.Fatalf("close empty wallet: %v", err)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated); got != n+1 {
		t.Errorf("close emitted %d events, want 1", got-n)
	}
	if ev := lastAccountUpdated(t, pool, f.tenantID); ev.Status != domain.AccountClosed || ev.PreviousStatus != domain.AccountActive {
		t.Errorf("close event payload = %+v", ev)
	}

	// Closed is terminal: no reopening, no policy change, no movements.
	if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, statusTo(domain.AccountActive), now); !errors.Is(err, domain.ErrAccountClosed) {
		t.Errorf("reopen = %v, want ErrAccountClosed", err)
	}
	allow := true
	if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, domain.AccountUpdate{AllowNegative: &allow}, now); !errors.Is(err, domain.ErrAccountClosed) {
		t.Errorf("policy change on closed = %v, want ErrAccountClosed", err)
	}
	if _, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.cash, f.wallet, 1)); !errors.Is(err, domain.ErrAccountInactive) {
		t.Errorf("deposit into closed wallet = %v, want ErrAccountInactive", err)
	}
	// A retried close is a no-op.
	if err := closeWallet(); err != nil {
		t.Errorf("repeat close = %v, want nil", err)
	}
	if got := countOutbox(t, pool, f.tenantID, events.TopicAccountUpdated); got != n+1 {
		t.Errorf("rejected and no-op updates emitted %d extra events", got-n-1)
	}
}

// holdAccountLock opens a tenant transaction that takes `lock` on the account
// row and keeps it until release is closed. It returns once the lock is held.
func holdAccountLock(t *testing.T, pool *pgxpool.Pool, f fixture, a domain.Account, lock, then string) (release chan struct{}, done chan error) {
	t.Helper()
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- pgxutil.WithTenantTx(context.Background(), pool, f.tenantID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(context.Background(), `SELECT 1 FROM accounts WHERE id = $1 `+lock, a.ID); err != nil {
				return err
			}
			if then != "" {
				if _, err := tx.Exec(context.Background(), then, a.ID); err != nil {
					return err
				}
			}
			close(locked)
			<-release
			return nil
		})
	}()
	select {
	case <-locked:
	case err := <-done:
		t.Fatalf("take %s: %v", lock, err)
	case <-time.After(5 * time.Second):
		t.Fatalf("take %s: timed out", lock)
	}
	return release, done
}

// A freeze takes the account row FOR UPDATE: it waits for a posting that has
// already share-locked the account, and a posting or hold that arrives during
// a freeze waits for it and then sees the frozen status.
func TestFreezeAndPostingsSerializeOnTheAccountRow(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil {
		t.Fatalf("fund: %v", err)
	}
	const settle = 300 * time.Millisecond

	t.Run("freeze waits for an in-flight posting", func(t *testing.T) {
		release, posting := holdAccountLock(t, pool, f, f.wallet, "FOR SHARE", "")
		froze := make(chan error, 1)
		go func() {
			_, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, statusTo(domain.AccountFrozen), time.Now().UTC())
			froze <- err
		}()
		select {
		case err := <-froze:
			t.Fatalf("freeze returned (%v) while a posting held the account", err)
		case <-time.After(settle):
		}
		close(release)
		if err := <-posting; err != nil {
			t.Fatalf("posting tx: %v", err)
		}
		select {
		case err := <-froze:
			if err != nil {
				t.Fatalf("freeze: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("freeze did not finish after the posting committed")
		}
		if _, err := s.UpdateAccount(ctx, f.tenantID, f.wallet.ID, statusTo(domain.AccountActive), time.Now().UTC()); err != nil {
			t.Fatalf("unfreeze: %v", err)
		}
	})

	// The close reads the balances only after its row lock, so it judges what
	// an in-flight deposit leaves behind, not the empty account it saw before.
	t.Run("a close waits for an in-flight deposit and refuses", func(t *testing.T) {
		empty := extraAccount(t, s, f, "liabilities:to-close", domain.AccountLiability, domain.NormalCredit, false)
		release, deposit := holdAccountLock(t, pool, f, empty, "FOR SHARE", `
			INSERT INTO account_balances (account_id, tenant_id, asset, posted_credits, version)
			VALUES ($1, current_setting('app.tenant_id')::uuid, 'USD', 5, 1)`)
		closed := make(chan error, 1)
		go func() {
			_, err := s.UpdateAccount(ctx, f.tenantID, empty.ID, statusTo(domain.AccountClosed), time.Now().UTC())
			closed <- err
		}()
		select {
		case err := <-closed:
			t.Fatalf("close returned (%v) while a deposit held the account", err)
		case <-time.After(settle):
		}
		close(release)
		if err := <-deposit; err != nil {
			t.Fatalf("deposit tx: %v", err)
		}
		select {
		case err := <-closed:
			if !errors.Is(err, domain.ErrAccountNotEmpty) {
				t.Fatalf("close after deposit = %v, want ErrAccountNotEmpty", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("close did not finish after the deposit committed")
		}
	})

	t.Run("a posting waits for a freeze and is rejected", func(t *testing.T) {
		release, freeze := holdAccountLock(t, pool, f, f.wallet, "FOR UPDATE",
			`UPDATE accounts SET status = 'frozen' WHERE id = $1`)
		paid := make(chan error, 1)
		go func() {
			_, _, err := s.CreateTransaction(ctx, move(f, domain.TransactionPosted, f.wallet, f.cash, 1))
			paid <- err
		}()
		select {
		case err := <-paid:
			t.Fatalf("payment returned (%v) while a freeze held the account", err)
		case <-time.After(settle):
		}
		close(release)
		if err := <-freeze; err != nil {
			t.Fatalf("freeze tx: %v", err)
		}
		select {
		case err := <-paid:
			if !errors.Is(err, domain.ErrAccountInactive) {
				t.Fatalf("payment after freeze = %v, want ErrAccountInactive", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("payment did not finish after the freeze committed")
		}
		setAccountStatus(t, pool, f, f.wallet, domain.AccountActive)
	})

	t.Run("a hold waits for a freeze and is rejected", func(t *testing.T) {
		release, freeze := holdAccountLock(t, pool, f, f.wallet, "FOR UPDATE",
			`UPDATE accounts SET status = 'frozen' WHERE id = $1`)
		held := make(chan error, 1)
		go func() {
			now := time.Now().UTC()
			_, _, err := s.CreateHold(ctx, domain.Hold{
				ID: uuid.New(), TenantID: f.tenantID, AccountID: f.wallet.ID, IdempotencyKey: "h-race",
				Amount: money.Amount{Asset: "USD", Units: 1}, Status: domain.HoldActive,
				ExpiresAt: now.Add(time.Hour), CreatedAt: now,
			})
			held <- err
		}()
		select {
		case err := <-held:
			t.Fatalf("hold returned (%v) while a freeze held the account", err)
		case <-time.After(settle):
		}
		close(release)
		if err := <-freeze; err != nil {
			t.Fatalf("freeze tx: %v", err)
		}
		select {
		case err := <-held:
			if !errors.Is(err, domain.ErrAccountInactive) {
				t.Fatalf("hold after freeze = %v, want ErrAccountInactive", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hold did not finish after the freeze committed")
		}
	})
}
