// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Staged movements, step 2 (ADR-019): the writes that name a movement, its
// status machine and row lock, transit attribution and no-overdraw, the hash
// chain format v6 and the rule versions pinned at open.
//
// The flow used below, with T the ledger's transit account (credit-normal):
//
//	capture   cash (debit) / T (credit)      money entered the operation
//	complete  T (debit) / fees (credit)      it left, as revenue

// addTransit creates a transit account; allowNegative lets its balance dip
// below zero between the members of a group.
func addTransit(t *testing.T, s *Store, f fixture, name string, allowNegative ...bool) domain.Account {
	t.Helper()
	a := domain.Account{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: name, Path: name,
		Type: domain.AccountLiability, NormalBalance: domain.NormalCredit, Status: "active",
		FundClass: domain.FundCustomer, Transit: true, AllowNegative: len(allowNegative) > 0 && allowNegative[0],
		CreatedAt: time.Now().UTC(),
	}
	out, err := s.CreateAccount(context.Background(), a)
	if err != nil || !out.Transit {
		t.Fatalf("create transit account: (%+v, %v)", out, err)
	}
	return a
}

func ref(m domain.Movement, stage domain.MovementStage) *domain.MovementRef {
	return &domain.MovementRef{ID: m.ID, Stage: stage}
}

// leg is a two-posting USD transaction: debit one account, credit another.
func leg(f fixture, key string, mv *domain.MovementRef, debit, credit uuid.UUID, units int64) domain.Transaction {
	now := time.Now().UTC()
	amount := money.Amount{Asset: "USD", Units: units}
	return domain.Transaction{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, IdempotencyKey: key,
		Status: domain.TransactionPosted, EffectiveAt: now, PostedAt: &now, CreatedAt: now, Movement: mv,
		Postings: []domain.Posting{
			{ID: uuid.New(), AccountID: debit, Direction: domain.DirectionDebit, Amount: amount},
			{ID: uuid.New(), AccountID: credit, Direction: domain.DirectionCredit, Amount: amount},
		},
	}
}

func capture(f fixture, transit domain.Account, key string, mv *domain.MovementRef, units int64) domain.Transaction {
	return leg(f, key, mv, f.cash.ID, transit.ID, units)
}

func complete(f fixture, transit domain.Account, key string, mv *domain.MovementRef, units int64) domain.Transaction {
	return leg(f, key, mv, transit.ID, f.fees.ID, units)
}

func mustWrite(t *testing.T, s *Store, tx domain.Transaction) domain.Transaction {
	t.Helper()
	out, replayed, err := s.CreateTransaction(context.Background(), tx)
	if err != nil || replayed {
		t.Fatalf("write %q: (replayed=%v, err=%v)", tx.IdempotencyKey, replayed, err)
	}
	return out
}

func movementStatus(t *testing.T, s *Store, f fixture, m domain.Movement) domain.Movement {
	t.Helper()
	out, err := s.GetMovement(context.Background(), f.tenantID, m.ID)
	if err != nil {
		t.Fatalf("get movement: %v", err)
	}
	return out
}

// endMovement makes a movement terminal with a plain UPDATE of its status and
// closed_at, without the close's hold release and residual (CloseMovement).
func endMovement(t *testing.T, pool *pgxpool.Pool, f fixture, m domain.Movement, status domain.MovementStatus) {
	t.Helper()
	if err := tryTenant(pool, f.tenantID,
		`UPDATE movements SET status = $2, closed_at = now() WHERE id = $1`, m.ID, string(status)); err != nil {
		t.Fatalf("end movement: %v", err)
	}
}

func transitOf(t *testing.T, s *Store, f fixture, transit domain.Account) int64 {
	t.Helper()
	return balanceFor(t, s, f.tenantID, transit.ID, "USD").PostedNet(domain.NormalCredit)
}

// A tagged write moves the movement through its statuses under the rules of
// ADR-019 §2, and is stored with the movement and the stage.
func TestTaggedTransactionsWalkTheStatusMachine(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	m := mustOpen(t, s, newMovement(f, "walk-"+uuid.NewString()))

	steps := []struct {
		stage domain.MovementStage
		want  domain.MovementStatus
	}{
		{domain.StageAuthorize, domain.MovementAuthorized},
		{domain.StageAuthorize, domain.MovementAuthorized}, // several writes may share a stage
		{domain.StageCapture, domain.MovementCaptured},
		{domain.StageComplete, domain.MovementCaptured}, // complete never moves the status
		{domain.StageDispatch, domain.MovementDispatched},
		{domain.StageFail, domain.MovementDispatched},
	}
	for i, st := range steps {
		got := mustWrite(t, s, capture(f, tr, fmt.Sprintf("walk-%d-%s", i, uuid.NewString()), ref(m, st.stage), 10))
		if got.Movement == nil || got.Movement.ID != m.ID || got.Movement.Stage != st.stage {
			t.Fatalf("step %d: returned movement = %+v", i, got.Movement)
		}
		stored, err := s.GetTransaction(context.Background(), f.tenantID, got.ID)
		if err != nil || stored.Movement == nil || *stored.Movement != *ref(m, st.stage) {
			t.Fatalf("step %d: stored movement = (%+v, %v), want %+v", i, stored.Movement, err, ref(m, st.stage))
		}
		now := movementStatus(t, s, f, m)
		if now.Status != st.want {
			t.Fatalf("step %d: after %s the movement is %s, want %s", i, st.stage, now.Status, st.want)
		}
		if now.LastStageAt.Before(m.LastStageAt) {
			t.Errorf("step %d: last_stage_at went back", i)
		}
	}

	// Going back is a conflict, and writes nothing.
	before := transitOf(t, s, f, tr)
	if _, _, err := s.CreateTransaction(context.Background(), capture(f, tr, "late-"+uuid.NewString(), ref(m, domain.StageCapture), 5)); !errors.Is(err, domain.ErrMovementStageInvalid) {
		t.Fatalf("capture after dispatch: %v, want ErrMovementStageInvalid", err)
	}
	if after := transitOf(t, s, f, tr); after != before {
		t.Errorf("a refused write moved transit from %d to %d", before, after)
	}
	if got := movementStatus(t, s, f, m); got.Status != domain.MovementDispatched {
		t.Errorf("status after a refused write = %s", got.Status)
	}
}

