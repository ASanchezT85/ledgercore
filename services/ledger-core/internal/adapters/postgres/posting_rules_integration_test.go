// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// publishDepositRules publishes deposit.settled v1 (cash debited the gross,
// the wallet role credited the net, fees credited the fee) and v2 (no fee).
func publishDepositRules(t *testing.T, svc *app.Service, f fixture) (v1, v2 domain.PostingRule) {
	t.Helper()
	ctx := context.Background()
	var err error
	v1, err = svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{
		LedgerID: f.ledger.ID, EventType: "deposit.settled", Lines: []domain.RuleLine{
			{AccountID: &f.cash.ID, Direction: domain.DirectionDebit, Amount: "gross"},
			{Account: "wallet", Direction: domain.DirectionCredit, Amount: "net"},
			{AccountID: &f.fees.ID, Direction: domain.DirectionCredit, Amount: "fee"},
		}})
	if err != nil {
		t.Fatalf("publish v1: %v", err)
	}
	v2, err = svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{
		LedgerID: f.ledger.ID, EventType: "deposit.settled", Lines: []domain.RuleLine{
			{AccountID: &f.cash.ID, Direction: domain.DirectionDebit, Amount: "gross"},
			{Account: "wallet", Direction: domain.DirectionCredit, Amount: "gross"},
		}})
	if err != nil {
		t.Fatalf("publish v2: %v", err)
	}
	return v1, v2
}

func depositEvent(f fixture, key string, version int, amounts map[string]int64) app.CreatePostingEventInput {
	return app.CreatePostingEventInput{
		LedgerID: f.ledger.ID, EventType: "deposit.settled", IdempotencyKey: key, RuleVersion: version,
		Params: domain.EventParams{Asset: "USD", Amounts: amounts, Accounts: map[string]uuid.UUID{"wallet": f.wallet.ID}},
	}
}

func postingKeys(ps []domain.Posting) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.AccountID.String() + "|" + string(p.Direction) + "|" + p.Amount.Asset + "|" + strconv.FormatInt(p.Amount.Units, 10)
	}
	sort.Strings(out)
	return out
}

