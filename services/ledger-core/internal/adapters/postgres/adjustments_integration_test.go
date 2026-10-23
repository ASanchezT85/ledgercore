// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"bytes"
	"context"
	"errors"
	"strings"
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

const maker = "api_key:maker"

// proposal is a request by maker to move 10.00 from cash to wallet, dated at.
func proposal(f fixture, key string, at time.Time, adjusts *uuid.UUID) domain.AdjustmentRequest {
	now := time.Now().UTC()
	return domain.AdjustmentRequest{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, IdempotencyKey: key,
		Reference: "adj-" + key, Description: "period correction", EffectiveAt: at, AdjustsPeriodID: adjusts,
		Metadata: map[string]string{"case": "c-1"}, Maker: maker, Status: domain.AdjustmentPending,
		CreatedAt: now, UpdatedAt: now,
		Postings: []domain.Posting{
			{AccountID: f.cash.ID, Direction: domain.DirectionDebit, Amount: money.Amount{Asset: "USD", Units: 1000}},
			{AccountID: f.wallet.ID, Direction: domain.DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 1000}},
		},
	}
}

func approveTwice(t *testing.T, s *Store, r domain.AdjustmentRequest) domain.AdjustmentRequest {
	t.Helper()
	for _, checker := range []string{"api_key:checker-1", "api_key:checker-2"} {
		var err error
		if r, err = s.ApproveAdjustmentRequest(apiContext(t, "req-approve", checker), r.TenantID, r.ID, checker, r.RequestHash, time.Now().UTC()); err != nil {
			t.Fatalf("approve by %s: %v", checker, err)
		}
	}
	return r
}

// executeAdjustment writes an adjustment the only way there is: request,
// two approvals, execution.
func executeAdjustment(t *testing.T, s *Store, f fixture, key string, at time.Time, adjusts *uuid.UUID) domain.Transaction {
	t.Helper()
	r, _, err := s.CreateAdjustmentRequest(apiContext(t, "req-create", maker), proposal(f, key, at, adjusts))
	if err != nil {
		t.Fatalf("create adjustment request %s: %v", key, err)
	}
	r = approveTwice(t, s, r)
	tx, _, err := s.ExecuteAdjustmentRequest(context.Background(), f.tenantID, r.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("execute adjustment request %s: %v", key, err)
	}
	return tx
}

func execSQL(pool *pgxpool.Pool, tenantID uuid.UUID, sql string, args ...any) error {
	return mapErr(pgxutil.WithTenantTx(context.Background(), pool, tenantID, func(q pgx.Tx) error {
		_, err := q.Exec(context.Background(), sql, args...)
		return err
	}))
}