func TestTaggedWriteMayStartAnywhere(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	// A wallet-to-wallet transfer goes straight to capture.
	m := mustOpen(t, s, newMovement(f, "skip-"+uuid.NewString()))
	mustWrite(t, s, capture(f, tr, "skip-1-"+uuid.NewString(), ref(m, domain.StageCapture), 10))
	if got := movementStatus(t, s, f, m); got.Status != domain.MovementCaptured {
		t.Errorf("status = %s, want captured", got.Status)
	}
	// And a movement may be failed before it ever authorized.
	m2 := mustOpen(t, s, newMovement(f, "skip2-"+uuid.NewString()))
	mustWrite(t, s, capture(f, tr, "skip-2-"+uuid.NewString(), ref(m2, domain.StageFail), 1))
	if got := movementStatus(t, s, f, m2); got.Status != domain.MovementOpen {
		t.Errorf("status after fail = %s, want open", got.Status)
	}
}

func TestTaggedWriteIsRefusedOnATerminalMovement(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	m := mustOpen(t, s, newMovement(f, "closed-"+uuid.NewString()))
	key := "before-close-" + uuid.NewString()
	first := mustWrite(t, s, capture(f, tr, key, ref(m, domain.StageCapture), 40))

	endMovement(t, pool, f, m, domain.MovementCompleted)

	// A new write is refused, whatever the stage.
	for _, stage := range []domain.MovementStage{domain.StageAuthorize, domain.StageCapture, domain.StageComplete, domain.StageFail} {
		if _, _, err := s.CreateTransaction(context.Background(), capture(f, tr, "after-"+uuid.NewString(), ref(m, stage), 1)); !errors.Is(err, domain.ErrMovementClosed) {
			t.Errorf("stage %s on a closed movement: %v, want ErrMovementClosed", stage, err)
		}
	}
	// A replay of a write accepted earlier returns its stored response: I-4
	// comes before the status check.
	again, replayed, err := s.CreateTransaction(context.Background(), capture(f, tr, key, ref(m, domain.StageCapture), 40))
	if err != nil || !replayed || again.ID != first.ID {
		t.Fatalf("replay after close = (%+v, replayed=%v, %v), want the first write", again, replayed, err)
	}
	if got := transitOf(t, s, f, tr); got != 40 {
		t.Errorf("transit = %d, want 40", got)
	}
}

func TestTaggedWriteChecksTheMovement(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	svc := app.NewService(s)
	ctx := context.Background()

	if _, _, err := s.CreateTransaction(ctx, capture(f, tr, "ghost-"+uuid.NewString(), &domain.MovementRef{ID: uuid.New(), Stage: domain.StageCapture}, 1)); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown movement: %v, want ErrNotFound", err)
	}

	// A movement belongs to one ledger; a write in another ledger of the same
	// tenant cannot name it.
	other := newLedgerFixture(t, s, f.tenantID, "second")
	otherTransit := addTransit(t, s, other, "transit:second")
	m := mustOpen(t, s, newMovement(f, "ledger-"+uuid.NewString()))
	if _, _, err := s.CreateTransaction(ctx, capture(other, otherTransit, "cross-"+uuid.NewString(), ref(m, domain.StageCapture), 1)); !errors.Is(err, app.ErrValidation) {
		t.Errorf("movement of another ledger: %v, want ErrValidation", err)
	}

	// The service refuses what is not a reference, and a draft that names one.
	post := func(in app.CreateTransactionInput) error {
		in.LedgerID, in.IdempotencyKey = f.ledger.ID, "svc-"+uuid.NewString()
		in.Postings = []app.PostingInput{
			{AccountID: f.cash.ID, Direction: domain.DirectionDebit, Amount: money.Amount{Asset: "USD", Units: 1}},
			{AccountID: tr.ID, Direction: domain.DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 1}}}
		_, _, err := svc.CreateTransaction(ctx, f.tenantID, in)
		return err
	}
	for name, in := range map[string]app.CreateTransactionInput{
		"no stage":    {Movement: &domain.MovementRef{ID: m.ID}},
		"bad stage":   {Movement: &domain.MovementRef{ID: m.ID, Stage: "settle"}},
		"nil id":      {Movement: &domain.MovementRef{Stage: domain.StageCapture}},
		"a draft":     {Movement: ref(m, domain.StageCapture), Status: domain.TransactionDraft},
		"correct":     {Movement: &domain.MovementRef{ID: m.ID, Stage: "correct"}},
		"no movement": {},
	} {
		err := post(in)
		if name == "no movement" {
			// The postings touch a transit account: attribution refuses them.
			if !errors.Is(err, domain.ErrMovementRequired) {
				t.Errorf("%s: %v, want ErrMovementRequired", name, err)
			}
			continue
		}
		if !errors.Is(err, app.ErrValidation) {
			t.Errorf("%s: %v, want ErrValidation", name, err)
		}
	}
	if got := movementStatus(t, s, f, m); got.Status != domain.MovementOpen {
		t.Errorf("refused writes moved the movement to %s", got.Status)
	}
}

