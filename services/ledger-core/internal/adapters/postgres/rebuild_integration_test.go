// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

func execTenant(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID, sql string, args ...any) {
	t.Helper()
	if err := pgxutil.WithTenantTx(context.Background(), pool, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), sql, args...)
		return err
	}); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// balanceVersions maps "account/asset" to the row version, to prove a no-op
// rebuild writes nothing.
func balanceVersions(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	if err := pgxutil.WithTenantTx(context.Background(), pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(context.Background(), `SELECT account_id, asset, version FROM account_balances`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var asset string
			var v int64
			if err := rows.Scan(&id, &asset, &v); err != nil {
				return err
			}
			out[id.String()+"/"+asset] = v
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read versions: %v", err)
	}
	return out
}

func newHold(f fixture, account domain.Account, units int64) domain.Hold {
	now := time.Now().UTC()
	return domain.Hold{
		ID: uuid.New(), TenantID: f.tenantID, AccountID: account.ID, IdempotencyKey: "h-" + uuid.NewString(),
		Amount: money.Amount{Asset: "USD", Units: units}, Status: domain.HoldActive,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
}

func TestRebuildBalancesFixesDrift(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "rb-posted", 10000)); err != nil {
		t.Fatalf("posted: %v", err)
	}
	draft := postedTx(f, "rb-draft", 2000)
	draft.Status, draft.PostedAt = domain.TransactionDraft, nil
	if _, _, err := s.CreateTransaction(ctx, draft); err != nil {
		t.Fatalf("draft: %v", err)
	}
	if _, _, err := s.CreateHold(ctx, newHold(f, f.wallet, 1500)); err != nil {
		t.Fatalf("hold: %v", err)
	}
	want := map[uuid.UUID]domain.Balance{}
	for _, a := range []domain.Account{f.cash, f.wallet, f.fees} {
		want[a.ID] = balanceFor(t, s, f.tenantID, a.ID, "USD")
	}

	// Four kinds of drift: a wrong posted figure, a wrong held (feeds the
	// overdraft check), a missing row and a row with nothing behind it.
	execTenant(t, pool, f.tenantID, `UPDATE account_balances SET posted_debits = posted_debits + 999 WHERE account_id = $1`, f.cash.ID)
	execTenant(t, pool, f.tenantID, `UPDATE account_balances SET held = 0 WHERE account_id = $1`, f.wallet.ID)
	execTenant(t, pool, f.tenantID, `DELETE FROM account_balances WHERE account_id = $1`, f.fees.ID)
	execTenant(t, pool, f.tenantID, `INSERT INTO account_balances (account_id, tenant_id, asset, posted_credits) VALUES ($1, $2, 'EUR', 5)`, f.cash.ID, f.tenantID)

	disc, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID)
	if err != nil || len(disc) != 4 {
		t.Fatalf("verify = %d rows, %v; want 4: %+v", len(disc), err, disc)
	}
	for _, d := range disc {
		if d.AccountID == f.wallet.ID && (d.StoredHeld != 0 || d.ComputedHeld != 1500) {
			t.Errorf("held drift = stored %d computed %d, want 0/1500", d.StoredHeld, d.ComputedHeld)
		}
	}

	// Dry run reports the same and writes nothing.
	dry, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, nil, false, nil)
	if err != nil || len(dry) != 4 {
		t.Fatalf("dry run = %d rows, %v; want 4", len(dry), err)
	}
	if disc, _ := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); len(disc) != 4 {
		t.Fatalf("dry run changed the projection: %d rows left", len(disc))
	}

	// One account: only cash's two rows.
	got, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, &f.cash.ID, true, nil)
	if err != nil || len(got) != 2 {
		t.Fatalf("rebuild cash = %d rows, %v; want 2", len(got), err)
	}
	if disc, _ := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); len(disc) != 2 {
		t.Fatalf("after rebuilding cash, %d rows drift, want 2 (wallet, fees)", len(disc))
	}

	// The whole ledger: the rest.
	if got, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, nil, true, nil); err != nil || len(got) != 2 {
		t.Fatalf("rebuild ledger = %d rows, %v; want 2", len(got), err)
	}
	if disc, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); err != nil || len(disc) != 0 {
		t.Fatalf("after rebuild verify = %+v, %v; want none", disc, err)
	}
	for id, w := range want {
		b := balanceFor(t, s, f.tenantID, id, "USD")
		if b.PostedDebits != w.PostedDebits || b.PostedCredits != w.PostedCredits ||
			b.PendingDebits != w.PendingDebits || b.PendingCredits != w.PendingCredits || b.Held != w.Held {
			t.Errorf("account %s rebuilt to %+v, want %+v", id, b, w)
		}
	}
	if eur := balanceFor(t, s, f.tenantID, f.cash.ID, "EUR"); eur.PostedCredits != 0 {
		t.Errorf("orphan EUR row = %+v, want zeroed", eur)
	}

	// Idempotent: nothing to fix, nothing written.
	before := balanceVersions(t, pool, f.tenantID)
	if got, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, nil, true, nil); err != nil || len(got) != 0 {
		t.Fatalf("second rebuild = %+v, %v; want none", got, err)
	}
	after := balanceVersions(t, pool, f.tenantID)
	for k, v := range before {
		if after[k] != v {
			t.Errorf("second rebuild bumped %s: version %d -> %d", k, v, after[k])
		}
	}

	// Scope errors.
	other := uuid.New()
	if _, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, &other, true, nil); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown account: %v, want ErrNotFound", err)
	}
	if _, err := s.RebuildBalances(ctx, uuid.New(), f.ledger.ID, nil, true, nil); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("ledger of another tenant: %v, want ErrNotFound", err)
	}
}

