// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// rawConversion is a conversion written as one plain transaction in two
// assets, the way I-9 allows and no quote judges: the customer sells usd of
// USD for eur of EUR.
func (f fxFixture) rawConversion(key string, usd, eur int64) app.CreateTransactionInput {
	return app.CreateTransactionInput{
		LedgerID: f.ledger.ID, IdempotencyKey: key,
		Postings: []app.PostingInput{
			legIn(f.wallet.ID, domain.DirectionDebit, "USD", usd), legIn(f.fx.ID, domain.DirectionCredit, "USD", usd),
			legIn(f.fx.ID, domain.DirectionDebit, "EUR", eur), legIn(f.eurWallet.ID, domain.DirectionCredit, "EUR", eur),
		},
	}
}

func TestRequireFXQuoteOffKeepsAcceptingAnyRate(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFXFixture(t, s)
	ctx := context.Background()

	if f.ledger.RequireFXQuote {
		t.Fatal("a new ledger must not require quotes")
	}
	// 1.00 USD for 500.00 EUR: no quote judges it, as before ADR-018.
	if _, _, err := f.svc.CreateTransaction(ctx, f.tenantID, f.rawConversion("absurd", 100, 50000)); err != nil {
		t.Fatalf("policy off: %v, want accepted", err)
	}
}

func TestRequireFXQuoteRefusesRawConversions(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFXFixture(t, s)
	ctx := context.Background()

	// A conversion booked before the policy; its replay and reversal must
	// keep working afterwards.
	old, _, err := f.svc.CreateTransaction(ctx, f.tenantID, f.rawConversion("old", 100, 92))
	if err != nil {
		t.Fatalf("old conversion: %v", err)
	}

	l, err := f.svc.SetFXPolicy(ctx, f.tenantID, f.ledger.ID, true)
	if err != nil || !l.RequireFXQuote {
		t.Fatalf("set policy = (%+v, %v)", l, err)
	}
	if got, err := f.svc.GetLedger(ctx, f.tenantID, f.ledger.ID); err != nil || !got.RequireFXQuote {
		t.Fatalf("get ledger = (%+v, %v), want require_fx_quote", got, err)
	}

	// Several assets without a quote: refused, drafts included, nothing written.
	if _, _, err := f.svc.CreateTransaction(ctx, f.tenantID, f.rawConversion("raw", 10000, 9213)); !errors.Is(err, domain.ErrFXQuoteRequired) {
		t.Fatalf("raw conversion = %v, want ErrFXQuoteRequired", err)
	}
	draft := f.rawConversion("raw-draft", 10000, 9213)
	draft.Status = domain.TransactionDraft
	if _, _, err := f.svc.CreateTransaction(ctx, f.tenantID, draft); !errors.Is(err, domain.ErrFXQuoteRequired) {
		t.Fatalf("raw draft conversion = %v, want ErrFXQuoteRequired", err)
	}
	var n int
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM transactions WHERE idempotency_key LIKE 'raw%'`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("refused transactions written = %d (%v), want 0", n, err)
	}

	// One asset is untouched; a posting group with a valid quote is accepted;
	// the old conversion replays and reverses.
	if _, _, err := s.CreateTransaction(ctx, move(f.fixture, domain.TransactionPosted, f.cash, f.wallet, 100)); err != nil {
		t.Fatalf("single-asset transaction: %v", err)
	}
	if _, _, err := f.svc.CreatePostingGroup(ctx, f.tenantID, f.conversion("grp", 10000, 9213)); err != nil {
		t.Fatalf("posting group with a quote: %v", err)
	}
	if again, replayed, err := f.svc.CreateTransaction(ctx, f.tenantID, f.rawConversion("old", 100, 92)); err != nil || !replayed || again.ID != old.ID {
		t.Fatalf("replay of the old conversion = (%v, %v, %v)", again.ID, replayed, err)
	}
	if _, _, err := f.svc.ReverseTransaction(ctx, f.tenantID, old.ID, app.ReverseTransactionInput{IdempotencyKey: "undo-old"}); err != nil {
		t.Fatalf("reverse the old conversion: %v", err)
	}

	// Turning it off accepts raw conversions again.
	if _, err := f.svc.SetFXPolicy(ctx, f.tenantID, f.ledger.ID, false); err != nil {
		t.Fatalf("unset policy: %v", err)
	}
	if _, _, err := f.svc.CreateTransaction(ctx, f.tenantID, f.rawConversion("raw", 10000, 9213)); err != nil {
		t.Fatalf("policy off again: %v", err)
	}
	if _, err := f.svc.SetFXPolicy(ctx, f.tenantID, uuid.New(), true); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("unknown ledger = %v, want ErrNotFound", err)
	}
}

// fxTransfer: ledger a pays USD out of its cash; ledger b converts the USD it
// was owed into EUR at its conversion account and credits its cash. Rates are
// the caller's.
type fxTransferFixture struct {
	transferFixture
	conv  domain.Account // ledger b: the conversion account
	quote domain.FXQuote
}

func newFXTransferFixture(t *testing.T, s *Store) fxTransferFixture {
	t.Helper()
	f := fxTransferFixture{transferFixture: newTransferFixture(t, s)}
	f.conv = mustAccount(t, s, f.b, "assets:fx")
	var err error
	f.quote, err = f.svc.CreateFXQuote(context.Background(), f.a.tenantID, app.CreateFXQuoteInput{
		BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213", Source: "test", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("create quote: %v", err)
	}
	return f
}

// convert is pay() whose target side also swaps usd for eur at the conversion
// account.
func (f fxTransferFixture) convert(key string, usd, eur int64) app.CreateLedgerTransferInput {
	in := f.pay(key, usd, usd)
	in.Target.Postings = append(in.Target.Postings,
		legIn(f.conv.ID, domain.DirectionCredit, "EUR", eur), legIn(f.b.cash.ID, domain.DirectionDebit, "EUR", eur))
	in.Target.Postings[0] = legIn(f.conv.ID, domain.DirectionDebit, "USD", usd) // USD lands in the conversion account
	return in
}

func (f fxTransferFixture) withFX(in app.CreateLedgerTransferInput) app.CreateLedgerTransferInput {
	in.FX = &domain.GroupFX{QuoteID: f.quote.ID, AccountID: f.conv.ID}
	return in
}

func TestLedgerTransferJudgesItsConversionAgainstTheQuote(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFXTransferFixture(t, s)
	ctx := context.Background()

	tr, replayed, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.withFX(f.convert("fx-ok", 10000, 9213)))
	if err != nil || replayed || tr.FX == nil || tr.FX.QuoteID != f.quote.ID || tr.FX.AccountID != f.conv.ID {
		t.Fatalf("transfer with a valid quote = (%+v, %v, %v)", tr.FX, replayed, err)
	}
	again, replayed, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.withFX(f.convert("fx-ok", 10000, 9213)))
	if err != nil || !replayed || again.ID != tr.ID || again.FX == nil || *again.FX != *tr.FX {
		t.Fatalf("replay = (%+v, %v, %v)", again.FX, replayed, err)
	}
	if got, err := f.svc.GetLedgerTransfer(ctx, f.a.tenantID, tr.ID); err != nil || got.FX == nil || *got.FX != *tr.FX {
		t.Fatalf("get = (%+v, %v)", got.FX, err)
	}
	// The quote is part of the request: the same key without it conflicts.
	if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.convert("fx-ok", 10000, 9213)); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Fatalf("same key without fx = %v, want ErrIdempotencyConflict", err)
	}

	expired := domain.FXQuote{ID: uuid.New(), TenantID: f.a.tenantID, BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213",
		Source: "test", QuotedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(-time.Minute), CreatedAt: time.Now()}
	if _, err := s.CreateFXQuote(ctx, expired); err != nil {
		t.Fatalf("store expired quote: %v", err)
	}
	stale := f.withFX(f.convert("stale", 10000, 9213))
	stale.FX.QuoteID = expired.ID
	notConverting := f.withFX(f.convert("not-converting", 10000, 9213))
	notConverting.FX.AccountID = f.dueToA.ID
	unknown := f.withFX(f.convert("unknown", 10000, 9213))
	unknown.FX.QuoteID = uuid.New()
	for name, c := range map[string]struct {
		in   app.CreateLedgerTransferInput
		want error
	}{
		// The simulation's case: 100.00 USD for 0.01 EUR passed with no control.
		"absurd rate":            {f.withFX(f.convert("absurd", 10000, 1)), domain.ErrRateMismatch},
		"a unit too far":         {f.withFX(f.convert("far", 10000, 9215)), domain.ErrRateMismatch},
		"expired quote":          {stale, domain.ErrQuoteExpired},
		"account not converting": {notConverting, domain.ErrRateMismatch},
		"unknown quote":          {unknown, app.ErrNotFound},
		"fx without conversion":  {f.withFX(f.pay("no-conv", 10000, 10000)), domain.ErrRateMismatch},
	} {
		if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	var n int
	if err := pgxutil.WithTenantTx(ctx, pool, f.a.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM ledger_transfers`).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("transfers written = %d (%v), want only the valid one", n, err)
	}
}

