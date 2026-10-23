// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

func pairAmt(units int64) *money.Amount { return &money.Amount{Asset: "USD", Units: units} }

// dueNets returns what the two due accounts hold now: ledger a's receivable
// and ledger b's payable.
func (f transferFixture) dueNets(t *testing.T, s *Store) (fromB, toA int64) {
	t.Helper()
	return balanceFor(t, s, f.a.tenantID, f.dueFromB.ID, "USD").PostedNet(domain.NormalDebit),
		balanceFor(t, s, f.a.tenantID, f.dueToA.ID, "USD").PostedNet(domain.NormalCredit)
}

// 6.22: both sides of a transfer reverse in one call and one database
// transaction, each linked to its side; the due accounts stay eliminated at
// every step, in full or in part, and a retry replays.
func TestLedgerTransferReversesAsAPair(t *testing.T) {
	s, _ := newTestStore(t)
	f := newTransferFixture(t, s)
	ctx := context.Background()
	tr, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("pair-1", 10000, 10000))
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// A first slice, then a second one: each moves both due accounts the same.
	for i, c := range []struct {
		key    string
		amount int64
		want   int64
	}{{"pair-1-r1", 4000, 6000}, {"pair-1-r2", 1000, 5000}} {
		rev, replayed, err := f.svc.ReverseLedgerTransfer(ctx, f.a.tenantID, tr.ID, app.ReverseLedgerTransferInput{
			IdempotencyKey: c.key, Reason: "partial", Amount: pairAmt(c.amount)})
		if err != nil || replayed {
			t.Fatalf("partial %d = (%v, %v)", i, replayed, err)
		}
		if rev.Source.ReversesID == nil || *rev.Source.ReversesID != tr.Source.Transaction.ID ||
			rev.Target.ReversesID == nil || *rev.Target.ReversesID != tr.Target.Transaction.ID ||
			rev.Source.LedgerID != f.a.ledger.ID || rev.Target.LedgerID != f.b.ledger.ID {
			t.Fatalf("reversal %d = %+v, want one per side linked by reverses", i, rev)
		}
		if from, to := f.dueNets(t, s); from != c.want || to != c.want {
			t.Fatalf("due accounts after slice %d = (%d, %d), want %d on both", i, from, to, c.want)
		}
	}
	again, replayed, err := f.svc.ReverseLedgerTransfer(ctx, f.a.tenantID, tr.ID, app.ReverseLedgerTransferInput{
		IdempotencyKey: "pair-1-r1", Reason: "partial", Amount: pairAmt(4000)})
	if err != nil || !replayed || again.Source.ID == uuid.Nil {
		t.Fatalf("replay = (%+v, %v, %v)", again, replayed, err)
	}
	if _, _, err := f.svc.ReverseLedgerTransfer(ctx, f.a.tenantID, tr.ID, app.ReverseLedgerTransferInput{
		IdempotencyKey: "pair-1-r1", Reason: "partial", Amount: pairAmt(3999)}); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Fatalf("reused key = %v, want ErrIdempotencyConflict", err)
	}
	if _, _, err := f.svc.ReverseLedgerTransfer(ctx, f.a.tenantID, tr.ID, app.ReverseLedgerTransferInput{Amount: pairAmt(10)}); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("partial without a key = %v, want ErrValidation", err)
	}
	if _, _, err := f.svc.ReverseLedgerTransfer(ctx, f.a.tenantID, tr.ID, app.ReverseLedgerTransferInput{
		IdempotencyKey: "pair-1-big", Amount: pairAmt(5001)}); !errors.Is(err, app.ErrInvalidState) {
		t.Fatalf("more than is left = %v, want ErrInvalidState", err)
	}
	if from, to := f.dueNets(t, s); from != 5000 || to != 5000 {
		t.Fatalf("refused reversals moved the due accounts: (%d, %d)", from, to)
	}

	// The rest, in full, with the default key: both originals become reversed.
	if _, _, err := f.svc.ReverseLedgerTransfer(ctx, f.a.tenantID, tr.ID, app.ReverseLedgerTransferInput{
		IdempotencyKey: "pair-1-rest", Amount: pairAmt(5000)}); err != nil {
		t.Fatalf("rest: %v", err)
	}
	if from, to := f.dueNets(t, s); from != 0 || to != 0 {
		t.Fatalf("due accounts after the full reversal = (%d, %d), want 0", from, to)
	}
	got, err := f.svc.GetLedgerTransfer(ctx, f.a.tenantID, tr.ID)
	if err != nil || got.Source.Transaction.Status != domain.TransactionReversed || got.Target.Transaction.Status != domain.TransactionReversed {
		t.Fatalf("transfer after the pair reversal = (%+v, %v), want both sides reversed", got, err)
	}
	for _, ledger := range []uuid.UUID{f.a.ledger.ID, f.b.ledger.ID} {
		if _, breaks, err := s.VerifyChain(ctx, f.a.tenantID, ledger); err != nil || len(breaks) != 0 {
			t.Errorf("verify chain = (%v, %v)", breaks, err)
		}
	}
	if _, _, err := f.svc.ReverseLedgerTransfer(ctx, f.a.tenantID, uuid.New(), app.ReverseLedgerTransferInput{}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("unknown transfer = %v, want ErrNotFound", err)
	}
}

