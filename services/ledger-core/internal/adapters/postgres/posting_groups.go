// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// ---- fx quotes (ADR-013) ---------------------------------------------------------

// rate::text returns the scale the client sent: the column is unconstrained.
const fxQuoteColumns = `id, tenant_id, base_asset, quote_asset, rate::text, source, quoted_at, expires_at, created_at`

func scanFXQuote(row pgx.Row) (domain.FXQuote, error) {
	var q domain.FXQuote
	err := row.Scan(&q.ID, &q.TenantID, &q.BaseAsset, &q.QuoteAsset, &q.Rate, &q.Source, &q.QuotedAt, &q.ExpiresAt, &q.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.FXQuote{}, fmt.Errorf("fx quote: %w", app.ErrNotFound)
	}
	return q, err
}

// CreateFXQuote stores an immutable quote.
func (s *Store) CreateFXQuote(ctx context.Context, q domain.FXQuote) (domain.FXQuote, error) {
	err := pgxutil.WithTenantTx(ctx, s.pool, q.TenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO fx_quotes (id, tenant_id, base_asset, quote_asset, rate, source, quoted_at, expires_at, created_at)
			VALUES ($1, $2, $3, $4, $5::numeric, $6, $7, $8, $9)`,
			q.ID, q.TenantID, q.BaseAsset, q.QuoteAsset, q.Rate, q.Source, q.QuotedAt, q.ExpiresAt, q.CreatedAt)
		return err
	})
	return q, mapErr(err)
}

// GetFXQuote fetches one quote.
func (s *Store) GetFXQuote(ctx context.Context, tenantID, id uuid.UUID) (domain.FXQuote, error) {
	var out domain.FXQuote
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = scanFXQuote(tx.QueryRow(ctx, `SELECT `+fxQuoteColumns+` FROM fx_quotes WHERE id = $1`, id))
		return err
	})
	return out, err
}

// ---- posting groups (ADR-013) -----------------------------------------------------

// groupFingerprint is the SHA-256 of the semantic group request (R-008): the
// header, the fx link and every member in order (members get derived keys by
// position, so order is meaningful), each with its postings sorted.
func groupFingerprint(g domain.PostingGroup) []byte {
	type member struct {
		Reference   string             `json:"reference"`
		Description string             `json:"description"`
		Metadata    map[string]string  `json:"metadata"`
		Postings    []canonicalPosting `json:"postings"`
	}
	var effectiveAt *string
	members := make([]member, len(g.Transactions))
	for i, t := range g.Transactions {
		members[i] = member{t.Reference, t.Description, meta(t.Metadata), canonicalPostings(t.Postings)}
		if g.EffectiveAtProvided {
			s := t.EffectiveAt.UTC().Format(time.RFC3339Nano)
			effectiveAt = &s
		}
	}
	canon := struct {
		LedgerID     string          `json:"ledger_id"`
		Reference    string          `json:"reference"`
		Description  string          `json:"description"`
		EffectiveAt  *string         `json:"effective_at"`
		FX           *domain.GroupFX `json:"fx"`
		Transactions []member        `json:"transactions"`
		// Absent when the group names no movement, so older fingerprints still match.
		Movement *domain.MovementRef `json:"movement,omitempty"`
	}{g.LedgerID.String(), g.Reference, g.Description, effectiveAt, g.FX, members, g.Movement}
	body, _ := json.Marshal(canon)
	sum := sha256.Sum256(body)
	return sum[:]
}

// loadGroupTx reads a group by id or idempotency key (cond is the WHERE
// clause on one parameter) with its members in journal order. ok is false
// when no group matches.
func loadGroupTx(ctx context.Context, tx pgx.Tx, cond string, arg any) (g domain.PostingGroup, hash []byte, ok bool, err error) {
	var quoteID, accountID *uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT id, tenant_id, ledger_id, idempotency_key, request_hash, reference, description,
			fx_quote_id, fx_account_id, created_at
		FROM posting_groups WHERE `+cond, arg).Scan(
		&g.ID, &g.TenantID, &g.LedgerID, &g.IdempotencyKey, &hash, &g.Reference, &g.Description,
		&quoteID, &accountID, &g.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, nil, false, nil
	}
	if err != nil {
		return g, nil, false, err
	}
	if quoteID != nil {
		g.FX = &domain.GroupFX{QuoteID: *quoteID, AccountID: *accountID}
	}
	rows, err := tx.Query(ctx, `SELECT `+transactionColumns+`
		FROM transactions WHERE posting_group_id = $1 ORDER BY journal_number`, g.ID)
	if err != nil {
		return g, nil, false, err
	}
	ids := []uuid.UUID{}
	for rows.Next() {
		t, err := scanTransaction(rows)
		if err != nil {
			rows.Close()
			return g, nil, false, err
		}
		g.Transactions = append(g.Transactions, t)
		ids = append(ids, t.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return g, nil, false, err
	}
	postings, err := loadPostings(ctx, tx, ids)
	if err != nil {
		return g, nil, false, err
	}
	for i := range g.Transactions {
		g.Transactions[i].Postings = postings[g.Transactions[i].ID]
	}
	// Every member carries the same movement and stage: the group's.
	if len(g.Transactions) > 0 {
		g.Movement = g.Transactions[0].Movement
	}
	return g, hash, true, nil
}

// CreatePostingGroup writes the group and every member in one database
// transaction. With fx set, the conversion legs are judged against the quote
// before anything is written. Each member goes through createTransactionTx,
// the path of every posted entry; a member whose derived key is already taken
// is an idempotency conflict, never a silent replay inside a new group.
func (s *Store) CreatePostingGroup(ctx context.Context, g domain.PostingGroup) (domain.PostingGroup, bool, error) {
	fingerprint := groupFingerprint(g)
	replay := func(tx pgx.Tx) (domain.PostingGroup, bool, error) {
		stored, hash, ok, err := loadGroupTx(ctx, tx, `idempotency_key = $1`, g.IdempotencyKey)
		if err != nil || !ok {
			return domain.PostingGroup{}, false, err
		}
		if !bytes.Equal(hash, fingerprint) {
			return domain.PostingGroup{}, false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
		}
		return stored, true, nil
	}
	var out domain.PostingGroup
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, g.TenantID, func(tx pgx.Tx) error {
		stored, ok, err := replay(tx)
		if err != nil || ok {
			out, replayed = stored, ok
			return err
		}
		if err := createGroupTx(ctx, tx, g, fingerprint); err != nil {
			return err
		}
		out = g
		return nil
	})
	if err != nil && isUniqueViolation(err) {
		// A concurrent request with the same key won: serve its group.
		lerr := pgxutil.WithTenantTx(ctx, s.pool, g.TenantID, func(tx pgx.Tx) error {
			var innerErr error
			out, replayed, innerErr = replay(tx)
			return innerErr
		})
		if lerr != nil {
			return domain.PostingGroup{}, false, lerr
		}
		if replayed {
			return out, true, nil
		}
	}
	if err != nil {
		return domain.PostingGroup{}, false, mapErr(err)
	}
	return out, replayed, nil
}

