// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

func TestMetadataAllowlist(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := apiContext(t, "req-metadata-policy", "api_key:"+uuid.NewString())

	policy := domain.MetadataPolicy{TransactionKeys: []string{"order"}, AccountKeys: []string{}}
	l, err := s.SetMetadataPolicy(ctx, f.tenantID, f.ledger.ID, policy)
	if err != nil {
		t.Fatalf("set policy: %v", err)
	}
	if !l.MetadataPolicy.Equal(policy) {
		t.Fatalf("returned policy = %+v", l.MetadataPolicy)
	}
	// The same policy again changes nothing and is not audited.
	if _, err := s.SetMetadataPolicy(ctx, f.tenantID, f.ledger.ID, policy); err != nil {
		t.Fatalf("repeat policy: %v", err)
	}
	if got, err := s.GetLedger(context.Background(), f.tenantID, f.ledger.ID); err != nil || !got.MetadataPolicy.Equal(policy) {
		t.Fatalf("stored policy = %+v (%v)", got.MetadataPolicy, err)
	}

	ok := postedTx(f, "md-ok", 10_000)
	ok.Metadata = map[string]string{"order": "ord_1"}
	if _, _, err := s.CreateTransaction(ctx, ok); err != nil {
		t.Fatalf("allowed key: %v", err)
	}
	bad := postedTx(f, "md-bad", 10_000)
	bad.Metadata = map[string]string{"order": "ord_2", "channel": "web"}
	if _, _, err := s.CreateTransaction(ctx, bad); !errors.Is(err, domain.ErrMetadataKeyNotAllowed) {
		t.Fatalf("transaction with a key outside the allowlist: err = %v", err)
	}
	if _, err := s.GetTransaction(context.Background(), f.tenantID, bad.ID); err == nil {
		t.Fatal("the rejected transaction was written")
	}
	h := newHold(f, f.wallet, 100)
	h.Metadata = map[string]string{"channel": "web"}
	if _, _, err := s.CreateHold(ctx, h); !errors.Is(err, domain.ErrMetadataKeyNotAllowed) {
		t.Fatalf("hold with a key outside the allowlist: err = %v", err)
	}
	acc := domain.Account{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: "assets:bank",
		Path: "assets:bank", Type: domain.AccountAsset, NormalBalance: domain.NormalDebit, Status: "active",
		Metadata: map[string]string{"bank": "x"}, CreatedAt: time.Now().UTC()}
	if _, err := s.CreateAccount(ctx, acc); !errors.Is(err, domain.ErrMetadataKeyNotAllowed) {
		t.Fatalf("account under an empty allowlist: err = %v", err)
	}
	acc.Metadata = nil
	if _, err := s.CreateAccount(ctx, acc); err != nil {
		t.Fatalf("account without metadata: %v", err)
	}

	// The validated metadata is part of the chained entry, and the chain holds.
	if _, breaks, err := s.VerifyChain(context.Background(), f.tenantID, f.ledger.ID); err != nil || len(breaks) != 0 {
		t.Fatalf("verify chain: %v, breaks %+v", err, breaks)
	}

	// Removing the allowlist accepts any key again.
	if _, err := s.SetMetadataPolicy(ctx, f.tenantID, f.ledger.ID, domain.MetadataPolicy{}); err != nil {
		t.Fatalf("clear policy: %v", err)
	}
	if _, _, err := s.CreateTransaction(ctx, bad); err != nil {
		t.Fatalf("after clearing the allowlist: %v", err)
	}

	trail := auditTrail(t, pool, f.tenantID)
	var updates []int
	for i, e := range trail {
		if e.Action == "ledger.metadata_policy.update" {
			updates = append(updates, i)
		}
	}
	if len(updates) != 2 {
		t.Fatalf("got %d metadata policy audit rows, want 2", len(updates))
	}
	first := trail[updates[0]]
	if first.ResourceID != f.ledger.ID.String() || first.RequestID == nil || *first.RequestID != "req-metadata-policy" {
		t.Fatalf("audit row = %+v", first)
	}
	if jsonField(t, first.Before, "transaction_keys") != nil {
		t.Errorf("before = %s, want no allowlist", first.Before)
	}
	if keys, _ := jsonField(t, first.After, "transaction_keys").([]any); len(keys) != 1 || keys[0] != "order" {
		t.Errorf("after = %s, want transaction_keys [order]", first.After)
	}
}

// coverageSetup funds a customer-class `assets:bank` with 60 and the fixture
// wallet with 100, and returns the permissive customer wallet to go negative.
func coverageSetup(t *testing.T, s *Store, f fixture) domain.Account {
	t.Helper()
	ctx := context.Background()
	bank := domain.Account{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: "assets:bank",
		Path: "assets:bank", Type: domain.AccountAsset, NormalBalance: domain.NormalDebit, Status: domain.AccountActive,
		FundClass: domain.FundCustomer, CreatedAt: time.Now().UTC()}
	if _, err := s.CreateAccount(ctx, bank); err != nil {
		t.Fatalf("create bank: %v", err)
	}
	world := extraAccount(t, s, f, "customer:c2:wallet", domain.AccountLiability, domain.NormalCredit, true)
	for _, tx := range []domain.Transaction{
		move(f, domain.TransactionPosted, bank, f.fees, 60),      // 60 of customer backing
		move(f, domain.TransactionPosted, f.cash, f.wallet, 100), // wallet owed 100
	} {
		if _, _, err := s.CreateTransaction(ctx, tx); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}
	return world
}