// ADR-019 §3: a posting on a transit account needs a movement, so the balance
// of a transit account is always the sum of the transits of its movements.
func TestTransitPostingsNeedAMovement(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	m := mustOpen(t, s, newMovement(f, "attr-"+uuid.NewString()))
	ctx := context.Background()

	if _, _, err := s.CreateTransaction(ctx, capture(f, tr, "plain-"+uuid.NewString(), nil, 10)); !errors.Is(err, domain.ErrMovementRequired) {
		t.Fatalf("untagged posting on transit: %v, want ErrMovementRequired", err)
	}
	// A plain account is not affected.
	mustWrite(t, s, postedTx(f, "plain-ok-"+uuid.NewString(), 1000))
	// A draft is a transaction too.
	draft := capture(f, tr, "draft-"+uuid.NewString(), nil, 10)
	draft.Status, draft.PostedAt = domain.TransactionDraft, nil
	if _, _, err := s.CreateTransaction(ctx, draft); !errors.Is(err, domain.ErrMovementRequired) {
		t.Errorf("draft on transit: %v, want ErrMovementRequired", err)
	}

	captured := mustWrite(t, s, capture(f, tr, "tagged-"+uuid.NewString(), ref(m, domain.StageCapture), 100))

	// A reversal is a transaction of its own and does not inherit the
	// movement: it must name one, and the database says so even if a writer
	// skips the service.
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, captured.ID, "", "undo", "", nil, nil, domain.ReversalScope{}, time.Now().UTC()); !errors.Is(err, domain.ErrMovementRequired) {
		t.Fatalf("reversal of a transit posting without a movement: %v, want ErrMovementRequired", err)
	}
	rev, _, err := s.ReverseTransaction(ctx, f.tenantID, captured.ID, "", "undo", "", nil, ref(m, domain.StageFail), domain.ReversalScope{}, time.Now().UTC())
	if err != nil || rev.Movement == nil || rev.Movement.Stage != domain.StageFail || rev.ReversesID == nil || *rev.ReversesID != captured.ID {
		t.Fatalf("reversal under the movement = (%+v, %v)", rev, err)
	}
	if got := transitOf(t, s, f, tr); got != 0 {
		t.Errorf("transit after the reversal = %d, want 0", got)
	}

	// The rule lives in the database: a raw insert behind the application is
	// refused the same way.
	err = pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		id := uuid.New()
		now := time.Now().UTC()
		if _, err := tx.Exec(ctx, `
			INSERT INTO transactions (id, tenant_id, ledger_id, idempotency_key, status, effective_at, posted_at, created_at)
			VALUES ($1, $2, $3, $4, 'posted', $5, $5, $5)`, id, f.tenantID, f.ledger.ID, "raw-"+uuid.NewString(), now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO postings (id, tenant_id, ledger_id, transaction_id, account_id, direction, asset, amount, created_at)
			VALUES ($1, $2, $3, $4, $5, 'CREDIT', 'USD', 1, $6)`, uuid.New(), f.tenantID, f.ledger.ID, id, tr.ID, now)
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "movement_required" {
		t.Errorf("raw posting on transit without a movement: %v, want check_violation movement_required", err)
	}
}

// ADR-019 §3: at the end of each tagged write the transit of the movement must
// not have gone below zero.
func TestTransitCannotBeOverdrawn(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	m := mustOpen(t, s, newMovement(f, "over-"+uuid.NewString()))
	other := mustOpen(t, s, newMovement(f, "over2-"+uuid.NewString()))
	ctx := context.Background()

	captured := mustWrite(t, s, capture(f, tr, "c-"+uuid.NewString(), ref(m, domain.StageCapture), 100))
	// Another movement's money in the same account is not this movement's.
	mustWrite(t, s, capture(f, tr, "c2-"+uuid.NewString(), ref(other, domain.StageCapture), 500))
	if got := transitOf(t, s, f, tr); got != 600 {
		t.Fatalf("transit account = %d, want 600", got)
	}

	mustWrite(t, s, complete(f, tr, "p1-"+uuid.NewString(), ref(m, domain.StageComplete), 60))
	// 60 more would leave -20 for this movement even though the account holds
	// 480: the check is per movement.
	_, _, err := s.CreateTransaction(ctx, complete(f, tr, "p2-"+uuid.NewString(), ref(m, domain.StageComplete), 60))
	if !errors.Is(err, domain.ErrMovementTransitOverdrawn) {
		t.Fatalf("paying out more than was captured: %v, want ErrMovementTransitOverdrawn", err)
	}
	if got := transitOf(t, s, f, tr); got != 540 {
		t.Errorf("a refused write moved the transit account to %d, want 540", got)
	}
	// Exactly what is left is fine, and takes the movement's transit to zero.
	mustWrite(t, s, complete(f, tr, "p3-"+uuid.NewString(), ref(m, domain.StageComplete), 40))

	// Reversing the capture now would take it negative: the money already left.
	_, _, err = s.ReverseTransaction(ctx, f.tenantID, captured.ID, "", "", "", nil, ref(m, domain.StageFail), domain.ReversalScope{}, time.Now().UTC())
	if !errors.Is(err, domain.ErrMovementTransitOverdrawn) {
		t.Fatalf("reversing a capture that was already paid out: %v, want ErrMovementTransitOverdrawn", err)
	}
	orig, err := s.GetTransaction(ctx, f.tenantID, captured.ID)
	if err != nil || orig.Status != domain.TransactionPosted || orig.ReversedByID != nil {
		t.Errorf("the refused reversal left the original as (%+v, %v)", orig, err)
	}
	if got := transitOf(t, s, f, tr); got != 500 {
		t.Errorf("transit account = %d, want 500 (only the other movement's)", got)
	}
}

// The movement's row lock serializes its stages: eight payouts of 30 against a
// transit of 100 let exactly three through, however they interleave.
func TestConcurrentPayoutsCannotOverdrawTransit(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	// The account itself may go negative here, so only the movement's rule
	// stands between the payouts and an overdraw.
	tr := addTransit(t, s, f, "transit:main", true)
	m := mustOpen(t, s, newMovement(f, "race-"+uuid.NewString()))
	mustWrite(t, s, capture(f, tr, "c-"+uuid.NewString(), ref(m, domain.StageCapture), 100))

	const workers = 8
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = s.CreateTransaction(context.Background(),
				complete(f, tr, fmt.Sprintf("payout-%d-%s", i, uuid.NewString()), ref(m, domain.StageComplete), 30))
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, domain.ErrMovementTransitOverdrawn):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 3 {
		t.Errorf("%d payouts succeeded, want 3", ok)
	}
	if got := transitOf(t, s, f, tr); got != 10 {
		t.Errorf("transit = %d, want 10", got)
	}
}

// Stages serialize on the movement row: concurrent writes at different stages
// end with the movement at the highest one, and none of them is lost.
func TestConcurrentStagesEndAtTheHighest(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	m := mustOpen(t, s, newMovement(f, "stages-"+uuid.NewString()))

	stages := []domain.MovementStage{domain.StageAuthorize, domain.StageCapture, domain.StageDispatch}
	errs := make([]error, len(stages))
	var wg sync.WaitGroup
	for i, st := range stages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = s.CreateTransaction(context.Background(), capture(f, tr, fmt.Sprintf("st-%d-%s", i, uuid.NewString()), ref(m, st), 1))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		// A write that lost the race to a later stage is refused; it never
		// moves the movement back.
		if err != nil && !errors.Is(err, domain.ErrMovementStageInvalid) {
			t.Errorf("stage %s: %v", stages[i], err)
		}
	}
	if errs[2] != nil {
		t.Errorf("dispatch can never be too late: %v", errs[2])
	}
	if got := movementStatus(t, s, f, m); got.Status != domain.MovementDispatched {
		t.Errorf("status = %s, want dispatched", got.Status)
	}
}

func TestTaggedHolds(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	mustWrite(t, s, postedTx(f, "fund-"+uuid.NewString(), 100000)) // wallet: 97000
	m := mustOpen(t, s, newMovement(f, "hold-"+uuid.NewString()))
	other := mustOpen(t, s, newMovement(f, "hold2-"+uuid.NewString()))

	create := func(key string, mv *domain.MovementRef) (domain.Hold, bool, error) {
		return svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{
			AccountID: f.wallet.ID, IdempotencyKey: key, Amount: money.Amount{Asset: "USD", Units: 1000}, Movement: mv})
	}

	// The hold carries the movement and the stage; the movement moves.
	key := "h-" + uuid.NewString()
	h, replayed, err := create(key, ref(m, domain.StageAuthorize))
	if err != nil || replayed || h.Movement == nil || *h.Movement != *ref(m, domain.StageAuthorize) {
		t.Fatalf("tagged hold = (%+v, %v, %v)", h, replayed, err)
	}
	if got := movementStatus(t, s, f, m); got.Status != domain.MovementAuthorized {
		t.Errorf("status = %s, want authorized", got.Status)
	}
	stored, err := s.GetHold(ctx, f.tenantID, h.ID)
	if err != nil || stored.Movement == nil || *stored.Movement != *h.Movement {
		t.Fatalf("stored hold = (%+v, %v)", stored, err)
	}

	// Replay is by key and fingerprint; the movement is part of the fingerprint.
	again, replayed, err := create(key, ref(m, domain.StageAuthorize))
	if err != nil || !replayed || again.ID != h.ID {
		t.Fatalf("replay = (%+v, %v, %v)", again, replayed, err)
	}
	if _, _, err := create(key, ref(m, domain.StageDispatch)); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, another stage: %v, want ErrIdempotencyConflict", err)
	}
	if _, _, err := create(key, nil); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, no movement: %v, want ErrIdempotencyConflict", err)
	}

	// Capture and release name the movement the hold belongs to.
	if _, err := svc.CaptureHold(ctx, f.tenantID, h.ID, app.CaptureHoldInput{Movement: ref(other, domain.StageCapture)}); !errors.Is(err, app.ErrValidation) {
		t.Errorf("capture under another movement: %v, want ErrValidation", err)
	}
	if got := movementStatus(t, s, f, other); got.Status != domain.MovementOpen {
		t.Errorf("a refused capture moved the other movement to %s", got.Status)
	}
	if _, err := svc.ReleaseHold(ctx, f.tenantID, h.ID, ref(other, domain.StageFail)); !errors.Is(err, app.ErrValidation) {
		t.Errorf("release under another movement: %v, want ErrValidation", err)
	}
	settled, err := svc.CaptureHold(ctx, f.tenantID, h.ID, app.CaptureHoldInput{Movement: ref(m, domain.StageCapture)})
	if err != nil || settled.Status != domain.HoldCaptured {
		t.Fatalf("capture = (%+v, %v)", settled, err)
	}
	if got := movementStatus(t, s, f, m); got.Status != domain.MovementCaptured {
		t.Errorf("status = %s, want captured", got.Status)
	}

	// A capture too late for the stage is refused and the hold stays active.
	h2, _, err := create("h2-"+uuid.NewString(), ref(m, domain.StageCapture))
	if err != nil {
		t.Fatalf("second hold: %v", err)
	}
	if _, err := svc.ReleaseHold(ctx, f.tenantID, h2.ID, ref(m, domain.StageAuthorize)); !errors.Is(err, domain.ErrMovementStageInvalid) {
		t.Errorf("release at a past stage: %v, want ErrMovementStageInvalid", err)
	}
	if got, _ := s.GetHold(ctx, f.tenantID, h2.ID); got.Status != domain.HoldActive {
		t.Errorf("hold status after a refused release = %s", got.Status)
	}
	rel, err := svc.ReleaseHold(ctx, f.tenantID, h2.ID, ref(m, domain.StageFail))
	if err != nil || rel.Status != domain.HoldReleased {
		t.Fatalf("release = (%+v, %v)", rel, err)
	}

	// A hold with no movement cannot be settled under one, and a plain hold
	// still works as before.
	plain, _, err := create("plain-"+uuid.NewString(), nil)
	if err != nil || plain.Movement != nil {
		t.Fatalf("plain hold = (%+v, %v)", plain, err)
	}
	if _, err := svc.ReleaseHold(ctx, f.tenantID, plain.ID, ref(m, domain.StageFail)); !errors.Is(err, app.ErrValidation) {
		t.Errorf("release of a plain hold under a movement: %v, want ErrValidation", err)
	}
	if _, err := svc.ReleaseHold(ctx, f.tenantID, plain.ID, nil); err != nil {
		t.Errorf("plain release: %v", err)
	}

	// A hold on a terminal movement is refused; one made before it ended cannot
	// be settled under it either.
	h3, _, err := create("h3-"+uuid.NewString(), ref(other, domain.StageAuthorize))
	if err != nil {
		t.Fatalf("hold on the other movement: %v", err)
	}
	endMovement(t, pool, f, other, domain.MovementFailed)
	if _, _, err := create("h4-"+uuid.NewString(), ref(other, domain.StageAuthorize)); !errors.Is(err, domain.ErrMovementClosed) {
		t.Errorf("hold on a closed movement: %v, want ErrMovementClosed", err)
	}
	if _, err := svc.ReleaseHold(ctx, f.tenantID, h3.ID, ref(other, domain.StageFail)); !errors.Is(err, domain.ErrMovementClosed) {
		t.Errorf("release under a closed movement: %v, want ErrMovementClosed", err)
	}

	// movement_id and movement_stage never change.
	if err := tryTenant(pool, f.tenantID, `UPDATE holds SET movement_id = $2 WHERE id = $1`, h.ID, other.ID); err == nil {
		t.Error("holds.movement_id changed")
	}
	if err := tryTenant(pool, f.tenantID, `UPDATE holds SET movement_stage = 'fail' WHERE id = $1`, h.ID); err == nil {
		t.Error("holds.movement_stage changed")
	}
}

// A transaction that settles a hold (hold_id, 6.1) does so inside the hold's
// movement.
func TestTaggedTransactionSettlesTheHoldOfItsMovement(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	svc := app.NewService(s)
	ctx := context.Background()
	mustWrite(t, s, postedTx(f, "fund-"+uuid.NewString(), 100000))
	m := mustOpen(t, s, newMovement(f, "settle-"+uuid.NewString()))
	other := mustOpen(t, s, newMovement(f, "settle2-"+uuid.NewString()))

	newHold := func(mv *domain.MovementRef) domain.Hold {
		h, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{
			AccountID: f.wallet.ID, IdempotencyKey: "sh-" + uuid.NewString(), Amount: money.Amount{Asset: "USD", Units: 5000}, Movement: mv})
		if err != nil {
			t.Fatalf("hold: %v", err)
		}
		return h
	}
	// The holder's capture: wallet (debit) / transit (credit).
	draw := func(key string, h domain.Hold, mv *domain.MovementRef) domain.Transaction {
		tx := leg(f, key, mv, f.wallet.ID, tr.ID, 5000)
		tx.HoldID = &h.ID
		return tx
	}

	h := newHold(ref(m, domain.StageAuthorize))
	if _, _, err := s.CreateTransaction(ctx, draw("untagged-"+uuid.NewString(), h, nil)); !errors.Is(err, domain.ErrMovementRequired) {
		t.Errorf("settling a movement's hold without naming it (the postings need one anyway): %v", err)
	}
	if _, _, err := s.CreateTransaction(ctx, draw("wrong-"+uuid.NewString(), h, ref(other, domain.StageCapture))); !errors.Is(err, app.ErrValidation) {
		t.Errorf("settling under another movement: %v, want ErrValidation", err)
	}
	if got, _ := s.GetHold(ctx, f.tenantID, h.ID); got.Status != domain.HoldActive {
		t.Fatalf("hold status after refusals = %s", got.Status)
	}
	if got := movementStatus(t, s, f, other); got.Status != domain.MovementOpen {
		t.Errorf("a refused write moved the other movement to %s", got.Status)
	}
	tx := mustWrite(t, s, draw("ok-"+uuid.NewString(), h, ref(m, domain.StageCapture)))
	got, err := s.GetHold(ctx, f.tenantID, h.ID)
	if err != nil || got.Status != domain.HoldCaptured || got.CapturedTransactionID == nil || *got.CapturedTransactionID != tx.ID {
		t.Fatalf("hold after the capture = (%+v, %v)", got, err)
	}
	if st := movementStatus(t, s, f, m); st.Status != domain.MovementCaptured {
		t.Errorf("status = %s, want captured", st.Status)
	}
	if got := transitOf(t, s, f, tr); got != 5000 {
		t.Errorf("transit = %d, want 5000", got)
	}

	// A tagged write may settle a hold that names no movement.
	plain, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{
		AccountID: f.wallet.ID, IdempotencyKey: "ph-" + uuid.NewString(), Amount: money.Amount{Asset: "USD", Units: 5000}})
	if err != nil {
		t.Fatalf("plain hold: %v", err)
	}
	mustWrite(t, s, draw("plain-"+uuid.NewString(), plain, ref(m, domain.StageCapture)))
}

func TestTaggedPostingGroup(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main", true)
	svc := app.NewService(s)
	ctx := context.Background()
	m := mustOpen(t, s, newMovement(f, "group-"+uuid.NewString()))
	in := func(key string, mv *domain.MovementRef, payout int64) app.CreatePostingGroupInput {
		usd := func(n int64) money.Amount { return money.Amount{Asset: "USD", Units: n} }
		return app.CreatePostingGroupInput{
			LedgerID: f.ledger.ID, IdempotencyKey: key, Movement: mv,
			// The payout comes first: within a group, the members commit at the
			// same instant, so transit is judged once, after the last one.
			Transactions: []app.GroupTransactionInput{
				{Postings: []app.PostingInput{
					{AccountID: tr.ID, Direction: domain.DirectionDebit, Amount: usd(payout)},
					{AccountID: f.fees.ID, Direction: domain.DirectionCredit, Amount: usd(payout)}}},
				{Postings: []app.PostingInput{
					{AccountID: f.cash.ID, Direction: domain.DirectionDebit, Amount: usd(100)},
					{AccountID: tr.ID, Direction: domain.DirectionCredit, Amount: usd(100)}}},
			},
		}
	}

	key := "g-" + uuid.NewString()
	g, replayed, err := svc.CreatePostingGroup(ctx, f.tenantID, in(key, ref(m, domain.StageCapture), 100))
	if err != nil || replayed || g.Movement == nil || *g.Movement != *ref(m, domain.StageCapture) {
		t.Fatalf("group = (%+v, %v, %v)", g, replayed, err)
	}
	for i, tx := range g.Transactions {
		stored, err := s.GetTransaction(ctx, f.tenantID, tx.ID)
		if err != nil || stored.Movement == nil || *stored.Movement != *g.Movement {
			t.Errorf("member %d carries (%+v, %v)", i, stored.Movement, err)
		}
	}
	if st := movementStatus(t, s, f, m); st.Status != domain.MovementCaptured {
		t.Errorf("status = %s, want captured", st.Status)
	}
	if got := transitOf(t, s, f, tr); got != 0 {
		t.Errorf("transit account = %d, want 0", got)
	}
	read, err := svc.GetPostingGroup(ctx, f.tenantID, g.ID)
	if err != nil || read.Movement == nil || *read.Movement != *g.Movement {
		t.Fatalf("stored group movement = (%+v, %v)", read.Movement, err)
	}

	// Replay and fingerprint.
	again, replayed, err := svc.CreatePostingGroup(ctx, f.tenantID, in(key, ref(m, domain.StageCapture), 100))
	if err != nil || !replayed || again.ID != g.ID {
		t.Fatalf("replay = (%+v, %v, %v)", again, replayed, err)
	}
	if _, _, err := svc.CreatePostingGroup(ctx, f.tenantID, in(key, ref(m, domain.StageComplete), 100)); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, another stage: %v, want ErrIdempotencyConflict", err)
	}
	if _, _, err := svc.CreatePostingGroup(ctx, f.tenantID, in(key, nil, 100)); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, no movement: %v, want ErrIdempotencyConflict", err)
	}

	// A group that pays out more than it captured is refused whole.
	if _, _, err := svc.CreatePostingGroup(ctx, f.tenantID, in("g-over-"+uuid.NewString(), ref(m, domain.StageComplete), 101)); !errors.Is(err, domain.ErrMovementTransitOverdrawn) {
		t.Errorf("overdrawing group: %v, want ErrMovementTransitOverdrawn", err)
	}
	if got := transitOf(t, s, f, tr); got != 0 {
		t.Errorf("transit account after the refused group = %d, want 0", got)
	}
	// And one that names no movement cannot touch transit.
	if _, _, err := svc.CreatePostingGroup(ctx, f.tenantID, in("g-plain-"+uuid.NewString(), nil, 1)); !errors.Is(err, domain.ErrMovementRequired) {
		t.Errorf("untagged group on transit: %v, want ErrMovementRequired", err)
	}
}

// ADR-019 §6: a movement books its events with the rule versions that existed
// when it opened.
func TestRuleVersionsArePinnedAtOpen(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()

	publish := func(eventType string, lines []domain.RuleLine) domain.PostingRule {
		r, err := svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{LedgerID: f.ledger.ID, EventType: eventType, Lines: lines})
		if err != nil {
			t.Fatalf("publish %s: %v", eventType, err)
		}
		return r
	}
	v1 := publish("deposit.settled", []domain.RuleLine{
		{AccountID: &f.cash.ID, Direction: domain.DirectionDebit, Amount: "gross"},
		{Account: "wallet", Direction: domain.DirectionCredit, Amount: "net"},
		{AccountID: &f.fees.ID, Direction: domain.DirectionCredit, Amount: "fee"},
	})
	time.Sleep(20 * time.Millisecond)
	m := mustOpen(t, s, newMovement(f, "pin-"+uuid.NewString()))
	time.Sleep(20 * time.Millisecond)
	v2 := publish("deposit.settled", []domain.RuleLine{
		{AccountID: &f.cash.ID, Direction: domain.DirectionDebit, Amount: "gross"},
		{Account: "wallet", Direction: domain.DirectionCredit, Amount: "gross"},
	})
	publish("withdrawal.sent", []domain.RuleLine{
		{AccountID: &f.cash.ID, Direction: domain.DirectionDebit, Amount: "gross"},
		{Account: "wallet", Direction: domain.DirectionCredit, Amount: "gross"},
	})

	full := map[string]int64{"gross": 10000, "net": 9700, "fee": 300} // what v1 takes
	event := func(key string, version int, mv *domain.MovementRef, eventType string, amounts ...map[string]int64) (domain.PostingEvent, domain.Transaction, error) {
		a := map[string]int64{"gross": 10000}
		if len(amounts) > 0 {
			a = amounts[0]
		}
		in := depositEvent(f, key, version, a)
		in.EventType, in.Movement = eventType, mv
		ev, tx, _, err := svc.CreatePostingEvent(ctx, f.tenantID, in)
		return ev, tx, err
	}

	// Tagged, with no version: the rule of the day the movement opened.
	ev, tx, err := event("pin-1-"+uuid.NewString(), 0, ref(m, domain.StageAuthorize), "deposit.settled", full)
	if err != nil || ev.RuleVersion != 1 || tx.PostingRuleID == nil || *tx.PostingRuleID != v1.ID || len(tx.Postings) != 3 {
		t.Fatalf("pinned event = (%+v, %+v, %v), want rule v1", ev, tx, err)
	}
	if tx.Movement == nil || *tx.Movement != *ref(m, domain.StageAuthorize) {
		t.Errorf("event transaction movement = %+v", tx.Movement)
	}
	// Naming a version wins; untagged writes still get the latest.
	if ev, _, err := event("pin-2-"+uuid.NewString(), 2, ref(m, domain.StageCapture), "deposit.settled"); err != nil || ev.RuleVersion != 2 {
		t.Errorf("named version = (%+v, %v), want v2", ev, err)
	}
	if ev, _, err := event("pin-3-"+uuid.NewString(), 0, nil, "deposit.settled"); err != nil || ev.RuleVersion != 2 || ev.RuleID != v2.ID {
		t.Errorf("untagged event = (%+v, %v), want v2", ev, err)
	}
	// An event type with no rule at opened_at is not found, unless named.
	if _, _, err := event("pin-4-"+uuid.NewString(), 0, ref(m, domain.StageCapture), "withdrawal.sent"); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("event type published after the movement opened: %v, want ErrNotFound", err)
	}
	if ev, _, err := event("pin-5-"+uuid.NewString(), 1, ref(m, domain.StageCapture), "withdrawal.sent"); err != nil || ev.RuleVersion != 1 {
		t.Errorf("a version named in the event wins over the pin: (%+v, %v)", ev, err)
	}

	// The retry of the first event replays, whatever was published since; the
	// movement is part of its fingerprint.
	key := "pin-6-" + uuid.NewString()
	first, _, err := event(key, 0, ref(m, domain.StageCapture), "deposit.settled", full)
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	in := depositEvent(f, key, 0, full)
	in.Movement = ref(m, domain.StageCapture)
	again, _, replayed, err := svc.CreatePostingEvent(ctx, f.tenantID, in)
	if err != nil || !replayed || again.ID != first.ID {
		t.Fatalf("replay = (%+v, %v, %v)", again, replayed, err)
	}
	in.Movement = ref(m, domain.StageComplete)
	if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, in); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, another stage: %v, want ErrIdempotencyConflict", err)
	}
	in.Movement = nil
	if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, in); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Errorf("same key, no movement: %v, want ErrIdempotencyConflict", err)
	}
}

// The canonical form of an entry written under a movement is format v6
// (docs/ledger-hash-chain.md): v5's rules plus two lines. Rebuilt here from the
// document, as an outside verifier would.
func TestEntryCanonicalV6(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	ctx := context.Background()
	m := mustOpen(t, s, newMovement(f, "v6-"+uuid.NewString()))

	plain := mustWrite(t, s, postedTx(f, "plain-"+uuid.NewString(), 1000))
	tagged := capture(f, tr, "tagged-"+uuid.NewString(), ref(m, domain.StageCapture), 100)
	tagged.Reference = "order-9"
	tagged.EffectiveAt = time.Date(2026, 10, 21, 8, 30, 0, 123456000, time.UTC)
	mustWrite(t, s, tagged)

	read := func(id uuid.UUID) (string, []byte) {
		var canonical string
		var stored []byte
		if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT entry_canonical(id, journal_number, prev_hash), entry_hash FROM transactions WHERE id = $1`, id).Scan(&canonical, &stored)
		}); err != nil {
			t.Fatalf("read canonical: %v", err)
		}
		return canonical, stored
	}

	// Entries with no movement keep their bytes: still v1.
	if canonical, _ := read(plain.ID); !strings.HasPrefix(canonical, "ledgercore.entry.v1\n") || strings.Contains(canonical, "movement") {
		t.Errorf("an untagged entry changed format:\n%s", canonical)
	}

	canonical, stored := read(tagged.ID)
	var postings []string
	for _, p := range tagged.Postings {
		postings = append(postings, fmt.Sprintf("posting=%s|%s|%s|%d\n", p.AccountID, p.Amount.Asset, p.Direction, p.Amount.Units))
	}
	if postings[0] > postings[1] {
		postings[0], postings[1] = postings[1], postings[0]
	}
	want := "ledgercore.entry.v6\n" +
		"id=" + tagged.ID.String() + "\n" +
		"ledger=" + f.ledger.ID.String() + "\n" +
		"journal_number=2\n" +
		"prev_hash=" + fmt.Sprintf("%x", func() []byte { _, h := read(plain.ID); return h }()) + "\n" +
		"effective_at=2026-10-21T08:30:00.123456Z\n" +
		"reverses=\n" +
		"movement=" + m.ID.String() + "\n" +
		"movement_stage=capture\n" +
		fmt.Sprintf("reference=%x\n", "order-9") +
		"description=\n" +
		strings.Join(postings, "")
	if canonical != want {
		t.Fatalf("entry_canonical:\n%q\nwant:\n%q", canonical, want)
	}
	if sum := sha256.Sum256([]byte(want)); !bytes.Equal(stored, sum[:]) {
		t.Errorf("entry_hash %x, want sha256 of the canonical form %x", stored, sum)
	}

	// The chain verifies with the tagged entry in it.
	head, breaks, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID)
	if err != nil || len(breaks) != 0 || head.JournalNumber != 2 {
		t.Errorf("verify = (%+v, %v, %v), want an intact chain of 2", head, breaks, err)
	}

	// movement_id and movement_stage are immutable, like the rest of the entry.
	other := mustOpen(t, s, newMovement(f, "v6-other-"+uuid.NewString()))
	if err := tryTenant(pool, f.tenantID, `UPDATE transactions SET movement_id = $2 WHERE id = $1`, tagged.ID, other.ID); err == nil {
		t.Error("transactions.movement_id changed")
	}
	if err := tryTenant(pool, f.tenantID, `UPDATE transactions SET movement_stage = 'fail' WHERE id = $1`, tagged.ID); err == nil {
		t.Error("transactions.movement_stage changed")
	}
	if err := tryTenant(pool, f.tenantID, `UPDATE transactions SET movement_id = $2, movement_stage = 'capture' WHERE id = $1`, plain.ID, m.ID); err == nil {
		t.Error("an untagged entry was tagged after the fact")
	}
}