// TestRebuildBalancesRefusesBrokenChain edits a posting behind the guards: the
// chain breaks and the balances drift. -apply must refuse and write nothing,
// the dry run must still report the drift, and -force needs a reason; with one
// it applies, and the audit row keeps the reason and the breaks.
func TestRebuildBalancesRefusesBrokenChain(t *testing.T) {
	adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("LEDGERCORE_TEST_ADMIN_URL is not set; editing history needs a superuser")
	}
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "brk-0", 1000)); err != nil {
		t.Fatalf("post 0: %v", err)
	}
	edited, _, err := s.CreateTransaction(ctx, postedTx(f, "brk-1", 1000))
	if err != nil {
		t.Fatalf("post 1: %v", err)
	}
	tamperer(t, ctx, adminURL)(`UPDATE postings SET amount = amount + 1 WHERE transaction_id = $1 AND direction = 'DEBIT'`, edited.ID)

	_, breaks, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID)
	if err != nil || len(breaks) == 0 {
		t.Fatalf("verify = %+v, %v; want the edit to break the chain", breaks, err)
	}
	drifted, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID)
	if err != nil || len(drifted) == 0 {
		t.Fatalf("balances = %+v, %v; want the edit to drift them", drifted, err)
	}
	before := balanceVersions(t, pool, f.tenantID)

	// -apply refuses, and writes nothing.
	var broken *ChainBrokenError
	_, err = s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, nil, true, nil)
	if !errors.As(err, &broken) {
		t.Fatalf("apply on a broken chain = %v, want ChainBrokenError", err)
	}
	if len(broken.Breaks) != len(breaks) {
		t.Errorf("refusal reports %d breaks, verify found %d", len(broken.Breaks), len(breaks))
	}
	if disc, _ := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); len(disc) != len(drifted) {
		t.Errorf("refused rebuild changed the drift: %d rows, want %d", len(disc), len(drifted))
	}
	after := balanceVersions(t, pool, f.tenantID)
	for k, v := range before {
		if after[k] != v {
			t.Errorf("refused rebuild bumped %s: version %d -> %d", k, v, after[k])
		}
	}

	// The dry run still reports the drift, and changes nothing.
	if dry, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, nil, false, nil); err != nil || len(dry) != len(drifted) {
		t.Fatalf("dry run = %d rows, %v; want %d", len(dry), err, len(drifted))
	}

	// -force needs a reason.
	if _, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, nil, true, &ChainOverride{Reason: " "}); err == nil {
		t.Fatal("forced rebuild without a reason was accepted")
	}

	// -force with a reason applies, and the audit row keeps the reason.
	const reason = "entry 2 edited by hand, confirmed with the bank"
	if got, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, nil, true, &ChainOverride{Reason: reason}); err != nil || len(got) != len(drifted) {
		t.Fatalf("forced rebuild = %d rows, %v; want %d", len(got), err, len(drifted))
	}
	if disc, _ := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); len(disc) != 0 {
		t.Fatalf("forced rebuild left %d rows of drift", len(disc))
	}
	var rebuilds []map[string]any
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action != "balances.rebuild" {
			continue
		}
		var got map[string]any
		if err := json.Unmarshal(e.After, &got); err != nil {
			t.Fatalf("audit after: %v", err)
		}
		rebuilds = append(rebuilds, got)
	}
	if len(rebuilds) != 1 {
		t.Fatalf("%d balances.rebuild rows, want 1 (the forced apply only)", len(rebuilds))
	}
	if rebuilds[0]["forced"] != true || rebuilds[0]["reason"] != reason || rebuilds[0]["chain_breaks"] != float64(len(breaks)) {
		t.Errorf("audit row = %v, want forced, the reason and %d chain breaks", rebuilds[0], len(breaks))
	}
}