func TestAdjustmentRequestMakerChecker(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	now := time.Now().UTC()
	base, last, _ := twoPeriods(t, s, f)
	inLast := base.Add(-90 * time.Minute)
	transition(t, s, f, last, domain.PeriodSoftClosed)

	// A soft_closed period takes only its adjustments, and an adjustment only
	// comes from an executed request: neither the store nor plain SQL writes one.
	if _, _, err := s.CreateTransaction(ctx, datedTx(f, "mc-direct", inLast, &last.ID)); !errors.Is(err, domain.ErrApprovalRequired) {
		t.Fatalf("adjustment without a request: err = %v, want ErrApprovalRequired", err)
	}
	if err := insertDirect(t, f, pool, datedTx(f, "mc-sql", inLast, &last.ID)); !errors.Is(err, domain.ErrApprovalRequired) {
		t.Fatalf("direct adjustment insert: err = %v, want ErrApprovalRequired", err)
	}

	p := proposal(f, "mc-1", inLast, &last.ID)
	r, replayed, err := s.CreateAdjustmentRequest(apiContext(t, "req-create", maker), p)
	if err != nil || replayed || r.Status != domain.AdjustmentPending || len(r.RequestHash) != 32 {
		t.Fatalf("create = (%s, %x, replayed %v, %v), want pending with a sha256", r.Status, r.RequestHash, replayed, err)
	}
	// Same key: same content replays, other content conflicts.
	again := proposal(f, "mc-1", inLast, &last.ID)
	if got, replayed, err := s.CreateAdjustmentRequest(ctx, again); err != nil || !replayed || got.ID != r.ID {
		t.Fatalf("replay = (%s, %v, %v), want %s replayed", got.ID, replayed, err, r.ID)
	}
	again.Postings[0].Amount.Units, again.Postings[1].Amount.Units = 2000, 2000
	if _, _, err := s.CreateAdjustmentRequest(ctx, again); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Fatalf("same key, other amount: err = %v, want ErrIdempotencyConflict", err)
	}

	approve := func(actor string, hash []byte) (domain.AdjustmentRequest, error) {
		return s.ApproveAdjustmentRequest(apiContext(t, "req-"+actor, actor), f.tenantID, r.ID, actor, hash, now)
	}
	if _, err := approve(maker, r.RequestHash); !errors.Is(err, domain.ErrSelfApproval) {
		t.Fatalf("maker approves own request: err = %v, want ErrSelfApproval", err)
	}
	other := bytes.Clone(r.RequestHash)
	other[0] ^= 0xff
	if _, err := approve("api_key:checker-1", other); !errors.Is(err, domain.ErrRequestHashMismatch) {
		t.Fatalf("approve another hash: err = %v, want ErrRequestHashMismatch", err)
	}
	if got, err := approve("api_key:checker-1", r.RequestHash); err != nil || got.Status != domain.AdjustmentPending {
		t.Fatalf("first approval = (%s, %v), want still pending", got.Status, err)
	}
	if _, err := approve("api_key:checker-1", r.RequestHash); !errors.Is(err, domain.ErrAlreadyApproved) {
		t.Fatalf("same approver twice: err = %v, want ErrAlreadyApproved", err)
	}
	if _, _, err := s.ExecuteAdjustmentRequest(ctx, f.tenantID, r.ID, now); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Fatalf("execute with one approval: err = %v, want ErrAdjustmentState", err)
	}
	if got, err := approve("api_key:checker-2", r.RequestHash); err != nil || got.Status != domain.AdjustmentApproved || len(got.Approvals) != 2 {
		t.Fatalf("second approval = (%s, %d, %v), want approved with 2", got.Status, len(got.Approvals), err)
	}

	tx, replayed, err := s.ExecuteAdjustmentRequest(apiContext(t, "req-execute", "api_key:executor"), f.tenantID, r.ID, now)
	if err != nil || replayed {
		t.Fatalf("execute = (replayed %v, %v)", replayed, err)
	}
	if tx.Status != domain.TransactionPosted || tx.AdjustsPeriodID == nil || *tx.AdjustsPeriodID != last.ID ||
		!tx.EffectiveAt.Equal(inLast) || tx.IdempotencyKey != domain.AdjustmentIdempotencyPrefix+r.ID.String() {
		t.Fatalf("executed transaction = %+v, want the posted adjustment of %s", tx, last.ID)
	}
	again2, replayed, err := s.ExecuteAdjustmentRequest(ctx, f.tenantID, r.ID, now)
	if err != nil || !replayed || again2.ID != tx.ID {
		t.Fatalf("second execution = (%s, replayed %v, %v), want %s replayed", again2.ID, replayed, err, tx.ID)
	}
	got, err := s.GetAdjustmentRequest(ctx, f.tenantID, r.ID)
	if err != nil || got.Status != domain.AdjustmentExecuted || got.TransactionID == nil || *got.TransactionID != tx.ID {
		t.Fatalf("executed request = (%s, %v, %v), want linked to %s", got.Status, got.TransactionID, err, tx.ID)
	}
	if b := balanceFor(t, s, f.tenantID, f.cash.ID, "USD"); b.PostedDebits != 1000 {
		t.Fatalf("cash posted debits = %d, want 1000 (applied once)", b.PostedDebits)
	}
	if _, breaks, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID); err != nil || len(breaks) != 0 {
		t.Fatalf("verify chain = (%v, %v), want intact", breaks, err)
	}

	// Every step left its audit row, with its actor; the replays left none.
	var trail []string
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.ResourceType == "adjustment_request" && e.ResourceID == r.ID.String() {
			trail = append(trail, e.Action+" by "+e.Actor)
		}
	}
	want := []string{
		"adjustment_request.create by " + maker,
		"adjustment_request.approve by api_key:checker-1",
		"adjustment_request.approve by api_key:checker-2",
		"adjustment_request.execute by api_key:executor",
	}
	if strings.Join(trail, "\n") != strings.Join(want, "\n") {
		t.Fatalf("audit trail:\n%s\nwant:\n%s", strings.Join(trail, "\n"), strings.Join(want, "\n"))
	}

	// The stored hash is the hash of the stored content, recomputable by anyone.
	var canonical string
	var recomputed []byte
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
		return q.QueryRow(ctx, `
			SELECT c, sha256(convert_to(c, 'UTF8')) FROM (
				SELECT adjustment_request_canonical(idempotency_key, ledger_id, effective_at, adjusts_period_id,
					reference, description, postings, metadata) AS c
				FROM adjustment_requests WHERE id = $1) x`, r.ID).Scan(&canonical, &recomputed)
	}); err != nil {
		t.Fatalf("recompute hash: %v", err)
	}
	if !bytes.Equal(recomputed, r.RequestHash) || !strings.HasPrefix(canonical, "ledgercore.adjustment_request.v1\n") ||
		!strings.Contains(canonical, "\nposting="+f.cash.ID.String()+"|USD|DEBIT|1000\n") {
		t.Fatalf("canonical form / hash mismatch:\n%s", canonical)
	}
}

