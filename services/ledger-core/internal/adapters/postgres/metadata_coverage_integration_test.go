// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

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
	rows, err := s.Coverage(ctx, f.tenantID, f.ledger.ID)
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
	rows, err = s.Coverage(ctx, f.tenantID, f.ledger.ID)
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
	if rows, err = s.Coverage(ctx, f.tenantID, f.ledger.ID); err != nil || len(rows) != 2 || rows[0].Asset != "EUR" || !rows[0].Covered() {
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

	if _, err := s.Coverage(ctx, f.tenantID, uuid.New()); err == nil {
		t.Fatal("coverage of an unknown ledger must fail")
	}
}
