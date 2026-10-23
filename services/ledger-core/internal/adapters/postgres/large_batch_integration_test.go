// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// payroll builds a group of n payments of 100 USD from the fixture's wallet to
// n employee accounts (created here, not part of the measurement).
func payroll(t *testing.T, s *Store, f fixture, key string, n int) app.CreatePostingGroupInput {
	t.Helper()
	in := app.CreatePostingGroupInput{LedgerID: f.ledger.ID, IdempotencyKey: key, Reference: "payroll"}
	for i := 0; i < n; i++ {
		emp, err := createAccount(t, s, f, f.ledger.ID, fmt.Sprintf("employee:%s:%d", key, i))
		if err != nil {
			t.Fatalf("employee %d: %v", i, err)
		}
		in.Transactions = append(in.Transactions, app.GroupTransactionInput{
			Reference: fmt.Sprintf("pay-%d", i),
			Postings: []app.PostingInput{
				legIn(f.wallet.ID, domain.DirectionDebit, "USD", 100),
				legIn(emp.ID, domain.DirectionCredit, "USD", 100),
			},
		})
	}
	return in
}

func fundWallet(t *testing.T, s *Store, f fixture, units int64) {
	t.Helper()
	if _, _, err := s.CreateTransaction(context.Background(), move(f, domain.TransactionPosted, f.cash, f.wallet, units)); err != nil {
		t.Fatalf("fund wallet: %v", err)
	}
}

// 6.32: a payroll-size posting group (domain.MaxGroupMembers members) is one
// atomic write. The time is logged so the limit in docs/batches.md can be
// checked against it; the bound here is a generous guard against a regression
// to something quadratic, not the figure to quote.
func TestPayrollSizeGroupIsOneAtomicWrite(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	fundWallet(t, s, f, 10_000_000)
	n := domain.MaxGroupMembers
	in := payroll(t, s, f, "payroll-max", n)

	start := time.Now()
	g, replayed, err := svc.CreatePostingGroup(ctx, f.tenantID, in)
	took := time.Since(start)
	if err != nil || replayed || len(g.Transactions) != n {
		t.Fatalf("group of %d = (%d members, %v, %v)", n, len(g.Transactions), replayed, err)
	}
	t.Logf("posting group of %d members (%d postings) written in %s", n, 2*n, took)
	if took > 60*time.Second {
		t.Errorf("group of %d took %s, want well under a minute", n, took)
	}
	if got := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD").PostedDebits; got != int64(100*n) {
		t.Errorf("wallet debits = %d, want %d", got, 100*n)
	}
	if drift, err := s.VerifyBalances(ctx, f.tenantID, f.ledger.ID); err != nil || len(drift) != 0 {
		t.Errorf("verify balances = (%v, %v)", drift, err)
	}
	// Replay is by key and payload: the same batch again writes nothing.
	if again, replayed, err := svc.CreatePostingGroup(ctx, f.tenantID, in); err != nil || !replayed || again.ID != g.ID {
		t.Errorf("replay = (%v, %v, %v)", again.ID, replayed, err)
	}

	// One member over the limit is refused before anything is written.
	over := in
	over.IdempotencyKey = "payroll-over"
	over.Transactions = append(append([]app.GroupTransactionInput(nil), in.Transactions...), in.Transactions[0])
	if _, _, err := svc.CreatePostingGroup(ctx, f.tenantID, over); !errors.Is(err, domain.ErrInvalidGroup) {
		t.Errorf("%d members = %v, want ErrInvalidGroup", n+1, err)
	}
}

// All-or-nothing: a member that cannot be written (here an account of another
// ledger) rolls back every member before it.
func TestLargeGroupFailsAsAWhole(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	other := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	fundWallet(t, s, f, 100000)
	in := payroll(t, s, f, "payroll-bad", 300)
	in.Transactions[299].Postings[1].AccountID = other.wallet.ID

	if _, _, err := svc.CreatePostingGroup(ctx, f.tenantID, in); err == nil {
		t.Fatal("a group with a foreign account was written")
	}
	if got := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD").PostedDebits; got != 0 {
		t.Errorf("wallet debits = %d after a failed group, want 0", got)
	}
}