func TestAdjustmentRequestConcurrentExecutionWritesOnce(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	base, last, _ := twoPeriods(t, s, f)
	transition(t, s, f, last, domain.PeriodHardClosed)

	// A correction of a hard_closed period, dated in the open one.
	r, _, err := s.CreateAdjustmentRequest(apiContext(t, "req-create", maker), proposal(f, "mc-race", base, &last.ID))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	r = approveTwice(t, s, r)

	const n = 8
	var wg sync.WaitGroup
	ids := make([]uuid.UUID, n)
	fresh := make([]bool, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, replayed, err := s.ExecuteAdjustmentRequest(context.Background(), f.tenantID, r.ID, time.Now().UTC())
			ids[i], fresh[i], errs[i] = tx.ID, !replayed, err
		}()
	}
	wg.Wait()
	writers := 0
	for i := range n {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("execution %d = (%s, %v), want %s", i, ids[i], errs[i], ids[0])
		}
		if fresh[i] {
			writers++
		}
	}
	if writers != 1 {
		t.Fatalf("%d executions wrote a transaction, want exactly 1", writers)
	}
	var count int
	if err := pgxutil.WithTenantTx(context.Background(), pool, f.tenantID, func(q pgx.Tx) error {
		return q.QueryRow(context.Background(), `SELECT count(*) FROM transactions WHERE adjusts_period_id = $1`, last.ID).Scan(&count)
	}); err != nil || count != 1 {
		t.Fatalf("adjustments written = (%d, %v), want 1", count, err)
	}
	if b := balanceFor(t, s, f.tenantID, f.cash.ID, "USD"); b.PostedDebits != 1000 {
		t.Fatalf("cash posted debits = %d, want 1000", b.PostedDebits)
	}
}