func TestPostingRulesAreVersionedAndReplayable(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	v1, v2 := publishDepositRules(t, svc, f)
	if v1.Version != 1 || v2.Version != 2 || len(v1.RuleHash) != 32 || string(v1.RuleHash) == string(v2.RuleHash) {
		t.Fatalf("versions = %d/%d, hashes %x/%x", v1.Version, v2.Version, v1.RuleHash, v2.RuleHash)
	}

	// v1 asked for explicitly; v2 is the default.
	ev1, tx1, replayed, err := svc.CreatePostingEvent(ctx, f.tenantID,
		depositEvent(f, "dep-1", 1, map[string]int64{"gross": 10000, "net": 9700, "fee": 300}))
	if err != nil || replayed || ev1.RuleVersion != 1 || tx1.PostingRuleID == nil || *tx1.PostingRuleID != v1.ID || len(tx1.Postings) != 3 {
		t.Fatalf("book v1 = (%+v, %+v, %v, %v)", ev1, tx1, replayed, err)
	}
	ev2, tx2, _, err := svc.CreatePostingEvent(ctx, f.tenantID, depositEvent(f, "dep-2", 0, map[string]int64{"gross": 500}))
	if err != nil || ev2.RuleVersion != 2 || *tx2.PostingRuleID != v2.ID {
		t.Fatalf("book latest = (%+v, %v)", ev2, err)
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.PostedNet(domain.NormalCredit) != 10200 {
		t.Errorf("wallet = %d, want 10200", b.PostedNet(domain.NormalCredit))
	}

	// A third version must not change what a retry of dep-2 (latest) returns.
	if _, err := svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{
		LedgerID: f.ledger.ID, EventType: "deposit.settled", Lines: v1.Lines}); err != nil {
		t.Fatalf("publish v3: %v", err)
	}
	again, againTx, replayed, err := svc.CreatePostingEvent(ctx, f.tenantID, depositEvent(f, "dep-2", 0, map[string]int64{"gross": 500}))
	if err != nil || !replayed || again.ID != ev2.ID || againTx.ID != tx2.ID || again.RuleVersion != 2 {
		t.Fatalf("replay = (%+v, %v, %v)", again, replayed, err)
	}
	if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, depositEvent(f, "dep-2", 0, map[string]int64{"gross": 501})); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Fatalf("reused key = %v, want ErrIdempotencyConflict", err)
	}

	// Deterministic replay: the stored rule applied to the stored event gives
	// the stored postings.
	storedEv, storedTx, err := svc.GetPostingEvent(ctx, f.tenantID, ev1.ID)
	if err != nil {
		t.Fatalf("get event: %v", err)
	}
	rule, err := svc.GetPostingRule(ctx, f.tenantID, storedEv.RuleID)
	if err != nil {
		t.Fatalf("get rule: %v", err)
	}
	reapplied, err := rule.Apply(storedEv.Params)
	if err != nil || strings.Join(postingKeys(reapplied), ",") != strings.Join(postingKeys(storedTx.Postings), ",") {
		t.Fatalf("re-applied %v (%v), stored %v", postingKeys(reapplied), err, postingKeys(storedTx.Postings))
	}

	// The rule is in the hash: v4 with the rule line, and the chain verifies.
	var canonical string
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT entry_canonical(id, journal_number, prev_hash) FROM transactions WHERE id = $1`, tx1.ID).Scan(&canonical)
	}); err != nil {
		t.Fatalf("canonical: %v", err)
	}
	if !strings.HasPrefix(canonical, "ledgercore.entry.v4\n") || !strings.Contains(canonical, "\nreverses=\nposting_rule="+v1.ID.String()+"\nreference=") {
		t.Errorf("canonical form:\n%s", canonical)
	}
	if _, breaks, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID); err != nil || len(breaks) != 0 {
		t.Errorf("verify chain = (%v, %v)", breaks, err)
	}

	rules, err := svc.ListPostingRules(ctx, f.tenantID, f.ledger.ID, "deposit.settled", app.Page{Limit: 10})
	if err != nil || len(rules) != 3 || rules[0].Version != 3 {
		t.Fatalf("list = (%d rules, %v)", len(rules), err)
	}
}

func TestPostingEventsRejectWithoutWriting(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	publishDepositRules(t, svc, f)

	other := newLedgerFixture(t, s, f.tenantID, "other")
	if _, err := svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{
		LedgerID: f.ledger.ID, EventType: "alien", Lines: []domain.RuleLine{
			{AccountID: &other.cash.ID, Direction: domain.DirectionDebit, Amount: "a"},
			{Account: "x", Direction: domain.DirectionCredit, Amount: "a"},
		}}); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("rule with another ledger's account = %v, want ErrValidation", err)
	}

	taken := move(f, domain.TransactionPosted, f.cash, f.wallet, 1)
	taken.IdempotencyKey = "taken"
	if _, _, err := s.CreateTransaction(ctx, taken); err != nil {
		t.Fatalf("plain transaction: %v", err)
	}
	for name, c := range map[string]struct {
		in   app.CreatePostingEventInput
		want error
	}{
		"amounts do not balance":    {depositEvent(f, "bad-1", 1, map[string]int64{"gross": 100, "net": 90, "fee": 5}), domain.ErrUnbalanced},
		"missing amount":            {depositEvent(f, "bad-2", 1, map[string]int64{"gross": 100, "net": 100}), domain.ErrInvalidEvent},
		"no such version":           {depositEvent(f, "bad-3", 9, map[string]int64{"gross": 1}), app.ErrNotFound},
		"key held by a transaction": {depositEvent(f, "taken", 0, map[string]int64{"gross": 1}), app.ErrIdempotencyConflict},
	} {
		if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	var events int
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM posting_events`).Scan(&events)
	}); err != nil || events != 0 {
		t.Fatalf("events written = %d (%v), want 0", events, err)
	}

	// Immutability, whoever writes.
	if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, depositEvent(f, "ok", 2, map[string]int64{"gross": 1})); err != nil {
		t.Fatalf("book: %v", err)
	}
	for name, sql := range map[string]string{
		"edit rule":       `UPDATE posting_rules SET lines = '[]'`,
		"delete rule":     `DELETE FROM posting_rules`,
		"edit event":      `UPDATE posting_events SET params = '{}'`,
		"delete event":    `DELETE FROM posting_events`,
		"unlink the rule": `UPDATE transactions SET posting_rule_id = NULL WHERE posting_rule_id IS NOT NULL`,
	} {
		if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql)
			return err
		}); err == nil {
			t.Errorf("%s: committed, want refused", name)
		}
	}
}

