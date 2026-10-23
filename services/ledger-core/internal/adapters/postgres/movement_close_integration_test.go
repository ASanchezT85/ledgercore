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

// Staged movements, step 3 (ADR-019 §2, §4): the close, the transit residual
// it records, the stage correct that clears it, and I-14 ("a terminal movement
// without transit_residual has zero transit in every asset").

// lastEvent decodes the payload of the tenant's newest outbox event of topic
// into out, and reports whether there was one.
func lastEvent(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID, topic string, out any) bool {
	t.Helper()
	var body []byte
	err := pgxutil.WithSystemTx(context.Background(), pool, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT envelope FROM outbox WHERE tenant_id = $1 AND topic = $2 ORDER BY id DESC LIMIT 1`,
			tenantID, topic).Scan(&body)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	var env events.Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return true
}

func mustClose(t *testing.T, s *Store, f fixture, m domain.Movement, outcome domain.MovementStatus) domain.Movement {
	t.Helper()
	out, err := s.CloseMovement(context.Background(), f.tenantID, m.ID, outcome, time.Now().UTC())
	if err != nil {
		t.Fatalf("close %s: %v", outcome, err)
	}
	return out
}

func usd(units int64) []money.Amount { return []money.Amount{{Asset: "USD", Units: units}} }

func sameAmounts(a, b []money.Amount) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The remittance of the general flow (ledgercore-flujo-general §3.3): Ana sends
// 100 USD from her wallet with a fee of 3, an FX spread of 1.20 and a provider
// cost of 1.50. Every stage is tagged with the movement; the last write closes
// it. Transit ends at 0 and the movement's margin is 3 + 1.20 - 1.50 = 2.70.
func TestRemittanceGoldenScenario(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	mk := func(name string, typ domain.AccountType, nb domain.NormalBalance) domain.Account {
		a := domain.Account{
			ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: name, Path: name,
			Type: typ, NormalBalance: nb, Status: "active", CreatedAt: time.Now().UTC(),
		}
		if _, err := s.CreateAccount(ctx, a); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return a
	}
	ana := mk("holder:ana", domain.AccountLiability, domain.NormalCredit)
	thunes := mk("custody:thunes", domain.AccountAsset, domain.NormalDebit)
	feePayout := mk("revenue:fee_payout", domain.AccountRevenue, domain.NormalCredit)
	fxSpread := mk("revenue:fx_spread", domain.AccountRevenue, domain.NormalCredit)
	providerFee := mk("cost:provider_fee", domain.AccountExpense, domain.NormalDebit)
	tr := addTransit(t, s, f, "transit:flows")

	// Ana's wallet holds 200, backed by the provider's custody.
	mustWrite(t, s, leg(f, "fund-"+uuid.NewString(), nil, thunes.ID, ana.ID, 20000))
	m := mustOpen(t, s, newMovement(f, "flow42-"+uuid.NewString()))
	key := func(stage string) string { return m.Reference + ":" + stage + ":" + m.ID.String() }

	// 1. Authorize: hold 103 on Ana's wallet.
	h1, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{AccountID: ana.ID, IdempotencyKey: key("authorize"),
		Amount: money.Amount{Asset: "USD", Units: 10300}, Movement: ref(m, domain.StageAuthorize)})
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	// 2. Capture: ana / transit 103, settling the hold.
	captureTx := leg(f, key("capture"), ref(m, domain.StageCapture), ana.ID, tr.ID, 10300)
	captureTx.HoldID = &h1.ID
	mustWrite(t, s, captureTx)
	// 3. Dispatch: liquidity hold of 98.80 + 1.50 on the provider's custody.
	h2, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{AccountID: thunes.ID, IdempotencyKey: key("dispatch"),
		Amount: money.Amount{Asset: "USD", Units: 10030}, Movement: ref(m, domain.StageDispatch)})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	// 4. Complete, settling the dispatch hold (the custody legs add up to it),
	// and close in the same call.
	now := time.Now().UTC()
	posting := func(acct uuid.UUID, dir domain.Direction, units int64) domain.Posting {
		return domain.Posting{ID: uuid.New(), AccountID: acct, Direction: dir, Amount: money.Amount{Asset: "USD", Units: units}}
	}
	done := mustWrite(t, s, domain.Transaction{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, IdempotencyKey: key("complete"),
		Status: domain.TransactionPosted, EffectiveAt: now, PostedAt: &now, CreatedAt: now,
		Movement: &domain.MovementRef{ID: m.ID, Stage: domain.StageComplete, Close: domain.MovementCompleted},
		HoldID:   &h2.ID,
		Postings: []domain.Posting{
			posting(tr.ID, domain.DirectionDebit, 9880), posting(thunes.ID, domain.DirectionCredit, 9880),
			posting(tr.ID, domain.DirectionDebit, 300), posting(feePayout.ID, domain.DirectionCredit, 300),
			posting(tr.ID, domain.DirectionDebit, 120), posting(fxSpread.ID, domain.DirectionCredit, 120),
			posting(providerFee.ID, domain.DirectionDebit, 150), posting(thunes.ID, domain.DirectionCredit, 150),
		},
	})

	got := movementStatus(t, s, f, m)
	if got.Status != domain.MovementCompleted || got.ClosedAt == nil || len(got.TransitResidual) != 0 {
		t.Fatalf("movement after the last write = %+v, want completed with no residual", got)
	}
	if n := transitOf(t, s, f, tr); n != 0 {
		t.Errorf("transit = %d, want 0", n)
	}
	revenue := balanceFor(t, s, f.tenantID, feePayout.ID, "USD").PostedNet(domain.NormalCredit) +
		balanceFor(t, s, f.tenantID, fxSpread.ID, "USD").PostedNet(domain.NormalCredit)
	cost := balanceFor(t, s, f.tenantID, providerFee.ID, "USD").PostedNet(domain.NormalDebit)
	if revenue != 420 || cost != 150 || revenue-cost != 270 {
		t.Errorf("revenue %d - cost %d = %d, want 420 - 150 = 270", revenue, cost, revenue-cost)
	}
	if n := balanceFor(t, s, f.tenantID, ana.ID, "USD").PostedNet(domain.NormalCredit); n != 20000-10300 {
		t.Errorf("Ana = %d, want %d", n, 20000-10300)
	}
	if n := balanceFor(t, s, f.tenantID, thunes.ID, "USD").PostedNet(domain.NormalDebit); n != 20000-10030 {
		t.Errorf("Thunes = %d, want %d", n, 20000-10030)
	}
	// Both holds were settled by their stages; nothing stays reserved.
	for _, id := range []uuid.UUID{h1.ID, h2.ID} {
		if hold, err := s.GetHold(ctx, f.tenantID, id); err != nil || hold.Status != domain.HoldCaptured {
			t.Errorf("hold %s after close = (%s, %v), want captured", id, hold.Status, err)
		}
	}
	for _, a := range []domain.Account{ana, thunes} {
		if b := balanceFor(t, s, f.tenantID, a.ID, "USD"); b.Held != 0 {
			t.Errorf("%s still holds %d", a.Name, b.Held)
		}
	}
	var closed app.MovementClosedEvent
	if !lastEvent(t, pool, f.tenantID, events.TopicMovementClosed, &closed) ||
		closed.MovementID != m.ID || closed.Outcome != "completed" || closed.TransitResidual == nil || len(closed.TransitResidual) != 0 {
		t.Errorf("closed event = %+v, want completed with an empty residual", closed)
	}
	// A replay of the closing write returns its stored response.
	again, replayed, err := s.CreateTransaction(ctx, domain.Transaction{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, IdempotencyKey: key("complete"),
		Status: domain.TransactionPosted, EffectiveAt: done.EffectiveAt, PostedAt: done.PostedAt, CreatedAt: now,
		Movement: done.Movement, HoldID: &h2.ID, Postings: done.Postings,
	})
	if err != nil || !replayed || again.ID != done.ID {
		t.Errorf("replay of the closing write = (%v, %v, %v)", again.ID, replayed, err)
	}
}

// A close is never refused for leftover transit: it records the residual,
// emits it, and only stage correct, with a reason, can bring it back to zero.
func TestCloseRecordsResidualAndCorrectClearsIt(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	// allow_negative, so the movement's own overdraw check speaks before the
	// account's (ADR-019 step 2).
	tr := addTransit(t, s, f, "transit:main", true)
	svc := app.NewService(s)
	ctx := context.Background()
	m := mustOpen(t, s, newMovement(f, "residual-"+uuid.NewString()))
	mustWrite(t, s, capture(f, tr, "r-cap-"+uuid.NewString(), ref(m, domain.StageCapture), 1000))
	mustWrite(t, s, complete(f, tr, "r-out-"+uuid.NewString(), ref(m, domain.StageComplete), 600))

	// correct is for a closed movement.
	if _, _, err := s.CreateTransaction(ctx, complete(f, tr, "early-"+uuid.NewString(),
		&domain.MovementRef{ID: m.ID, Stage: domain.StageCorrect, Reason: "too early"}, 100)); !errors.Is(err, domain.ErrMovementStageInvalid) {
		t.Errorf("correct on an open movement: %v, want ErrMovementStageInvalid", err)
	}

	closed := mustClose(t, s, f, m, domain.MovementFailed)
	if closed.Status != domain.MovementFailed || !sameAmounts(closed.TransitResidual, usd(400)) {
		t.Fatalf("closed = %+v, want failed with a residual of 400 USD", closed)
	}
	var ev app.MovementClosedEvent
	if !lastEvent(t, pool, f.tenantID, events.TopicMovementClosed, &ev) || ev.Outcome != "failed" ||
		len(ev.TransitResidual) != 1 || ev.TransitResidual[0] != (app.EventMoney{Asset: "USD", Amount: "400"}) {
		t.Errorf("closed event = %+v", ev)
	}

	// The reason is required, by the service.
	if _, _, err := svc.CreateTransaction(ctx, f.tenantID, app.CreateTransactionInput{
		LedgerID: f.ledger.ID, IdempotencyKey: "noreason-" + uuid.NewString(),
		Movement: &domain.MovementRef{ID: m.ID, Stage: domain.StageCorrect},
		Postings: []app.PostingInput{
			{AccountID: tr.ID, Direction: domain.DirectionDebit, Amount: money.Amount{Asset: "USD", Units: 400}},
			{AccountID: f.fees.ID, Direction: domain.DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 400}},
		},
	}); !errors.Is(err, app.ErrValidation) {
		t.Errorf("correct without a reason: %v, want ErrValidation", err)
	}
	// Only correct: any other stage is still refused.
	if _, _, err := s.CreateTransaction(ctx, complete(f, tr, "late-"+uuid.NewString(), ref(m, domain.StageComplete), 400)); !errors.Is(err, domain.ErrMovementClosed) {
		t.Errorf("complete after close: %v, want ErrMovementClosed", err)
	}
	correct := func(units int64, reason string) domain.Transaction {
		return complete(f, tr, "fix-"+uuid.NewString(), &domain.MovementRef{ID: m.ID, Stage: domain.StageCorrect, Reason: reason}, units)
	}
	// A correction cannot overdraw either.
	if _, _, err := s.CreateTransaction(ctx, correct(500, "too much")); !errors.Is(err, domain.ErrMovementTransitOverdrawn) {
		t.Errorf("correction past zero: %v, want ErrMovementTransitOverdrawn", err)
	}
	// A partial correction updates the residual; no clearing event yet.
	mustWrite(t, s, correct(100, "fee booked short"))
	if got := movementStatus(t, s, f, m); got.Status != domain.MovementFailed || !sameAmounts(got.TransitResidual, usd(300)) {
		t.Fatalf("after a partial correction = %+v, want failed with 300 USD left", got)
	}
	if n := countOutbox(t, pool, f.tenantID, events.TopicMovementTransitCleared); n != 0 {
		t.Errorf("transit_cleared events = %d before the residual is gone", n)
	}
	last := mustWrite(t, s, correct(300, "provider refund booked"))
	got := movementStatus(t, s, f, m)
	if got.Status != domain.MovementFailed || len(got.TransitResidual) != 0 {
		t.Fatalf("after the last correction = %+v, want failed with no residual", got)
	}
	var cleared app.MovementTransitClearedEvent
	if !lastEvent(t, pool, f.tenantID, events.TopicMovementTransitCleared, &cleared) || cleared.MovementID != m.ID || cleared.TransactionID != last.ID {
		t.Errorf("transit_cleared event = %+v", cleared)
	}
	if n := transitOf(t, s, f, tr); n != 0 {
		t.Errorf("transit = %d, want 0 (I-14)", n)
	}
	// Nothing left to correct.
	if _, _, err := s.CreateTransaction(ctx, correct(1, "again")); !errors.Is(err, domain.ErrMovementClosed) {
		t.Errorf("correct with no residual: %v, want ErrMovementClosed", err)
	}
	// Each correction left an audit row with its reason; the close left one too.
	var corrections, closes int
	for _, e := range auditTrail(t, pool, f.tenantID) {
		switch e.Action {
		case "movement.correct":
			corrections++
			if e.ResourceID != m.ID.String() || jsonField(t, e.After, "reason") == "" {
				t.Errorf("movement.correct row = %+v", e)
			}
		case "movement.close":
			closes++
		}
	}
	if corrections != 2 || closes != 1 {
		t.Errorf("audit rows: %d movement.correct, %d movement.close; want 2 and 1", corrections, closes)
	}
	// The stored stage is correct, in the hash chain like any other.
	stored, err := s.GetTransaction(ctx, f.tenantID, last.ID)
	if err != nil || stored.Movement == nil || stored.Movement.Stage != domain.StageCorrect {
		t.Errorf("stored correction = (%+v, %v)", stored.Movement, err)
	}
}

func TestCloseRules(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	tr := addTransit(t, s, f, "transit:main", true)
	svc := app.NewService(s)
	ctx := context.Background()
	mustWrite(t, s, postedTx(f, "fund-"+uuid.NewString(), 100000))

	// completed needs a capture first; failed and cancelled do not.
	m := mustOpen(t, s, newMovement(f, "rules-"+uuid.NewString()))
	if _, err := s.CloseMovement(ctx, f.tenantID, m.ID, domain.MovementCompleted, time.Now().UTC()); !errors.Is(err, domain.ErrMovementStageInvalid) {
		t.Errorf("completed before capture: %v, want ErrMovementStageInvalid", err)
	}
	if _, err := svc.CloseMovement(ctx, f.tenantID, m.ID, domain.MovementCaptured); !errors.Is(err, app.ErrValidation) {
		t.Errorf("close to captured: %v, want ErrValidation", err)
	}

	// The close releases the movement's active holds, and only those.
	mine, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{AccountID: f.wallet.ID, IdempotencyKey: "mine-" + uuid.NewString(),
		Amount: money.Amount{Asset: "USD", Units: 1000}, Movement: ref(m, domain.StageAuthorize)})
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	plain, _, err := svc.CreateHold(ctx, f.tenantID, app.CreateHoldInput{AccountID: f.wallet.ID, IdempotencyKey: "plain-" + uuid.NewString(),
		Amount: money.Amount{Asset: "USD", Units: 1000}})
	if err != nil {
		t.Fatalf("plain hold: %v", err)
	}
	// Hold writes take neither close nor correct.
	if _, err := svc.ReleaseHold(ctx, f.tenantID, mine.ID, &domain.MovementRef{ID: m.ID, Stage: domain.StageFail, Close: domain.MovementFailed}); !errors.Is(err, app.ErrValidation) {
		t.Errorf("release with close: %v, want ErrValidation", err)
	}
	closed := mustClose(t, s, f, m, domain.MovementCancelled)
	if closed.Status != domain.MovementCancelled || closed.ClosedAt == nil || len(closed.TransitResidual) != 0 {
		t.Fatalf("closed = %+v", closed)
	}
	if h, _ := s.GetHold(ctx, f.tenantID, mine.ID); h.Status != domain.HoldReleased {
		t.Errorf("the movement's hold is %s, want released", h.Status)
	}
	if h, _ := s.GetHold(ctx, f.tenantID, plain.ID); h.Status != domain.HoldActive {
		t.Errorf("a hold of no movement is %s, want active", h.Status)
	}

	// Idempotent by outcome.
	again := mustClose(t, s, f, m, domain.MovementCancelled)
	if !again.ClosedAt.Equal(*closed.ClosedAt) {
		t.Errorf("closing again moved closed_at from %v to %v", closed.ClosedAt, again.ClosedAt)
	}
	if _, err := s.CloseMovement(ctx, f.tenantID, m.ID, domain.MovementFailed, time.Now().UTC()); !errors.Is(err, domain.ErrMovementClosed) {
		t.Errorf("another outcome: %v, want ErrMovementClosed", err)
	}
	if _, err := s.CloseMovement(ctx, f.tenantID, uuid.New(), domain.MovementFailed, time.Now().UTC()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown movement: %v, want ErrNotFound", err)
	}

	// A posting group may close its movement too, once, after all members.
	g := mustOpen(t, s, newMovement(f, "rules-g-"+uuid.NewString()))
	usdAmt := func(n int64) money.Amount { return money.Amount{Asset: "USD", Units: n} }
	if _, _, err := svc.CreatePostingGroup(ctx, f.tenantID, app.CreatePostingGroupInput{
		LedgerID: f.ledger.ID, IdempotencyKey: "rules-g-" + uuid.NewString(),
		Movement: &domain.MovementRef{ID: g.ID, Stage: domain.StageCapture, Close: domain.MovementCompleted},
		Transactions: []app.GroupTransactionInput{
			{Postings: []app.PostingInput{
				{AccountID: f.cash.ID, Direction: domain.DirectionDebit, Amount: usdAmt(100)},
				{AccountID: tr.ID, Direction: domain.DirectionCredit, Amount: usdAmt(100)}}},
			{Postings: []app.PostingInput{
				{AccountID: tr.ID, Direction: domain.DirectionDebit, Amount: usdAmt(70)},
				{AccountID: f.fees.ID, Direction: domain.DirectionCredit, Amount: usdAmt(70)}}},
		},
	}); err != nil {
		t.Fatalf("group with close: %v", err)
	}
	if got := movementStatus(t, s, f, g); got.Status != domain.MovementCompleted || !sameAmounts(got.TransitResidual, usd(30)) {
		t.Errorf("after the closing group = %+v, want completed with 30 USD of residual", got)
	}
}