func TestAdjustmentRequestLifecycleAndDatabaseGuards(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	now := time.Now().UTC()
	base, last, _ := twoPeriods(t, s, f)
	inLast := base.Add(-90 * time.Minute)
	transition(t, s, f, last, domain.PeriodSoftClosed)

	create := func(key string) domain.AdjustmentRequest {
		r, _, err := s.CreateAdjustmentRequest(apiContext(t, "req-"+key, maker), proposal(f, key, inLast, &last.ID))
		if err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		return r
	}

	r := create("mc-guards") // judged by the database below

	// Reject and cancel stop a request for good.
	rejected := create("mc-reject")
	if got, err := s.CloseAdjustmentRequest(ctx, f.tenantID, rejected.ID, domain.AdjustmentRejected, now); err != nil || got.Status != domain.AdjustmentRejected {
		t.Fatalf("reject = (%s, %v)", got.Status, err)
	}
	if _, err := s.ApproveAdjustmentRequest(ctx, f.tenantID, rejected.ID, "api_key:checker-1", rejected.RequestHash, now); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Fatalf("approve a rejected request: err = %v, want ErrAdjustmentState", err)
	}

	// An approved request whose period hard-closes meanwhile (a forced close:
	// 6.19 refuses an unforced one) does not execute; it stays approved and
	// can be cancelled.
	stale := approveTwice(t, s, create("mc-stale"))
	if _, _, err := s.TransitionPeriod(ctx, f.tenantID, last.ID, domain.PeriodTransition{To: domain.PeriodHardClosed}, now); !errors.Is(err, domain.ErrPeriodPendingAdjustments) {
		t.Fatalf("hard close with an approved request: err = %v, want ErrPeriodPendingAdjustments", err)
	}
	if _, _, err := s.TransitionPeriod(ctx, f.tenantID, last.ID,
		domain.PeriodTransition{To: domain.PeriodHardClosed, Force: true, Reason: "test"}, now); err != nil {
		t.Fatalf("forced hard close: %v", err)
	}
	if _, _, err := s.ExecuteAdjustmentRequest(ctx, f.tenantID, stale.ID, now); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("execute into a hard_closed period: err = %v, want ErrPeriodClosed", err)
	}
	if got, err := s.CloseAdjustmentRequest(ctx, f.tenantID, stale.ID, domain.AdjustmentCancelled, now); err != nil || got.Status != domain.AdjustmentCancelled {
		t.Fatalf("cancel approved = (%s, %v)", got.Status, err)
	}
	if _, _, err := s.ExecuteAdjustmentRequest(ctx, f.tenantID, stale.ID, now); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Fatalf("execute a cancelled request: err = %v, want ErrAdjustmentState", err)
	}
	// A new request into the hard_closed period is refused up front.
	if _, _, err := s.CreateAdjustmentRequest(ctx, proposal(f, "mc-hard", inLast, &last.ID)); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("request dated in a hard_closed period: err = %v, want ErrPeriodClosed", err)
	}

	// The database, on its own, keeps the content immutable and the steps in order.
	for name, stmt := range map[string]string{
		"postings":     `UPDATE adjustment_requests SET postings = '[]' WHERE id = $1`,
		"metadata":     `UPDATE adjustment_requests SET metadata = '{"case":"c-2"}' WHERE id = $1`,
		"effective_at": `UPDATE adjustment_requests SET effective_at = effective_at + interval '1 minute' WHERE id = $1`,
		"hash":         `UPDATE adjustment_requests SET request_hash = sha256('x') WHERE id = $1`,
		"maker":        `UPDATE adjustment_requests SET maker = 'api_key:someone' WHERE id = $1`,
		"approve":      `UPDATE adjustment_requests SET status = 'approved' WHERE id = $1`,
		"execute":      `UPDATE adjustment_requests SET status = 'executed', transaction_id = gen_random_uuid() WHERE id = $1`,
		"delete":       `DELETE FROM adjustment_requests WHERE id = $1`,
	} {
		if err := execSQL(pool, f.tenantID, stmt, r.ID); err == nil {
			t.Errorf("direct %s of a request must be rejected", name)
		}
	}
	approval := `INSERT INTO adjustment_approvals (request_id, tenant_id, request_hash, maker, approver) VALUES ($1, $2, $3, $4, $5)`
	if err := execSQL(pool, f.tenantID, approval, r.ID, f.tenantID, r.RequestHash, maker, maker); !errors.Is(err, domain.ErrSelfApproval) {
		t.Errorf("direct self-approval: err = %v, want ErrSelfApproval", err)
	}
	if err := execSQL(pool, f.tenantID, approval, r.ID, f.tenantID, []byte("other"), maker, "api_key:checker-1"); err == nil {
		t.Error("direct approval of another hash must be rejected")
	}
	if err := execSQL(pool, f.tenantID, approval, r.ID, f.tenantID, r.RequestHash, "api_key:fake-maker", "api_key:checker-1"); err == nil {
		t.Error("direct approval naming a false maker must be rejected")
	}
	if err := execSQL(pool, f.tenantID, approval, r.ID, f.tenantID, r.RequestHash, maker, "api_key:checker-1"); err != nil {
		t.Fatalf("direct valid approval: %v", err)
	}
	if err := execSQL(pool, f.tenantID, approval, r.ID, f.tenantID, r.RequestHash, maker, "api_key:checker-1"); !errors.Is(err, app.ErrConflict) {
		t.Errorf("direct second approval by the same actor: err = %v, want ErrConflict", err)
	}
	for name, stmt := range map[string]string{
		"approval update": `UPDATE adjustment_approvals SET approver = 'api_key:x' WHERE request_id = $1`,
		"approval delete": `DELETE FROM adjustment_approvals WHERE request_id = $1`,
	} {
		if err := execSQL(pool, f.tenantID, stmt, r.ID); err == nil {
			t.Errorf("direct %s must be rejected", name)
		}
	}
	born := proposal(f, "mc-born-approved", inLast, &last.ID)
	if err := execSQL(pool, f.tenantID, `
		INSERT INTO adjustment_requests (id, tenant_id, ledger_id, idempotency_key, effective_at, postings, maker, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'approved')`,
		born.ID, f.tenantID, f.ledger.ID, born.IdempotencyKey, born.EffectiveAt, requestPostings(born.Postings), maker); !errors.Is(err, domain.ErrAdjustmentState) {
		t.Errorf("direct insert of an approved request: err = %v, want ErrAdjustmentState", err)
	}

	list, err := s.ListAdjustmentRequests(ctx, f.tenantID, f.ledger.ID, nil, app.Page{})
	if err != nil || len(list) != 3 {
		t.Fatalf("list = (%d, %v), want 3", len(list), err)
	}
	pending := domain.AdjustmentPending
	if list, err := s.ListAdjustmentRequests(ctx, f.tenantID, f.ledger.ID, &pending, app.Page{}); err != nil || len(list) != 1 || list[0].ID != r.ID || len(list[0].Approvals) != 1 {
		t.Fatalf("pending list = (%v, %v), want only %s with its approval", list, err, r.ID)
	}
}