// TestPostingEventSettlesItsHold: an event that names hold_id books the
// settlement and captures the hold in the same commit, as a transaction with
// hold_id does. Its key is part of the fingerprint, so a replay with another
// hold is a conflict, and a due hold refuses the event whole.
func TestPostingEventSettlesItsHold(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil { // wallet 9700
		t.Fatalf("fund: %v", err)
	}
	if _, err := svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{
		LedgerID: f.ledger.ID, EventType: "payment.settled", Lines: []domain.RuleLine{
			{Account: "wallet", Direction: domain.DirectionDebit, Amount: "gross"},
			{AccountID: &f.cash.ID, Direction: domain.DirectionCredit, Amount: "gross"},
		}}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	payment := func(key string, hold *uuid.UUID) app.CreatePostingEventInput {
		return app.CreatePostingEventInput{
			LedgerID: f.ledger.ID, EventType: "payment.settled", IdempotencyKey: key, HoldID: hold,
			Params: domain.EventParams{Asset: "USD", Amounts: map[string]int64{"gross": 6000}, Accounts: map[string]uuid.UUID{"wallet": f.wallet.ID}},
		}
	}
	hold, _, err := s.CreateHold(ctx, holdExpiring(f, "auth", 9700, time.Now().UTC().Add(time.Hour))) // available 0
	if err != nil {
		t.Fatalf("hold: %v", err)
	}

	// Without the link the payment would spend reserved funds.
	if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, payment("pay-unlinked", nil)); !errors.Is(err, domain.ErrOverdraft) {
		t.Fatalf("unlinked payment = %v, want ErrOverdraft", err)
	}

	// Linked, the event captures the hold in its transaction: partial capture,
	// the remainder is released.
	ev, tx, replayed, err := svc.CreatePostingEvent(ctx, f.tenantID, payment("pay-1", &hold.ID))
	if err != nil || replayed || tx.HoldID == nil || *tx.HoldID != hold.ID {
		t.Fatalf("settle = (%+v, %+v, %v, %v)", ev, tx, replayed, err)
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.Held != 0 || b.PostedNet(domain.NormalCredit) != 3700 {
		t.Errorf("wallet held=%d posted=%d, want held=0 posted=3700", b.Held, b.PostedNet(domain.NormalCredit))
	}
	if got, err := s.GetHold(ctx, f.tenantID, hold.ID); err != nil || got.Status != domain.HoldCaptured || got.CapturedTransactionID == nil || *got.CapturedTransactionID != tx.ID {
		t.Errorf("hold after settlement = %+v (%v), want captured by %s", got, err, tx.ID)
	}

	// Replay returns the stored event; the same key with no hold, or with
	// another hold, is a conflict and captures nothing.
	again, _, replayed, err := svc.CreatePostingEvent(ctx, f.tenantID, payment("pay-1", &hold.ID))
	if err != nil || !replayed || again.ID != ev.ID {
		t.Fatalf("replay = (%+v, %v, %v), want the stored event", again, replayed, err)
	}
	other, _, err := s.CreateHold(ctx, holdExpiring(f, "other", 100, time.Now().UTC().Add(time.Hour)))
	if err != nil {
		t.Fatalf("other hold: %v", err)
	}
	if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, payment("pay-1", &other.ID)); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Fatalf("same key, other hold = %v, want ErrIdempotencyConflict", err)
	}
	if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, payment("pay-1", nil)); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Fatalf("same key, no hold = %v, want ErrIdempotencyConflict", err)
	}
	if got, err := s.GetHold(ctx, f.tenantID, other.ID); err != nil || got.Status != domain.HoldActive {
		t.Errorf("other hold = %+v (%v), want still active", got, err)
	}

	// A due hold refuses the event, and the whole booking rolls back.
	due, _, err := s.CreateHold(ctx, holdExpiring(f, "due", 100, time.Now().UTC().Add(-time.Minute)))
	if err != nil {
		t.Fatalf("due hold: %v", err)
	}
	if _, _, _, err := svc.CreatePostingEvent(ctx, f.tenantID, payment("pay-due", &due.ID)); !errors.Is(err, domain.ErrHoldExpired) {
		t.Fatalf("due hold = %v, want ErrHoldExpired", err)
	}
	var events int
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM posting_events`).Scan(&events)
	}); err != nil || events != 1 {
		t.Fatalf("events written = %d (%v), want 1 (pay-1 only)", events, err)
	}
}

// TestConcurrentRulePublishesGetDistinctVersions: publishers of one event type
// serialise on an advisory lock, so n concurrent publishes are versions 1..n.
func TestConcurrentRulePublishesGetDistinctVersions(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	const n = 10
	versions := make(chan int, n)
	for range n {
		go func() {
			r, err := svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{
				LedgerID: f.ledger.ID, EventType: "race", Lines: []domain.RuleLine{
					{AccountID: &f.cash.ID, Direction: domain.DirectionDebit, Amount: "a"},
					{Account: "to", Direction: domain.DirectionCredit, Amount: "a"},
				}})
			if err != nil {
				t.Errorf("publish: %v", err)
			}
			versions <- r.Version
		}()
	}
	seen := map[int]bool{}
	for range n {
		seen[<-versions] = true
	}
	for v := 1; v <= n; v++ {
		if !seen[v] {
			t.Errorf("version %d missing: %v", v, seen)
		}
	}
}

// Golden: the fingerprint of an ADR-014 event (no lists) is the one stored
// before ADR-027, so retries of events booked earlier still replay. No
// database needed.
func TestEventFingerprintGoldenADR014(t *testing.T) {
	ev := domain.PostingEvent{
		LedgerID: uuid.MustParse("00000000-0000-0000-0000-000000000001"), EventType: "deposit.settled",
		Params: domain.EventParams{Asset: "USD", Amounts: map[string]int64{"gross": 10000, "net": 9700, "fee": 300},
			Accounts: map[string]uuid.UUID{"wallet": uuid.MustParse("00000000-0000-0000-0000-000000000002")}},
	}
	got := hex.EncodeToString(eventFingerprint(ev, 0, domain.Transaction{Reference: "r-1", Metadata: map[string]string{"k": "v"}}))
	if want := "1fba61eda05bd3145dfcac3b1d6a3f7f7c6f08ca487d8ed3943cf2907f14dac1"; got != want {
		t.Fatalf("ADR-014 event fingerprint changed: %s, want %s", got, want)
	}
	ev.Params.Lists = map[string][]domain.EventItem{"sellers": {}}
	if hex.EncodeToString(eventFingerprint(ev, 0, domain.Transaction{Reference: "r-1", Metadata: map[string]string{"k": "v"}})) == got {
		t.Fatal("fingerprint ignores the event's lists")
	}
}

// An order with two sellers and a 12 % commission, booked through one rule
// (ADR-027): repeated lines, computed amounts, stored and replayable.
func TestPostingEventWithRepeatedLines(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	svc := app.NewService(s)
	ctx := context.Background()
	s1, s2 := mustAccount(t, s, f, "liabilities:seller:a"), mustAccount(t, s, f, "liabilities:seller:b")
	rule, err := svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{
		LedgerID: f.ledger.ID, EventType: "order.paid",
		Computed: []domain.RuleAmount{
			{Name: "commission", Each: "sellers", Op: domain.OpMul, Of: []string{"amount"}, Factor: "0.12", Rounding: domain.RoundHalfUp},
			{Name: "payout", Each: "sellers", Op: domain.OpSub, Of: []string{"amount", "commission"}},
			{Name: "gross", Op: domain.OpSum, Of: []string{"sellers.amount"}},
		},
		Lines: []domain.RuleLine{
			{AccountID: &f.cash.ID, Direction: domain.DirectionDebit, Amount: "gross"},
			{Each: "sellers", Account: "seller", Direction: domain.DirectionCredit, Amount: "payout"},
			{Each: "sellers", AccountID: &f.fees.ID, Direction: domain.DirectionCredit, Amount: "commission"},
		}})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	item := func(acc uuid.UUID, units int64) domain.EventItem {
		return domain.EventItem{Amounts: map[string]int64{"amount": units}, Accounts: map[string]uuid.UUID{"seller": acc}}
	}
	in := app.CreatePostingEventInput{
		LedgerID: f.ledger.ID, EventType: "order.paid", IdempotencyKey: "order-1",
		Params: domain.EventParams{Asset: "USD", Lists: map[string][]domain.EventItem{
			"sellers": {item(s1.ID, 60_005), item(s2.ID, 40_000)}}},
	}
	ev, tx, replayed, err := svc.CreatePostingEvent(ctx, f.tenantID, in)
	if err != nil || replayed || len(tx.Postings) != 5 || *tx.PostingRuleID != rule.ID {
		t.Fatalf("book = (%+v, %v, %v)", tx, replayed, err)
	}
	if b := balanceFor(t, s, f.tenantID, f.fees.ID, "USD"); b.PostedNet(domain.NormalCredit) != 12_001 {
		t.Errorf("fees = %d, want 12001", b.PostedNet(domain.NormalCredit))
	}
	again, _, replayed, err := svc.CreatePostingEvent(ctx, f.tenantID, in)
	if err != nil || !replayed || again.ID != ev.ID {
		t.Fatalf("replay = (%v, %v)", replayed, err)
	}
	stored, storedTx, err := svc.GetPostingEvent(ctx, f.tenantID, ev.ID)
	if err != nil || len(stored.Params.Lists["sellers"]) != 2 {
		t.Fatalf("stored event = (%+v, %v)", stored.Params, err)
	}
	got, err := svc.GetPostingRule(ctx, f.tenantID, rule.ID)
	if err != nil || len(got.Computed) != 3 {
		t.Fatalf("stored rule = (%+v, %v)", got.Computed, err)
	}
	reapplied, err := got.Apply(stored.Params)
	if err != nil || strings.Join(postingKeys(reapplied), ",") != strings.Join(postingKeys(storedTx.Postings), ",") {
		t.Fatalf("re-applied %v (%v), stored %v", postingKeys(reapplied), err, postingKeys(storedTx.Postings))
	}
}

// A converting rule (ADR-028): 100.00 USD to EUR at the quote's 0.9213, 1 %
// kept as spread, booked as a posting group that cites the quote, one member
// per asset, each carrying the rule.
func TestPostingEventConvertsThroughARule(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFXFixture(t, s)
	ctx := context.Background()
	rule, err := f.svc.CreatePostingRule(ctx, f.tenantID, app.CreatePostingRuleInput{
		LedgerID: f.ledger.ID, EventType: "fx.convert", FX: &domain.RuleFX{AccountID: &f.fx.ID},
		Computed: []domain.RuleAmount{
			{Name: "mid", Op: domain.OpConvert, Of: []string{"sold"}, Rounding: domain.RoundDown},
			{Name: "bought", Op: domain.OpMul, Of: []string{"mid"}, Factor: "0.99", Rounding: domain.RoundDown},
			{Name: "spread", Op: domain.OpSub, Of: []string{"mid", "bought"}},
		},
		Lines: []domain.RuleLine{
			{Account: "from", Direction: domain.DirectionDebit, Amount: "sold", Asset: "USD"},
			{AccountID: &f.fx.ID, Direction: domain.DirectionCredit, Amount: "sold", Asset: "USD"},
			{AccountID: &f.fx.ID, Direction: domain.DirectionDebit, Amount: "mid", Asset: "EUR"},
			{Account: "to", Direction: domain.DirectionCredit, Amount: "bought", Asset: "EUR"},
			{AccountID: &f.fees.ID, Direction: domain.DirectionCredit, Amount: "spread", Asset: "EUR"},
		}})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	event := func(key string, quote uuid.UUID) app.CreatePostingEventInput {
		return app.CreatePostingEventInput{LedgerID: f.ledger.ID, EventType: "fx.convert", IdempotencyKey: key,
			Params: domain.EventParams{Amounts: map[string]int64{"sold": 10_000}, FXQuoteID: &quote,
				Accounts: map[string]uuid.UUID{"from": f.wallet.ID, "to": f.eurWallet.ID}}}
	}
	ev, first, replayed, err := f.svc.CreatePostingEvent(ctx, f.tenantID, event("conv-1", f.quote.ID))
	if err != nil || replayed || ev.PostingGroupID == nil || first.PostingGroupID == nil || *first.PostingGroupID != *ev.PostingGroupID {
		t.Fatalf("book = (%+v, %+v, %v, %v)", ev, first, replayed, err)
	}
	g, err := f.svc.GetPostingGroup(ctx, f.tenantID, *ev.PostingGroupID)
	if err != nil || len(g.Transactions) != 2 || g.FX == nil || g.FX.QuoteID != f.quote.ID || g.FX.AccountID != f.fx.ID {
		t.Fatalf("group = (%+v, %v)", g, err)
	}
	for i, m := range g.Transactions {
		if m.PostingRuleID == nil || *m.PostingRuleID != rule.ID || m.IdempotencyKey != []string{"conv-1/1", "conv-1/2"}[i] {
			t.Errorf("member %d = %+v", i, m)
		}
	}
	// 100.00 USD × 0.9213 = 92.13 EUR mid; the customer gets 91.20, 0.93 is spread.
	if b := balanceFor(t, s, f.tenantID, f.eurWallet.ID, "EUR"); b.PostedNet(domain.NormalCredit) != 9_120 {
		t.Errorf("EUR wallet = %d, want 9120", b.PostedNet(domain.NormalCredit))
	}
	if b := balanceFor(t, s, f.tenantID, f.fees.ID, "EUR"); b.PostedNet(domain.NormalCredit) != 93 {
		t.Errorf("spread = %d, want 93", b.PostedNet(domain.NormalCredit))
	}

	again, _, replayed, err := f.svc.CreatePostingEvent(ctx, f.tenantID, event("conv-1", f.quote.ID))
	if err != nil || !replayed || again.ID != ev.ID || again.PostingGroupID == nil || *again.PostingGroupID != g.ID {
		t.Fatalf("replay = (%+v, %v, %v)", again, replayed, err)
	}
	stored, _, err := f.svc.GetPostingEvent(ctx, f.tenantID, ev.ID)
	if err != nil || stored.Params.FXQuoteID == nil || *stored.Params.FXQuoteID != f.quote.ID {
		t.Fatalf("stored event = (%+v, %v)", stored, err)
	}
	reapplied, err := rule.ApplyQuote(stored.Params, &f.quote)
	var all []domain.Posting
	for _, m := range g.Transactions {
		all = append(all, m.Postings...)
	}
	if err != nil || strings.Join(postingKeys(reapplied), ",") != strings.Join(postingKeys(all), ",") {
		t.Fatalf("re-applied %v (%v), stored %v", postingKeys(reapplied), err, postingKeys(all))
	}
	var canonical string
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT entry_canonical(id, journal_number, prev_hash) FROM transactions WHERE id = $1`, first.ID).Scan(&canonical)
	}); err != nil {
		t.Fatalf("canonical: %v", err)
	}
	if !strings.HasPrefix(canonical, "ledgercore.entry.v4\n") || !strings.Contains(canonical, "posting_group="+g.ID.String()) ||
		!strings.Contains(canonical, "posting_rule="+rule.ID.String()) {
		t.Errorf("canonical form:\n%s", canonical)
	}
	if _, breaks, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID); err != nil || len(breaks) != 0 {
		t.Errorf("verify chain = (%v, %v)", breaks, err)
	}

	// An expired quote, an unknown one, a missing one: refused, nothing written.
	expired := domain.FXQuote{ID: uuid.New(), TenantID: f.tenantID, BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213",
		Source: "test", QuotedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(-time.Minute), CreatedAt: time.Now()}
	if _, err := s.CreateFXQuote(ctx, expired); err != nil {
		t.Fatalf("store expired quote: %v", err)
	}
	noQuote := event("conv-none", f.quote.ID)
	noQuote.Params.FXQuoteID = nil
	for name, c := range map[string]struct {
		in   app.CreatePostingEventInput
		want error
	}{
		"expired": {event("conv-expired", expired.ID), domain.ErrQuoteExpired},
		"unknown": {event("conv-unknown", uuid.New()), app.ErrNotFound},
		"missing": {noQuote, domain.ErrInvalidEvent},
	} {
		if _, _, _, err := f.svc.CreatePostingEvent(ctx, f.tenantID, c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if b := balanceFor(t, s, f.tenantID, f.eurWallet.ID, "EUR"); b.PostedNet(domain.NormalCredit) != 9_120 {
		t.Errorf("EUR wallet after refusals = %d, want 9120", b.PostedNet(domain.NormalCredit))
	}
}
