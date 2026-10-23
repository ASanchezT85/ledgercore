// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

type fxFixture struct {
	fixture
	svc       *app.Service
	eurWallet domain.Account
	fx        domain.Account
	quote     domain.FXQuote
}

// newFXFixture: a USD wallet funded with 200.00, an empty EUR wallet, a
// conversion account and a USD->EUR quote at 0.9213 valid for an hour.
func newFXFixture(t *testing.T, s *Store) fxFixture {
	t.Helper()
	ctx := context.Background()
	f := fxFixture{fixture: newFixture(t, s), svc: app.NewService(s)}
	if _, _, err := s.CreateTransaction(ctx, move(f.fixture, domain.TransactionPosted, f.cash, f.wallet, 20000)); err != nil {
		t.Fatalf("fund wallet: %v", err)
	}
	var err error
	f.eurWallet, err = s.CreateAccount(ctx, domain.Account{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: "customer:c1:wallet-eur",
		Path: "customer:c1:wallet-eur", Type: domain.AccountLiability, NormalBalance: domain.NormalCredit,
		Status: domain.AccountActive, CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("create eur wallet: %v", err)
	}
	f.fx = mustAccount(t, s, f.fixture, "assets:fx")
	f.quote, err = f.svc.CreateFXQuote(ctx, f.tenantID, app.CreateFXQuoteInput{
		BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213", Source: "test", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("create quote: %v", err)
	}
	return f
}

func legIn(account uuid.UUID, d domain.Direction, asset string, units int64) app.PostingInput {
	return app.PostingInput{AccountID: account, Direction: d, Amount: money.Amount{Asset: asset, Units: units}}
}

// conversion is the customer selling usd minor units of USD for eur of EUR.
func (f fxFixture) conversion(key string, usd, eur int64) app.CreatePostingGroupInput {
	return app.CreatePostingGroupInput{
		LedgerID: f.ledger.ID, IdempotencyKey: key, Reference: "fx-1",
		FX: &domain.GroupFX{QuoteID: f.quote.ID, AccountID: f.fx.ID},
		Transactions: []app.GroupTransactionInput{
			{Description: "USD leg", Postings: []app.PostingInput{
				legIn(f.wallet.ID, domain.DirectionDebit, "USD", usd), legIn(f.fx.ID, domain.DirectionCredit, "USD", usd)}},
			{Description: "EUR leg", Postings: []app.PostingInput{
				legIn(f.fx.ID, domain.DirectionDebit, "EUR", eur), legIn(f.eurWallet.ID, domain.DirectionCredit, "EUR", eur)}},
		},
	}
}

func TestPostingGroupConvertsAtTheQuote(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFXFixture(t, s)
	ctx := context.Background()

	g, replayed, err := f.svc.CreatePostingGroup(ctx, f.tenantID, f.conversion("conv-1", 10000, 9213))
	if err != nil || replayed {
		t.Fatalf("create group = (%v, %v), want created", replayed, err)
	}
	if len(g.Transactions) != 2 || g.FX == nil || g.FX.QuoteID != f.quote.ID {
		t.Fatalf("group = %+v", g)
	}
	for i, m := range g.Transactions {
		if m.PostingGroupID == nil || *m.PostingGroupID != g.ID || m.Status != domain.TransactionPosted ||
			m.IdempotencyKey != []string{"conv-1/1", "conv-1/2"}[i] {
			t.Errorf("member %d = %+v", i, m)
		}
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.PostedNet(domain.NormalCredit) != 10000 {
		t.Errorf("USD wallet = %d, want 10000", b.PostedNet(domain.NormalCredit))
	}
	if b := balanceFor(t, s, f.tenantID, f.eurWallet.ID, "EUR"); b.PostedNet(domain.NormalCredit) != 9213 {
		t.Errorf("EUR wallet = %d, want 9213", b.PostedNet(domain.NormalCredit))
	}

	// Same key and payload replays the same group; another payload conflicts.
	again, replayed, err := f.svc.CreatePostingGroup(ctx, f.tenantID, f.conversion("conv-1", 10000, 9213))
	if err != nil || !replayed || again.ID != g.ID || len(again.Transactions) != 2 ||
		again.Transactions[0].ID != g.Transactions[0].ID {
		t.Fatalf("replay = (%+v, %v, %v), want the stored group", again, replayed, err)
	}
	if _, _, err := f.svc.CreatePostingGroup(ctx, f.tenantID, f.conversion("conv-1", 10000, 9214)); !errors.Is(err, app.ErrIdempotencyConflict) {
		t.Fatalf("reused key, new payload = %v, want ErrIdempotencyConflict", err)
	}
	got, err := f.svc.GetPostingGroup(ctx, f.tenantID, g.ID)
	if err != nil || len(got.Transactions) != 2 || got.Transactions[1].ID != g.Transactions[1].ID || got.FX.AccountID != f.fx.ID {
		t.Fatalf("get = (%+v, %v)", got, err)
	}

	// Membership is in the hash: the members serialize as v3 with the group
	// line, and the whole chain still verifies.
	var canonical string
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT entry_canonical(id, journal_number, prev_hash) FROM transactions WHERE id = $1`,
			g.Transactions[0].ID).Scan(&canonical)
	}); err != nil {
		t.Fatalf("canonical: %v", err)
	}
	if !strings.HasPrefix(canonical, "ledgercore.entry.v3\n") || !strings.Contains(canonical, "\nreverses=\nposting_group="+g.ID.String()+"\nreference=") {
		t.Errorf("member canonical form:\n%s", canonical)
	}
	if _, breaks, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID); err != nil || len(breaks) != 0 {
		t.Errorf("verify chain = (%v, %v), want no breaks", breaks, err)
	}
}

func TestPostingGroupRejectsWithoutWriting(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFXFixture(t, s)
	ctx := context.Background()

	expired := domain.FXQuote{ID: uuid.New(), TenantID: f.tenantID, BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213",
		Source: "test", QuotedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(-time.Minute), CreatedAt: time.Now()}
	if _, err := s.CreateFXQuote(ctx, expired); err != nil {
		t.Fatalf("store expired quote: %v", err)
	}
	stale := f.conversion("stale", 10000, 9213)
	stale.FX.QuoteID = expired.ID

	// A plain transaction already owns the key the second member would get.
	taken := move(f.fixture, domain.TransactionPosted, f.cash, f.wallet, 1)
	taken.IdempotencyKey = "taken/2"
	if _, _, err := s.CreateTransaction(ctx, taken); err != nil {
		t.Fatalf("plain transaction: %v", err)
	}
	mixed := f.conversion("mixed", 10000, 9213)
	mixed.Transactions[0].Postings = append(mixed.Transactions[0].Postings,
		legIn(f.cash.ID, domain.DirectionDebit, "EUR", 1), legIn(f.fx.ID, domain.DirectionCredit, "EUR", 1))

	for name, c := range map[string]struct {
		in   app.CreatePostingGroupInput
		want error
	}{
		"rate off by more than a unit": {f.conversion("off", 10000, 9215), domain.ErrRateMismatch},
		"expired quote":                {stale, domain.ErrQuoteExpired},
		"member key taken":             {f.conversion("taken", 10000, 9213), app.ErrIdempotencyConflict},
		"mixed-asset member":           {mixed, domain.ErrMixedAssetEntry},
		// The second member overdraws the strict EUR wallet: the USD leg
		// that came first must roll back with it.
		"later member fails": {f.conversion("overdraw", 10000, 9213), nil},
	} {
		t.Run(name, func(t *testing.T) {
			in := c.in
			want := c.want
			if want == nil {
				in.FX = nil
				in.Transactions[1].Postings = []app.PostingInput{
					legIn(f.eurWallet.ID, domain.DirectionDebit, "EUR", 1), legIn(f.fx.ID, domain.DirectionCredit, "EUR", 1)}
				want = domain.ErrOverdraft
			}
			if _, _, err := f.svc.CreatePostingGroup(ctx, f.tenantID, in); !errors.Is(err, want) {
				t.Fatalf("create = %v, want %v", err, want)
			}
			var groups int
			if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT count(*) FROM posting_groups WHERE idempotency_key = $1`, in.IdempotencyKey).Scan(&groups)
			}); err != nil || groups != 0 {
				t.Fatalf("groups written = %d (%v), want 0", groups, err)
			}
		})
	}
	if b := balanceFor(t, s, f.tenantID, f.wallet.ID, "USD"); b.PostedNet(domain.NormalCredit) != 20001 {
		t.Errorf("USD wallet = %d, want 20001 (nothing moved)", b.PostedNet(domain.NormalCredit))
	}
}