// createGroupTx writes a new group and its members inside tx: the quote check,
// the movement, the locks, the group row, then each member through
// createTransactionTx. Posting groups and converting rules (ADR-028) share it.
func createGroupTx(ctx context.Context, tx pgx.Tx, g domain.PostingGroup, fingerprint []byte) error {
	var quoteID, accountID *uuid.UUID
	if g.FX != nil {
		q, err := scanFXQuote(tx.QueryRow(ctx, `SELECT `+fxQuoteColumns+` FROM fx_quotes WHERE id = $1`, g.FX.QuoteID))
		if err != nil {
			return err
		}
		if err := domain.CheckConversion(q, g.FX.AccountID, g.Transactions, g.CreatedAt); err != nil {
			return err
		}
		quoteID, accountID = &g.FX.QuoteID, &g.FX.AccountID
	}
	// The movement, when named, comes first (see createTransactionTx), before
	// the rows the members will lock.
	if g.Movement != nil {
		if _, err := enterMovementTx(ctx, tx, g.Movement, g.LedgerID, g.CreatedAt); err != nil {
			return err
		}
	}
	if err := lockGroupRows(ctx, tx, g); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
			INSERT INTO posting_groups (id, tenant_id, ledger_id, idempotency_key, request_hash, reference, description,
				fx_quote_id, fx_account_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		g.ID, g.TenantID, g.LedgerID, g.IdempotencyKey, fingerprint, g.Reference, g.Description,
		quoteID, accountID, g.CreatedAt); err != nil {
		return err
	}
	for _, t := range g.Transactions {
		_, dup, err := createTransactionTx(ctx, tx, t, transactionFingerprint(t), txOpts{deferTransitCheck: true})
		if err != nil {
			return err
		}
		if dup {
			return fmt.Errorf("%w: idempotency key %q is already used by another transaction", app.ErrIdempotencyConflict, t.IdempotencyKey)
		}
	}
	// The members commit at the same instant, so the movement's transit is
	// judged once, after all of them (and a correction or close, once too).
	if g.Movement != nil && len(g.Transactions) > 0 {
		last := g.Transactions[len(g.Transactions)-1].ID
		if err := finishMovementTx(ctx, tx, g.Movement, last, g.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}

// lockGroupRows takes the locks of every member up front (lockMovementRows).
// Without this, two groups touching the same rows in a different member
// order could deadlock.
func lockGroupRows(ctx context.Context, tx pgx.Tx, g domain.PostingGroup) error {
	var all []domain.Posting
	for _, t := range g.Transactions {
		all = append(all, t.Postings...)
	}
	return lockMovementRows(ctx, tx, g.TenantID, map[uuid.UUID][]domain.Posting{g.LedgerID: all})
}

// lockMovementRows takes, for several transactions written together, the
// locks each would take on its own, in the posting path's order: ledgers FOR
// KEY SHARE (by id), accounts FOR SHARE (by id, per ledger), then balance rows
// FOR UPDATE in BalanceDeltas order over all postings (a missing row is
// created empty first, so it can be locked). Each transaction then re-locks
// rows it already holds.
func lockMovementRows(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, byLedger map[uuid.UUID][]domain.Posting) error {
	ledgers := make([]uuid.UUID, 0, len(byLedger))
	for id := range byLedger {
		ledgers = append(ledgers, id)
	}
	sort.Slice(ledgers, func(i, j int) bool { return ledgers[i].String() < ledgers[j].String() })
	var all []domain.Posting
	for _, id := range ledgers {
		if err := lockLedger(ctx, tx, id, "KEY SHARE"); err != nil {
			return err
		}
	}
	for _, id := range ledgers {
		if _, err := lockPostingAccounts(ctx, tx, id, byLedger[id]); err != nil {
			return err
		}
		all = append(all, byLedger[id]...)
	}
	batch := &pgx.Batch{}
	for _, d := range domain.BalanceDeltas(all) {
		batch.Queue(`INSERT INTO account_balances (account_id, tenant_id, asset) VALUES ($1, $2, $3)
			ON CONFLICT (account_id, asset) DO NOTHING`, d.AccountID, tenantID, d.Asset)
		batch.Queue(`SELECT 1 FROM account_balances WHERE account_id = $1 AND asset = $2 FOR UPDATE`, d.AccountID, d.Asset)
	}
	return tx.SendBatch(ctx, batch).Close()
}

// GetPostingGroup fetches one group with its members.
func (s *Store) GetPostingGroup(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroup, error) {
	var out domain.PostingGroup
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		g, _, ok, err := loadGroupTx(ctx, tx, `id = $1`, id)
		if err == nil && !ok {
			err = fmt.Errorf("posting group %s: %w", id, app.ErrNotFound)
		}
		out = g
		return err
	})
	return out, err
}