// A wallet in the red is a debt of that customer, not money that backs the
// others: it must not shrink what the platform owes the rest (6.11).
func TestCoverageDoesNotNetNegativeWallets(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	world := coverageSetup(t, s, f)

	// No negative wallet yet: 100 owed, 60 backing.
	rows, err := s.Coverage(context.Background(), f.tenantID, f.ledger.ID, nil)
	want := domain.CoverageRow{Asset: "USD", Assets: 60, Liabilities: 100}
	if err != nil || len(rows) != 1 || rows[0] != want || rows[0].Shortfall() != 40 {
		t.Fatalf("without negatives = %+v (%v), want %+v", rows, err, want)
	}

	// The second wallet goes to -40. Netted, owed would be 60 and "covered";
	// now owed stays 100, the 40 is a receivable and the shortfall is 40.
	if _, _, err := s.CreateTransaction(context.Background(), move(f, domain.TransactionPosted, world, f.fees, 40)); err != nil {
		t.Fatalf("overdraw: %v", err)
	}
	rows, err = s.Coverage(context.Background(), f.tenantID, f.ledger.ID, nil)
	want = domain.CoverageRow{Asset: "USD", Assets: 60, Liabilities: 100, Receivables: 40, NegativeAccounts: 1}
	if err != nil || len(rows) != 1 || rows[0] != want || rows[0].Covered() || rows[0].Shortfall() != 40 {
		t.Fatalf("with a negative wallet = %+v (%v), want %+v", rows, err, want)
	}
}

func TestFundClassAndCoverage(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	// Defaults by type: the wallet (liability) is customer, cash (asset) own.
	for _, c := range []struct {
		a    domain.Account
		want domain.FundClass
	}{{f.wallet, domain.FundCustomer}, {f.cash, domain.FundOwn}, {f.fees, domain.FundOwn}} {
		got, err := s.GetAccount(ctx, f.tenantID, c.a.ID)
		if err != nil || got.FundClass != c.want {
			t.Fatalf("%s fund_class = %q (%v), want %q", c.a.Path, got.FundClass, err, c.want)
		}
	}

	// 10000 in: 9700 owed to the customer, 300 of fees.
	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "cov-fund", 10_000)); err != nil {
		t.Fatalf("fund: %v", err)
	}
	rows, err := s.Coverage(ctx, f.tenantID, f.ledger.ID, nil)
	if err != nil {
		t.Fatalf("coverage: %v", err)
	}
	if len(rows) != 1 || rows[0] != (domain.CoverageRow{Asset: "USD", Assets: 0, Liabilities: 9_700}) || rows[0].Covered() || rows[0].Shortfall() != 9_700 {
		t.Fatalf("uncovered coverage = %+v", rows)
	}

	// Marking cash as customer funds covers the wallet.
	customer := domain.FundCustomer
	if _, err := s.UpdateAccount(apiContext(t, "req-fund-class", "api_key:"+uuid.NewString()), f.tenantID, f.cash.ID,
		domain.AccountUpdate{FundClass: &customer}, time.Now().UTC()); err != nil {
		t.Fatalf("set fund class: %v", err)
	}
	rows, err = s.Coverage(ctx, f.tenantID, f.ledger.ID, nil)
	if err != nil {
		t.Fatalf("coverage: %v", err)
	}
	if len(rows) != 1 || rows[0].Assets != 10_000 || rows[0].Liabilities != 9_700 || !rows[0].Covered() || rows[0].Shortfall() != 0 {
		t.Fatalf("covered coverage = %+v", rows)
	}

	// A customer-class asset in another currency with nothing owed is covered.
	eur := domain.Transaction{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, IdempotencyKey: "cov-eur",
		Status: domain.TransactionPosted, EffectiveAt: time.Now().UTC(), CreatedAt: time.Now().UTC(),
		Postings: []domain.Posting{
			{ID: uuid.New(), AccountID: f.cash.ID, Direction: domain.DirectionDebit, Amount: money.Amount{Asset: "EUR", Units: 50}},
			{ID: uuid.New(), AccountID: f.fees.ID, Direction: domain.DirectionCredit, Amount: money.Amount{Asset: "EUR", Units: 50}},
		}}
	if _, _, err := s.CreateTransaction(ctx, eur); err != nil {
		t.Fatalf("eur: %v", err)
	}
	if rows, err = s.Coverage(ctx, f.tenantID, f.ledger.ID, nil); err != nil || len(rows) != 2 || rows[0].Asset != "EUR" || !rows[0].Covered() {
		t.Fatalf("coverage with EUR = %+v (%v)", rows, err)
	}

	trail := auditTrail(t, pool, f.tenantID)
	if len(trail) != 1 || trail[0].Action != "account.update" ||
		jsonField(t, trail[0].Before, "fund_class") != "own" || jsonField(t, trail[0].After, "fund_class") != "customer" {
		t.Fatalf("audit trail = %+v", trail)
	}
	if ev := lastAccountUpdated(t, pool, f.tenantID); ev.FundClass != "customer" || ev.PreviousFundClass != "own" {
		t.Fatalf("event = %+v", ev)
	}

	if _, err := s.Coverage(ctx, f.tenantID, uuid.New(), nil); err == nil {
		t.Fatal("coverage of an unknown ledger must fail")
	}
}