func TestRequireFXQuoteOnATransferBetweenLedgers(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFXTransferFixture(t, s)
	ctx := context.Background()

	// Policy off: a conversion at any rate still goes through, as before.
	if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.convert("off", 10000, 1)); err != nil {
		t.Fatalf("policy off: %v, want accepted", err)
	}

	// On at either ledger, a transfer in two assets needs fx; one asset does not.
	for name, ledger := range map[string]uuid.UUID{"source ledger": f.a.ledger.ID, "target ledger": f.b.ledger.ID} {
		if _, err := f.svc.SetFXPolicy(ctx, f.a.tenantID, ledger, true); err != nil {
			t.Fatalf("%s: set policy: %v", name, err)
		}
		if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.convert("no-fx-"+name, 10000, 9213)); !errors.Is(err, domain.ErrFXQuoteRequired) {
			t.Errorf("%s: without fx = %v, want ErrFXQuoteRequired", name, err)
		}
		if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.pay("one-asset-"+name, 100, 100)); err != nil {
			t.Errorf("%s: single-asset transfer: %v", name, err)
		}
		if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.withFX(f.convert("fx-"+name, 10000, 9213))); err != nil {
			t.Errorf("%s: with a valid quote: %v", name, err)
		}
		if _, _, err := f.svc.CreateLedgerTransfer(ctx, f.a.tenantID, f.withFX(f.convert("absurd-"+name, 10000, 1))); !errors.Is(err, domain.ErrRateMismatch) {
			t.Errorf("%s: absurd rate with fx = %v, want ErrRateMismatch", name, err)
		}
		if _, err := f.svc.SetFXPolicy(ctx, f.a.tenantID, ledger, false); err != nil {
			t.Fatalf("%s: unset policy: %v", name, err)
		}
	}
}