func TestPostingGroupDatabaseGuards(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFXFixture(t, s)
	ctx := context.Background()
	g, _, err := f.svc.CreatePostingGroup(ctx, f.tenantID, f.conversion("guards", 10000, 9213))
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	exec := func(sql string, args ...any) error {
		return pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, args...)
			return err
		})
	}
	for name, sql := range map[string]string{
		"edit quote rate": `UPDATE fx_quotes SET rate = 1 WHERE id = $1`,
		"delete quote":    `DELETE FROM fx_quotes WHERE id = $1`,
		"edit group":      `UPDATE posting_groups SET fx_quote_id = NULL, fx_account_id = NULL WHERE fx_quote_id = $1`,
		"delete group":    `DELETE FROM posting_groups WHERE fx_quote_id = $1`,
		"leave the group": `UPDATE transactions SET posting_group_id = NULL WHERE posting_group_id IN (SELECT id FROM posting_groups WHERE fx_quote_id = $1)`,
	} {
		if err := exec(sql, f.quote.ID); err == nil {
			t.Errorf("%s: committed, want refused", name)
		}
	}

	// Direct SQL: a draft member of the group with a second asset is refused
	// by the schema, whoever writes it; one asset commits.
	member := func(assets ...string) error {
		return pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
			id := uuid.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO transactions (id, tenant_id, ledger_id, idempotency_key, status, effective_at, created_at, posting_group_id)
				VALUES ($1, $2, $3, $4, 'draft', now(), now(), $5)`, id, f.tenantID, f.ledger.ID, "direct-"+uuid.NewString(), g.ID); err != nil {
				return err
			}
			for _, asset := range assets {
				if _, err := tx.Exec(ctx, `
					INSERT INTO postings (id, tenant_id, ledger_id, transaction_id, account_id, direction, asset, amount, created_at)
					VALUES ($1, $2, $3, $4, $5, 'DEBIT', $6, 1, now())`, uuid.New(), f.tenantID, f.ledger.ID, id, f.cash.ID, asset); err != nil {
					return err
				}
			}
			return nil
		})
	}
	var pgErr *pgconn.PgError
	if err := member("USD", "EUR"); !errors.As(err, &pgErr) || pgErr.ConstraintName != "posting_group_member_single_asset" {
		t.Errorf("mixed member via SQL = %v, want posting_group_member_single_asset", err)
	}
	if err := member("USD", "USD"); err != nil {
		t.Errorf("single-asset member via SQL = %v, want committed", err)
	}
}

// TestOppositeGroupsDoNotDeadlock races groups that touch the same balance
// rows with their members in opposite order: every one must commit.
func TestOppositeGroupsDoNotDeadlock(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFXFixture(t, s)
	ctx := context.Background()
	usd := app.GroupTransactionInput{Postings: []app.PostingInput{
		legIn(f.wallet.ID, domain.DirectionDebit, "USD", 1), legIn(f.fx.ID, domain.DirectionCredit, "USD", 1)}}
	eur := app.GroupTransactionInput{Postings: []app.PostingInput{
		legIn(f.fx.ID, domain.DirectionDebit, "EUR", 1), legIn(f.eurWallet.ID, domain.DirectionCredit, "EUR", 1)}}
	const n = 20
	errs := make(chan error, n)
	for i := range n {
		members := []app.GroupTransactionInput{usd, eur}
		if i%2 == 1 {
			members = []app.GroupTransactionInput{eur, usd}
		}
		go func() {
			_, _, err := f.svc.CreatePostingGroup(ctx, f.tenantID, app.CreatePostingGroupInput{
				LedgerID: f.ledger.ID, IdempotencyKey: "race-" + uuid.NewString(), Transactions: members})
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Errorf("group: %v", err)
		}
	}
	if b := balanceFor(t, s, f.tenantID, f.eurWallet.ID, "EUR"); b.PostedNet(domain.NormalCredit) != n {
		t.Errorf("EUR wallet = %d, want %d", b.PostedNet(domain.NormalCredit), n)
	}
}