// TestAdjustmentsAreNeverDrafts: maker-checker never writes a draft (ADR-009).
// The store refuses a draft adjustment, and so does the database for a writer
// that fakes the execution in SQL: it marks an approved request executed and
// inserts the linked transaction itself. Posted, the same forgery passes the
// approval trigger, so the draft is refused by transactions_adjustment_not_draft.
func TestAdjustmentsAreNeverDrafts(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	base, last, _ := twoPeriods(t, s, f)
	inLast := base.Add(-90 * time.Minute)
	transition(t, s, f, last, domain.PeriodSoftClosed)

	draft := datedTx(f, "nd-store", inLast, &last.ID)
	draft.Status, draft.PostedAt = domain.TransactionDraft, nil
	if _, _, err := s.CreateTransaction(ctx, draft); !errors.Is(err, domain.ErrInvalidAdjustment) {
		t.Fatalf("draft adjustment through the store = %v, want ErrInvalidAdjustment", err)
	}

	forge := func(key string, status domain.TransactionStatus) error {
		r, _, err := s.CreateAdjustmentRequest(apiContext(t, "req-create", maker), proposal(f, key, inLast, &last.ID))
		if err != nil {
			t.Fatalf("create request %s: %v", key, err)
		}
		r = approveTwice(t, s, r)
		tx, err := r.Transaction(uuid.NewV7, time.Now().UTC())
		if err != nil {
			t.Fatalf("build transaction: %v", err)
		}
		if status == domain.TransactionDraft {
			tx.Status, tx.PostedAt = domain.TransactionDraft, nil
		}
		return mapErr(pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
			if _, err := q.Exec(ctx, `UPDATE adjustment_requests SET status = 'executed', transaction_id = $2, updated_at = now() WHERE id = $1`,
				r.ID, tx.ID); err != nil {
				return err
			}
			return insertTransactionTx(ctx, q, tx)
		}))
	}
	if err := forge("nd-posted", domain.TransactionPosted); err != nil {
		t.Fatalf("forged posted execution = %v, want accepted (control)", err)
	}
	err := forge("nd-draft", domain.TransactionDraft)
	var ce constraintError
	if !errors.Is(err, domain.ErrInvalidAdjustment) || !errors.As(err, &ce) || ce.Constraint != "transactions_adjustment_not_draft" {
		t.Fatalf("forged draft execution = %v, want the transactions_adjustment_not_draft CHECK", err)
	}
}