// The movement and its writes are tenant data: another tenant cannot name it,
// read the tags, or reach it through the composite keys.
func TestTaggedWritesAreIsolatedByTenant(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main")
	svc := app.NewService(s)
	ctx := context.Background()
	mustWrite(t, s, postedTx(f, "fund-"+uuid.NewString(), 100000))
	m := mustOpen(t, s, newMovement(f, "rls-"+uuid.NewString()))
	tx := mustWrite(t, s, capture(f, tr, "rls-c-"+uuid.NewString(), ref(m, domain.StageCapture), 50))
	hold, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{
		AccountID: f.wallet.ID, IdempotencyKey: "rls-h-" + uuid.NewString(), Amount: money.Amount{Asset: "USD", Units: 100}, Movement: ref(m, domain.StageCapture)})
	if err != nil {
		t.Fatalf("hold: %v", err)
	}

	g := newFixture(t, s) // another tenant, its own ledger and accounts
	gt := addTransit(t, s, g, "transit:main")
	mine := mustOpen(t, s, newMovement(g, "rls-mine-"+uuid.NewString()))

	// Naming A's movement from B's tenant: not found, on every endpoint.
	foreign := ref(m, domain.StageCapture)
	if _, _, err := s.CreateTransaction(ctx, capture(g, gt, "x-"+uuid.NewString(), foreign, 1)); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("transaction naming a foreign movement: %v, want ErrNotFound", err)
	}
	if _, _, err := svc.CreateHold(ctx, g.tenantID, app.CreateHoldInput{
		AccountID: g.wallet.ID, IdempotencyKey: "x-" + uuid.NewString(), Amount: money.Amount{Asset: "USD", Units: 1}, Movement: foreign}); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("hold naming a foreign movement: %v, want ErrNotFound", err)
	}
	own := mustWrite(t, s, capture(g, gt, "own-"+uuid.NewString(), ref(mine, domain.StageCapture), 10))
	if _, _, err := s.ReverseTransaction(ctx, g.tenantID, own.ID, "", "", "", nil, foreign, domain.ReversalScope{}, time.Now().UTC()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("reversal naming a foreign movement: %v, want ErrNotFound", err)
	}
	if _, err := svc.CaptureHold(ctx, g.tenantID, hold.ID, app.CaptureHoldInput{Movement: foreign}); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("capture of a foreign hold: %v, want ErrNotFound", err)
	}
	if _, _, _, err := svc.CreatePostingEvent(ctx, g.tenantID, app.CreatePostingEventInput{
		LedgerID: g.ledger.ID, EventType: "deposit.settled", IdempotencyKey: "x-" + uuid.NewString(), Movement: foreign}); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("event naming a foreign movement: %v, want ErrNotFound", err)
	}
	if got := movementStatus(t, s, f, m); got.Status != domain.MovementCaptured {
		t.Errorf("A's movement is %s after B's attempts, want captured", got.Status)
	}

	// Rows are invisible across tenants, and the tags cannot be forged by SQL.
	var n int
	if err := pgxutil.WithTenantTx(ctx, pool, g.tenantID, func(q pgx.Tx) error {
		return q.QueryRow(ctx, `SELECT (SELECT count(*) FROM transactions WHERE movement_id = $1) + (SELECT count(*) FROM holds WHERE movement_id = $1)`, m.ID).Scan(&n)
	}); err != nil || n != 0 {
		t.Errorf("tenant B sees %d tagged rows of A (%v)", n, err)
	}
	stored, err := s.GetTransaction(ctx, f.tenantID, tx.ID)
	if err != nil || stored.Movement == nil || stored.Movement.ID != m.ID {
		t.Errorf("A's transaction lost its tag: (%+v, %v)", stored.Movement, err)
	}

	// Composite key: a transaction and a hold are in their movement's ledger,
	// even for a writer that skips the application.
	other := newLedgerFixture(t, s, f.tenantID, "second")
	err = tryTenant(pool, f.tenantID, `
		INSERT INTO transactions (id, tenant_id, ledger_id, idempotency_key, status, effective_at, posted_at, created_at, movement_id, movement_stage)
		VALUES ($1, $2, $3, $4, 'posted', now(), now(), now(), $5, 'capture')`, uuid.New(), f.tenantID, other.ledger.ID, "fk-"+uuid.NewString(), m.ID)
	if err == nil || !strings.Contains(err.Error(), "transactions_movement_fkey") {
		t.Errorf("a transaction of another ledger was tagged with the movement: %v", err)
	}
	err = tryTenant(pool, f.tenantID, `
		INSERT INTO holds (id, tenant_id, ledger_id, account_id, idempotency_key, asset, amount, status, expires_at, movement_id, movement_stage)
		VALUES ($1, $2, $3, $4, $5, 'USD', 1, 'active', now() + interval '1 day', $6, 'authorize')`, uuid.New(), f.tenantID, other.ledger.ID, other.wallet.ID, "fk-"+uuid.NewString(), m.ID)
	if err == nil || !strings.Contains(err.Error(), "holds_movement_fkey") {
		t.Errorf("a hold of another ledger was tagged with the movement: %v", err)
	}
	// The stage and the id go together.
	err = tryTenant(pool, f.tenantID, `
		INSERT INTO transactions (id, tenant_id, ledger_id, idempotency_key, status, effective_at, posted_at, created_at, movement_id)
		VALUES ($1, $2, $3, $4, 'posted', now(), now(), now(), $5)`, uuid.New(), f.tenantID, f.ledger.ID, "half-"+uuid.NewString(), m.ID)
	if err == nil || !strings.Contains(err.Error(), "transactions_movement_stage_check") {
		t.Errorf("a transaction with a movement and no stage: %v", err)
	}
	err = tryTenant(pool, f.tenantID, `
		INSERT INTO transactions (id, tenant_id, ledger_id, idempotency_key, status, effective_at, created_at, movement_id, movement_stage)
		VALUES ($1, $2, $3, $4, 'draft', now(), now(), $5, 'capture')`, uuid.New(), f.tenantID, f.ledger.ID, "draft-"+uuid.NewString(), m.ID)
	if err == nil || !strings.Contains(err.Error(), "transactions_movement_not_draft") {
		t.Errorf("a draft with a movement: %v", err)
	}
}