// 6.22: reversing one side of a transfer is refused, in full or in part, and
// writes nothing; so is a pair reversal whose sides would not match.
func TestOneSidedReversalOfATransferLegIsRefused(t *testing.T) {
	s, _ := newTestStore(t)
	f := newTransferFixture(t, s)
	ctx := context.Background()
	tr, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("alone-1", 10000, 10000))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for name, in := range map[string]app.ReverseTransactionInput{
		"full":    {},
		"partial": {IdempotencyKey: "alone-part", Scope: domain.ReversalScope{Amount: pairAmt(2500)}},
	} {
		for _, side := range []domain.Transaction{tr.Source.Transaction, tr.Target.Transaction} {
			_, _, err := f.svc.ReverseTransaction(ctx, f.a.tenantID, side.ID, in)
			if !errors.Is(err, domain.ErrTransferUnbalanced) {
				t.Errorf("%s reversal of the %s leg = %v, want ErrTransferUnbalanced", name, side.LedgerID, err)
			}
		}
	}
	got, err := f.svc.GetLedgerTransfer(ctx, f.a.tenantID, tr.ID)
	if err != nil || got.Source.Transaction.Status != domain.TransactionPosted || got.Target.Transaction.Status != domain.TransactionPosted {
		t.Fatalf("legs after the refused reversals = (%+v, %v), want both posted", got, err)
	}
	if from, to := f.dueNets(t, s); from != 10000 || to != 10000 {
		t.Fatalf("due accounts = (%d, %d), want 10000 on both", from, to)
	}
}

// 6.22: the intercompany sweep publishes one checked event per tenant with
// transfers, healthy or not, listing the transfers whose due accounts do not
// eliminate. The break here is written behind the guards, as old data would be.
func TestSweepIntercompanyListsBreaks(t *testing.T) {
	adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("LEDGERCORE_TEST_ADMIN_URL is not set; planting a break needs a superuser to bypass the guards")
	}
	s, pool := newTestStore(t)
	f := newTransferFixture(t, s)
	quiet := newTransferFixture(t, s)
	ctx := context.Background()
	tr, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("sweep-1", 10000, 10000))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, _, err := quiet.svc.CreateLedgerTransfer(ctx, quiet.a.tenantID, quiet.pay("sweep-quiet", 700, 700)); err != nil {
		t.Fatalf("create quiet: %v", err)
	}
	other := newFixture(t, s) // no transfers: not even listed

	tenants, err := s.IntercompanyTenants(ctx)
	if err != nil {
		t.Fatalf("tenants: %v", err)
	}
	listed := map[uuid.UUID]bool{}
	for _, id := range tenants {
		listed[id] = true
	}
	if !listed[f.a.tenantID] || !listed[quiet.a.tenantID] || listed[other.tenantID] {
		t.Fatalf("listed f=%v quiet=%v other=%v, want true true false", listed[f.a.tenantID], listed[quiet.a.tenantID], listed[other.tenantID])
	}

	if n, err := f.svc.SweepIntercompany(ctx); err != nil || n != 0 {
		t.Fatalf("healthy sweep = (%d, %v), want 0 breaks", n, err)
	}
	if n := countOutbox(t, pool, f.a.tenantID, events.TopicIntercompanyChecked); n != 1 {
		t.Fatalf("healthy pass published %d checked events, want 1 (an empty pass)", n)
	}

	// Old data: the target side's due posting is one unit short.
	tamper := tamperer(t, ctx, adminURL)
	tamper(`UPDATE postings SET amount = amount - 1 WHERE transaction_id = $1 AND account_id = $2`,
		tr.Target.Transaction.ID, f.dueToA.ID)
	breaks, err := s.CheckIntercompany(ctx, f.a.tenantID, time.Now().UTC())
	if err != nil || len(breaks) != 1 {
		t.Fatalf("breaks = (%+v, %v), want 1", breaks, err)
	}
	if b := breaks[0]; b.TransferID != tr.ID || b.Asset != "USD" || b.Net != 1 ||
		b.SourceLedgerID != f.a.ledger.ID || b.TargetLedgerID != f.b.ledger.ID {
		t.Fatalf("break = %+v, want transfer %s USD +1", b, tr.ID)
	}
	if n := countOutbox(t, pool, f.a.tenantID, events.TopicIntercompanyChecked); n != 2 {
		t.Fatalf("checked events = %d, want 2", n)
	}
	if n := countOutbox(t, pool, quiet.a.tenantID, events.TopicIntercompanyChecked); n != 1 {
		t.Fatalf("the other tenant published %d checked events, want 1 (it was swept once)", n)
	}
}