// TestRebuildBalancesUnderConcurrentTraffic runs ledger-wide rebuilds while
// postings land and holds are released. A rebuild that computed outside the
// posting locks would overwrite a concurrent delta and leave drift behind.
func TestRebuildBalancesUnderConcurrentTraffic(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "seed", 100000)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var holds []domain.Hold
	for i := 0; i < 10; i++ {
		h, _, err := s.CreateHold(ctx, newHold(f, f.wallet, 100))
		if err != nil {
			t.Fatalf("hold: %v", err)
		}
		holds = append(holds, h)
	}
	execTenant(t, pool, f.tenantID, `UPDATE account_balances SET posted_debits = posted_debits + 7, held = held + 3 WHERE account_id = $1 OR account_id = $2`, f.cash.ID, f.wallet.ID)

	const posts = 40
	var wg sync.WaitGroup
	errs := make(chan error, 2*posts)
	for i := 0; i < posts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.CreateTransaction(ctx, postedTx(f, "c-"+uuid.NewString(), 1000))
			errs <- err
		}()
	}
	for _, h := range holds {
		wg.Add(1)
		go func(h domain.Hold) {
			defer wg.Done()
			_, err := s.ReleaseHold(ctx, f.tenantID, h.ID, nil, time.Now().UTC())
			errs <- err
		}(h)
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.RebuildBalances(ctx, f.tenantID, f.ledger.ID, nil, true, nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent operation failed: %v", err)
		}
	}

	// Every rebuild started after the corruption committed, so it is gone; and
	// no further rebuild runs here, so any delta a rebuild overwrote would
	// still show as drift.
	if disc, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); err != nil || len(disc) != 0 {
		t.Fatalf("verify = %+v, %v; want none", disc, err)
	}
	cash := balanceFor(t, s, f.tenantID, f.cash.ID, "USD")
	if want := int64(100000 + posts*1000); cash.PostedDebits != want {
		t.Errorf("cash posted debits = %d, want %d", cash.PostedDebits, want)
	}
	if wallet := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); wallet.Held != 0 {
		t.Errorf("wallet held = %d, want 0 after releasing every hold", wallet.Held)
	}
}