// 6.32: a group can go through the maker-checker before it books. Nothing
// reaches the book until two actors other than the maker approved the hash,
// and the execution writes the whole group exactly once.
func TestPostingGroupRequestNeedsTwoApprovers(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	fundWallet(t, s, f, 100000)
	in := payroll(t, s, f, "payroll-req", 250)
	maker := apiContext(t, "req-maker", "user:maker")
	checker1 := apiContext(t, "req-c1", "user:checker1")
	checker2 := apiContext(t, "req-c2", "user:checker2")
	exec := apiContext(t, "req-exec", "user:executor")

	r, replayed, err := svc.CreatePostingGroupRequest(maker, f.tenantID, in)
	if err != nil || replayed || r.Status != domain.AdjustmentPending || r.Members != 250 || len(r.RequestHash) == 0 {
		t.Fatalf("create = (%+v, %v, %v)", r, replayed, err)
	}
	if got := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD").PostedDebits; got != 0 {
		t.Fatalf("a pending request moved money: debits %d", got)
	}
	if again, replayed, err := svc.CreatePostingGroupRequest(maker, f.tenantID, in); err != nil || !replayed || again.ID != r.ID {
		t.Errorf("replay = (%v, %v, %v)", again.ID, replayed, err)
	}
	other := in
	other.Transactions = in.Transactions[:249]
	if _, _, err := svc.CreatePostingGroupRequest(maker, f.tenantID, other); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, another batch = %v, want idempotency conflict", err)
	}

	// Not approved yet: no execution.
	if _, _, err := svc.ExecutePostingGroupRequest(exec, f.tenantID, r.ID); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Errorf("execute pending = %v, want ErrAdjustmentState", err)
	}
	// The maker cannot approve; the hash must be the request's; one actor once.
	if _, err := svc.ApprovePostingGroupRequest(maker, f.tenantID, r.ID, r.RequestHash); !errors.Is(err, domain.ErrSelfApproval) {
		t.Errorf("maker approval = %v, want ErrSelfApproval", err)
	}
	if _, err := svc.ApprovePostingGroupRequest(checker1, f.tenantID, r.ID, []byte("not-the-hash")); !errors.Is(err, domain.ErrRequestHashMismatch) {
		t.Errorf("wrong hash = %v, want ErrRequestHashMismatch", err)
	}
	if a, err := svc.ApprovePostingGroupRequest(checker1, f.tenantID, r.ID, r.RequestHash); err != nil || a.Status != domain.AdjustmentPending {
		t.Fatalf("first approval = (%v, %v)", a.Status, err)
	}
	if _, err := svc.ApprovePostingGroupRequest(checker1, f.tenantID, r.ID, r.RequestHash); !errors.Is(err, domain.ErrAlreadyApproved) {
		t.Errorf("same actor twice = %v, want ErrAlreadyApproved", err)
	}
	if _, _, err := svc.ExecutePostingGroupRequest(exec, f.tenantID, r.ID); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Errorf("execute with one approval = %v, want ErrAdjustmentState", err)
	}
	if a, err := svc.ApprovePostingGroupRequest(checker2, f.tenantID, r.ID, r.RequestHash); err != nil || a.Status != domain.AdjustmentApproved {
		t.Fatalf("second approval = (%v, %v)", a.Status, err)
	}

	g, replayed, err := svc.ExecutePostingGroupRequest(exec, f.tenantID, r.ID)
	if err != nil || replayed || len(g.Transactions) != 250 {
		t.Fatalf("execute = (%d members, %v, %v)", len(g.Transactions), replayed, err)
	}
	if again, replayed, err := svc.ExecutePostingGroupRequest(exec, f.tenantID, r.ID); err != nil || !replayed || again.ID != g.ID {
		t.Errorf("second execute = (%v, %v, %v), want the same group", again.ID, replayed, err)
	}
	if got := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD").PostedDebits; got != 25000 {
		t.Errorf("wallet debits = %d, want 25000 (written once)", got)
	}
	done, err := svc.GetPostingGroupRequest(exec, f.tenantID, r.ID)
	if err != nil || done.Status != domain.AdjustmentExecuted || done.GroupID == nil || *done.GroupID != g.ID || len(done.Approvals) != 2 {
		t.Errorf("executed request = (%+v, %v)", done, err)
	}
	if _, err := svc.CancelPostingGroupRequest(exec, f.tenantID, r.ID); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Errorf("cancel executed = %v, want ErrAdjustmentState", err)
	}
	if drift, err := s.VerifyBalances(exec, f.tenantID, f.ledger.ID); err != nil || len(drift) != 0 {
		t.Errorf("verify balances = (%v, %v)", drift, err)
	}
}

// A rejected or cancelled request never books, and a request whose accounts
// cannot take the postings is refused when it is proposed.
func TestPostingGroupRequestCanBeStopped(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	other := newFixture(t, s)
	svc := app.NewService(s)
	fundWallet(t, s, f, 100000)
	maker := apiContext(t, "req-maker", "user:maker")
	checker := apiContext(t, "req-c1", "user:checker1")

	r, _, err := svc.CreatePostingGroupRequest(maker, f.tenantID, payroll(t, s, f, "payroll-rej", 5))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if rr, err := svc.RejectPostingGroupRequest(checker, f.tenantID, r.ID); err != nil || rr.Status != domain.AdjustmentRejected {
		t.Fatalf("reject = (%v, %v)", rr.Status, err)
	}
	if _, err := svc.ApprovePostingGroupRequest(checker, f.tenantID, r.ID, r.RequestHash); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Errorf("approve rejected = %v, want ErrAdjustmentState", err)
	}
	if _, _, err := svc.ExecutePostingGroupRequest(checker, f.tenantID, r.ID); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Errorf("execute rejected = %v, want ErrAdjustmentState", err)
	}

	bad := payroll(t, s, f, "payroll-bad-req", 5)
	bad.Transactions[4].Postings[1].AccountID = other.wallet.ID
	if _, _, err := svc.CreatePostingGroupRequest(maker, f.tenantID, bad); err == nil {
		t.Error("a request with a foreign account was accepted")
	}
	if got := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD").PostedDebits; got != 0 {
		t.Errorf("wallet debits = %d, want 0: nothing was booked", got)
	}

	// Another tenant cannot see the request.
	if _, err := svc.GetPostingGroupRequest(checker, other.tenantID, r.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("cross-tenant get = %v, want not found", err)
	}
}
