// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

type chainLink struct {
	id            uuid.UUID
	status        string
	journalNumber *int64
	prevHash      []byte
	entryHash     []byte
}

// chainOf reads every transaction of a ledger with its chain columns, chained
// ones first in journal order.
func chainOf(t *testing.T, pool *pgxpool.Pool, tenantID, ledgerID uuid.UUID) []chainLink {
	t.Helper()
	var out []chainLink
	if err := pgxutil.WithTenantTx(context.Background(), pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(context.Background(), `
			SELECT id, status, journal_number, prev_hash, entry_hash
			FROM transactions WHERE ledger_id = $1
			ORDER BY journal_number NULLS LAST, id`, ledgerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l chainLink
			if err := rows.Scan(&l.id, &l.status, &l.journalNumber, &l.prevHash, &l.entryHash); err != nil {
				return err
			}
			out = append(out, l)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read chain: %v", err)
	}
	return out
}

// assertGapFree checks that the posted entries of a ledger are numbered 1..n
// with each prev_hash the previous entry_hash, drafts are unchained, and the
// verifier agrees. It returns the chained links.
func assertGapFree(t *testing.T, s *Store, pool *pgxpool.Pool, tenantID, ledgerID uuid.UUID) []chainLink {
	t.Helper()
	var chained []chainLink
	prev := make([]byte, 32)
	for _, l := range chainOf(t, pool, tenantID, ledgerID) {
		if l.status == "draft" {
			if l.journalNumber != nil {
				t.Errorf("draft %s has journal_number %d", l.id, *l.journalNumber)
			}
			continue
		}
		if l.journalNumber == nil {
			t.Fatalf("%s transaction %s is not chained", l.status, l.id)
		}
		chained = append(chained, l)
		if want := int64(len(chained)); *l.journalNumber != want {
			t.Fatalf("journal_number %d at position %d: gap or duplicate", *l.journalNumber, want)
		}
		if !bytes.Equal(l.prevHash, prev) {
			t.Fatalf("journal_number %d: prev_hash does not link to the previous entry", *l.journalNumber)
		}
		prev = l.entryHash
	}
	head, breaks, err := s.VerifyChain(context.Background(), tenantID, ledgerID)
	if err != nil || len(breaks) != 0 {
		t.Fatalf("verify = %+v, %v; want intact", breaks, err)
	}
	if head.JournalNumber != int64(len(chained)) || !bytes.Equal(head.EntryHash, prev) {
		t.Fatalf("head = %d/%x, want %d/%x", head.JournalNumber, head.EntryHash, len(chained), prev)
	}
	return chained
}

func TestJournalSequenceIsGapFreeUnderConcurrentPostings(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	seed, _, err := s.CreateTransaction(ctx, postedTx(f, "chain-seed", 10000))
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	draft := postedTx(f, "chain-draft", 2000)
	draft.Status, draft.PostedAt = domain.TransactionDraft, nil
	if _, _, err := s.CreateTransaction(ctx, draft); err != nil {
		t.Fatalf("draft: %v", err)
	}
	if links := assertGapFree(t, s, pool, f.tenantID, f.ledger.ID); len(links) != 1 {
		t.Fatalf("before the race %d entries are chained, want 1 (the draft is not an entry)", len(links))
	}

	// Postings, a draft being posted and a reversal, all racing in one ledger.
	// Each worker moves between its own two accounts: postings sharing balance
	// rows would already be serialised by those row locks, and only the chain
	// lock must keep disjoint postings of one ledger from taking the same number.
	const workers = 16
	txs := make([]domain.Transaction, workers)
	for i := range txs {
		now := time.Now().UTC()
		var legs [2]domain.Account
		for j, nb := range []domain.NormalBalance{domain.NormalDebit, domain.NormalCredit} {
			legs[j] = domain.Account{
				ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
				Name: fmt.Sprintf("race:%d:%d", i, j), Path: fmt.Sprintf("race:%d:%d", i, j),
				Type: domain.AccountAsset, NormalBalance: nb, Status: "active", CreatedAt: now,
			}
			if _, err := s.CreateAccount(ctx, legs[j]); err != nil {
				t.Fatalf("create account: %v", err)
			}
		}
		txs[i] = domain.Transaction{
			ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
			IdempotencyKey: fmt.Sprintf("chain-%d", i), Status: domain.TransactionPosted,
			EffectiveAt: now, PostedAt: &now, CreatedAt: now,
			Postings: []domain.Posting{
				{ID: uuid.New(), AccountID: legs[0].ID, Direction: domain.DirectionDebit, Amount: money.Amount{Asset: "USD", Units: 100}},
				{ID: uuid.New(), AccountID: legs[1].ID, Direction: domain.DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 100}},
			},
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, workers+2)
	for _, tx := range txs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.CreateTransaction(ctx, tx)
			errs <- err
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := s.PostTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC())
		errs <- err
	}()
	go func() {
		defer wg.Done()
		_, _, err := s.ReverseTransaction(ctx, f.tenantID, seed.ID, "", "chain test", "", nil, nil, domain.ReversalScope{}, time.Now().UTC())
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent movement: %v", err)
		}
	}

	// seed + 16 + the posted draft + the reversal entry.
	if links := assertGapFree(t, s, pool, f.tenantID, f.ledger.ID); len(links) != workers+3 {
		t.Fatalf("%d entries chained, want %d", len(links), workers+3)
	}

	// A link is immutable, even for the runtime role that wrote it.
	err = pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE transactions SET journal_number = journal_number + 100 WHERE id = $1`, seed.ID)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "journal chain") {
		t.Fatalf("renumbering an entry = %v, want the guard to refuse it", err)
	}
}

func TestJournalSequencesAreIndependentPerLedger(t *testing.T) {
	s, pool := newTestStore(t)
	a := newFixture(t, s)
	b := newLedgerFixture(t, s, a.tenantID, "second")
	ctx := context.Background()

	for i, f := range []fixture{a, b, a, b, a} {
		if _, _, err := s.CreateTransaction(ctx, postedTx(f, fmt.Sprintf("indep-%d", i), 1000)); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	if n := len(assertGapFree(t, s, pool, a.tenantID, a.ledger.ID)); n != 3 {
		t.Fatalf("ledger A has %d entries, want 3", n)
	}
	if n := len(assertGapFree(t, s, pool, b.tenantID, b.ledger.ID)); n != 2 {
		t.Fatalf("ledger B has %d entries, want 2", n)
	}

	heads, err := s.ChainHeads(ctx, a.tenantID)
	if err != nil || len(heads) != 2 {
		t.Fatalf("heads = %+v, %v; want one per ledger", heads, err)
	}
	for _, h := range heads {
		want := map[uuid.UUID]int64{a.ledger.ID: 3, b.ledger.ID: 2}[h.LedgerID]
		if h.JournalNumber != want || h.PostedAt == nil {
			t.Errorf("head of %s = %d (posted_at %v), want %d", h.LedgerID, h.JournalNumber, h.PostedAt, want)
		}
	}
}

// TestEntryCanonicalMatchesDocumentedFormat rebuilds the canonical form of an
// entry in Go, straight from docs/ledger-hash-chain.md, and checks it against
// the database's entry_canonical and the stored entry_hash: an outside
// verifier following the document gets the same bytes.
func TestEntryCanonicalMatchesDocumentedFormat(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	tx := postedTx(f, "canonical", 10000)
	tx.Reference = "ref|ñ"
	tx.Description = "two\nlines"
	tx.Metadata = map[string]string{"order": "A-1", "b|key": "x\ny", "año": "2026"}
	tx.EffectiveAt = time.Date(2026, 10, 19, 12, 34, 56, 789012000, time.UTC)
	if _, _, err := s.CreateTransaction(ctx, tx); err != nil {
		t.Fatalf("create: %v", err)
	}

	var postings, meta []string
	for _, p := range tx.Postings {
		postings = append(postings, fmt.Sprintf("posting=%s|%s|%s|%d\n", p.AccountID, p.Amount.Asset, p.Direction, p.Amount.Units))
	}
	for k, v := range tx.Metadata {
		meta = append(meta, fmt.Sprintf("meta=%x|%x\n", k, v))
	}
	sort.Strings(postings)
	sort.Strings(meta)
	want := "ledgercore.entry.v1\n" +
		"id=" + tx.ID.String() + "\n" +
		"ledger=" + f.ledger.ID.String() + "\n" +
		"journal_number=1\n" +
		"prev_hash=" + strings.Repeat("0", 64) + "\n" +
		"effective_at=2026-10-19T12:34:56.789012Z\n" +
		"reverses=\n" +
		"reference=" + hex.EncodeToString([]byte(tx.Reference)) + "\n" +
		"description=" + hex.EncodeToString([]byte(tx.Description)) + "\n" +
		strings.Join(postings, "") + strings.Join(meta, "")

	var got string
	var stored []byte
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
		return q.QueryRow(ctx, `
			SELECT entry_canonical(id, journal_number, prev_hash), entry_hash
			FROM transactions WHERE id = $1`, tx.ID).Scan(&got, &stored)
	}); err != nil {
		t.Fatalf("read canonical: %v", err)
	}
	if got != want {
		t.Fatalf("entry_canonical:\n%q\nwant:\n%q", got, want)
	}
	if sum := sha256.Sum256([]byte(want)); !bytes.Equal(stored, sum[:]) {
		t.Fatalf("entry_hash %x, want sha256 of the canonical form %x", stored, sum)
	}
}

// tamperer returns a function that runs one statement as the superuser in
// adminURL, behind the guards: replica role, so no ordinary trigger fires.
func tamperer(t *testing.T, ctx context.Context, adminURL string) func(sql string, args ...any) {
	t.Helper()
	admin, err := pgxutil.NewPool(ctx, adminURL, "ledger")
	if err != nil {
		t.Fatalf("admin pool: %v", err)
	}
	t.Cleanup(admin.Close)
	return func(sql string, args ...any) {
		t.Helper()
		if err := pgxutil.WithSystemTx(ctx, admin, func(tx pgx.Tx) error {
			// replica: no ordinary trigger fires, so neither the append-only
			// guards nor the chain trigger stand in the way.
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, sql, args...)
			return err
		}); err != nil {
			t.Fatalf("tamper %q: %v", sql, err)
		}
	}
}

// TestVerifyChainDetectsTampering edits history behind the guards, as only a
// superuser can, and checks that the verifier names the broken link — and that
// a suffix rewritten consistently is still caught by an earlier anchor.
func TestVerifyChainDetectsTampering(t *testing.T) {
	adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("LEDGERCORE_TEST_ADMIN_URL is not set; tampering needs a superuser to bypass the guards")
	}
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	ids := make([]uuid.UUID, 3)
	for i := range ids {
		tx, _, err := s.CreateTransaction(ctx, postedTx(f, fmt.Sprintf("tamper-%d", i), 1000))
		if err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
		ids[i] = tx.ID
	}
	anchor, _, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID)
	if err != nil || anchor.JournalNumber != 3 {
		t.Fatalf("anchor head = %+v, %v", anchor, err)
	}

	tamper := tamperer(t, ctx, adminURL)
	firstBreak := func() (int64, string) {
		t.Helper()
		_, breaks, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if len(breaks) == 0 {
			return 0, ""
		}
		return *breaks[0].JournalNumber, breaks[0].Problem
	}

	// 1. An amount edited in place breaks its own entry.
	tamper(`UPDATE postings SET amount = amount + 1 WHERE transaction_id = $1 AND direction = 'DEBIT'`, ids[1])
	if n, problem := firstBreak(); n != 2 || problem != "entry_hash" {
		t.Fatalf("after editing entry 2 the first break is %d/%q, want 2/entry_hash", n, problem)
	}

	// 2. Re-hashing that entry moves the break to the next link.
	rehash := `UPDATE transactions SET entry_hash = sha256(convert_to(entry_canonical(id, journal_number, prev_hash), 'UTF8')) WHERE id = $1`
	tamper(rehash, ids[1])
	if n, problem := firstBreak(); n != 3 || problem != "prev_hash" {
		t.Fatalf("after re-hashing entry 2 the first break is %d/%q, want 3/prev_hash", n, problem)
	}

	// 3. Rewriting the whole suffix makes the chain consistent again...
	tamper(`UPDATE transactions SET prev_hash = (SELECT entry_hash FROM transactions WHERE id = $1) WHERE id = $2`, ids[1], ids[2])
	tamper(rehash, ids[2])
	if n, problem := firstBreak(); n != 0 {
		t.Fatalf("after rewriting the suffix the verifier still breaks at %d/%q", n, problem)
	}
	// ...but not with the anchor taken before the edit.
	stored, err := s.ChainEntryHash(ctx, f.tenantID, f.ledger.ID, anchor.JournalNumber)
	if err != nil {
		t.Fatalf("entry hash at anchor: %v", err)
	}
	if bytes.Equal(stored, anchor.EntryHash) {
		t.Fatal("the rewritten chain still matches the anchor")
	}
}
