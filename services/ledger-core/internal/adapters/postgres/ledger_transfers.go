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
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// transferFingerprint is the SHA-256 of the semantic transfer request (R-008).
func transferFingerprint(t domain.LedgerTransfer) []byte {
	type side struct {
		LedgerID     string             `json:"ledger_id"`
		DueAccountID string             `json:"due_account_id"`
		Reference    string             `json:"reference"`
		Description  string             `json:"description"`
		Metadata     map[string]string  `json:"metadata"`
		Postings     []canonicalPosting `json:"postings"`
	}
	mk := func(s domain.TransferSide) side {
		return side{s.LedgerID.String(), s.DueAccountID.String(), s.Transaction.Reference, s.Transaction.Description,
			meta(s.Transaction.Metadata), canonicalPostings(s.Transaction.Postings)}
	}
	var effectiveAt *string
	if t.EffectiveAtProvided {
		v := t.Source.Transaction.EffectiveAt.UTC().Format(time.RFC3339Nano)
		effectiveAt = &v
	}
	body, _ := json.Marshal(struct {
		Reference   string  `json:"reference"`
		Description string  `json:"description"`
		EffectiveAt *string `json:"effective_at"`
		Source      side    `json:"source"`
		Target      side    `json:"target"`
		// omitempty keeps the fingerprint of a transfer without fx what it was
		// before fx existed, so replays of older transfers still match.
		FX *domain.GroupFX `json:"fx,omitempty"`
	}{t.Reference, t.Description, effectiveAt, mk(t.Source), mk(t.Target), t.FX})
	sum := sha256.Sum256(body)
	return sum[:]
}

// loadTransferTx reads a transfer by id or idempotency key (cond is the
// WHERE clause on one parameter) with both sides. ok is false when none
// matches.
func loadTransferTx(ctx context.Context, tx pgx.Tx, cond string, arg any) (t domain.LedgerTransfer, hash []byte, ok bool, err error) {
	var quoteID, accountID *uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT id, tenant_id, idempotency_key, request_hash, reference, description,
			source_ledger_id, source_due_account_id, target_ledger_id, target_due_account_id,
			fx_quote_id, fx_account_id, created_at
		FROM ledger_transfers WHERE `+cond, arg).Scan(
		&t.ID, &t.TenantID, &t.IdempotencyKey, &hash, &t.Reference, &t.Description,
		&t.Source.LedgerID, &t.Source.DueAccountID, &t.Target.LedgerID, &t.Target.DueAccountID,
		&quoteID, &accountID, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, nil, false, nil
	}
	if err != nil {
		return t, nil, false, err
	}
	if quoteID != nil {
		t.FX = &domain.GroupFX{QuoteID: *quoteID, AccountID: *accountID}
	}
	var sourceID, targetID uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT (SELECT id FROM transactions WHERE transfer_id = $1 AND ledger_id = $2),
		       (SELECT id FROM transactions WHERE transfer_id = $1 AND ledger_id = $3)`,
		t.ID, t.Source.LedgerID, t.Target.LedgerID).Scan(&sourceID, &targetID); err != nil {
		return t, nil, false, err
	}
	if t.Source.Transaction, err = loadTransactionTx(ctx, tx, sourceID, false); err != nil {
		return t, nil, false, err
	}
	if t.Target.Transaction, err = loadTransactionTx(ctx, tx, targetID, false); err != nil {
		return t, nil, false, err
	}
	return t, hash, true, nil
}

// CreateLedgerTransfer writes the header and both sides in one database
// transaction. Each side goes through createTransactionTx, the path of every
// posted entry, in its own ledger; the deferred check_ledger_transfer judges
// the pair again at COMMIT.
func (s *Store) CreateLedgerTransfer(ctx context.Context, t domain.LedgerTransfer) (domain.LedgerTransfer, bool, error) {
	fingerprint := transferFingerprint(t)
	var out domain.LedgerTransfer
	replay := func(tx pgx.Tx) (bool, error) {
		stored, hash, ok, err := loadTransferTx(ctx, tx, `idempotency_key = $1`, t.IdempotencyKey)
		if err != nil || !ok {
			return false, err
		}
		if !bytes.Equal(hash, fingerprint) {
			return false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
		}
		out = stored
		return true, nil
	}
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, t.TenantID, func(tx pgx.Tx) error {
		ok, err := replay(tx)
		if err != nil || ok {
			replayed = ok
			return err
		}
		if err := lockMovementRows(ctx, tx, t.TenantID, map[uuid.UUID][]domain.Posting{
			t.Source.LedgerID: t.Source.Transaction.Postings,
			t.Target.LedgerID: t.Target.Transaction.Postings,
		}); err != nil {
			return err
		}
		// The ledgers are locked, so require_fx_quote is read as the writes it
		// races with will see it (ADR-018).
		sides := []domain.Transaction{t.Source.Transaction, t.Target.Transaction}
		var quoteID, accountID *uuid.UUID
		if t.FX != nil {
			q, err := scanFXQuote(tx.QueryRow(ctx, `SELECT `+fxQuoteColumns+` FROM fx_quotes WHERE id = $1`, t.FX.QuoteID))
			if err != nil {
				return err
			}
			if err := domain.CheckConversion(q, t.FX.AccountID, sides, t.CreatedAt); err != nil {
				return err
			}
			quoteID, accountID = &t.FX.QuoteID, &t.FX.AccountID
		} else if domain.MovesSeveralAssets(sides...) {
			for _, id := range []uuid.UUID{t.Source.LedgerID, t.Target.LedgerID} {
				require, err := requiresFXQuote(ctx, tx, id)
				if err != nil {
					return err
				}
				if require {
					return fmt.Errorf("%w: ledger %s requires fx on a transfer in more than one asset", domain.ErrFXQuoteRequired, id)
				}
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_transfers (id, tenant_id, idempotency_key, request_hash, reference, description,
				source_ledger_id, source_due_account_id, target_ledger_id, target_due_account_id,
				fx_quote_id, fx_account_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			t.ID, t.TenantID, t.IdempotencyKey, fingerprint, t.Reference, t.Description,
			t.Source.LedgerID, t.Source.DueAccountID, t.Target.LedgerID, t.Target.DueAccountID,
			quoteID, accountID, t.CreatedAt); err != nil {
			return err
		}
		for _, side := range sides {
			_, dup, err := createTransactionTx(ctx, tx, side, transactionFingerprint(side), txOpts{})
			if err != nil {
				return err
			}
			if dup {
				return fmt.Errorf("%w: idempotency key %q is already used by another transaction", app.ErrIdempotencyConflict, side.IdempotencyKey)
			}
		}
		out = t
		return nil
	})
	if err != nil && isUniqueViolation(err) {
		// A concurrent request with the same key won: serve its transfer.
		lerr := pgxutil.WithTenantTx(ctx, s.pool, t.TenantID, func(tx pgx.Tx) error {
			var innerErr error
			replayed, innerErr = replay(tx)
			return innerErr
		})
		if lerr != nil {
			return domain.LedgerTransfer{}, false, lerr
		}
		if replayed {
			return out, true, nil
		}
	}
	if err != nil {
		return domain.LedgerTransfer{}, false, mapErr(err)
	}
	return out, replayed, nil
}

// GetLedgerTransfer fetches one transfer with both sides.
func (s *Store) GetLedgerTransfer(ctx context.Context, tenantID, id uuid.UUID) (domain.LedgerTransfer, error) {
	var out domain.LedgerTransfer
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		t, _, ok, err := loadTransferTx(ctx, tx, `id = $1`, id)
		if err == nil && !ok {
			err = fmt.Errorf("ledger transfer %s: %w", id, app.ErrNotFound)
		}
		out = t
		return err
	})
	return out, err
}

// ReverseLedgerTransfer reverses both sides of a transfer in one database
// transaction (6.22), source first, each through reverseTx like a single
// reversal: the reverses links, the 6.12 scope and the frozen-override and
// period rules are the same. The sides' reversal keys are "<key>/source" and
// "<key>/target", so a retry replays them. The deferred check_ledger_transfer
// judges the elimination of the result at COMMIT.
func (s *Store) ReverseLedgerTransfer(ctx context.Context, tenantID, id uuid.UUID, idempotencyKey, reason, frozenOverride string, metadata map[string]string, amount *money.Amount, now time.Time) (domain.LedgerTransferReversal, bool, error) {
	if idempotencyKey == "" {
		if amount != nil {
			return domain.LedgerTransferReversal{}, false, fmt.Errorf("%w: a partial reversal needs an idempotency_key", app.ErrValidation)
		}
		idempotencyKey = domain.ReversalReferencePrefix + id.String()
	}
	var out domain.LedgerTransferReversal
	var replayed bool
	run := func() error {
		return pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
			t, _, ok, err := loadTransferTx(ctx, tx, `id = $1`, id)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("transfer %s: %w", id, app.ErrNotFound)
			}
			srcScope, dstScope, err := domain.PairReversalScopes(t.Source.Transaction, t.Target.Transaction, amount)
			if err != nil {
				return fmt.Errorf("%w: %v", app.ErrValidation, err)
			}
			out = domain.LedgerTransferReversal{TransferID: id}
			var srcReplay, dstReplay bool
			if err := reverseTx(ctx, tx, t.Source.Transaction.ID, idempotencyKey+"/source", reason, frozenOverride, metadata, nil, srcScope, now, &out.Source, &srcReplay); err != nil {
				return err
			}
			if err := reverseTx(ctx, tx, t.Target.Transaction.ID, idempotencyKey+"/target", reason, frozenOverride, metadata, nil, dstScope, now, &out.Target, &dstReplay); err != nil {
				return err
			}
			replayed = srcReplay && dstReplay
			return nil
		})
	}
	err := run()
	if err != nil && isUniqueViolation(err) {
		// A concurrent request with the same key won the race: its sides are
		// stored now, so this attempt replays them (or conflicts).
		err = run()
	}
	if err != nil {
		return domain.LedgerTransferReversal{}, false, mapErr(err)
	}
	return out, replayed, nil
}

// IntercompanyTenants lists the tenants that have ledger transfers, across
// tenants, through the maint-owned intercompany_tenants() (ledger_transfers is
// FORCE RLS). It returns ids only.
func (s *Store) IntercompanyTenants(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx, `SELECT tenant_id FROM intercompany_tenants()`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// CheckIntercompany finds, in the tenant, the transfers whose due accounts do
// not eliminate for an asset (reversals included) and writes one
// ledger.intercompany.checked event with them, also when there are none, so
// reconciliation can close the exceptions of breaks that are gone.
// ponytail: scans every transfer of the tenant each pass; add a high-water
// mark or a state table when a tenant has millions of transfers.
func (s *Store) CheckIntercompany(ctx context.Context, tenantID uuid.UUID, now time.Time) ([]domain.IntercompanyBreak, error) {
	var breaks []domain.IntercompanyBreak
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT t.id, t.source_ledger_id, t.target_ledger_id, n.asset, n.net::bigint
			FROM ledger_transfers t
			CROSS JOIN LATERAL transfer_elimination_nets(t.id) n
			WHERE n.net <> 0
			ORDER BY t.created_at, t.id, n.asset`)
		if err != nil {
			return err
		}
		breaks, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.IntercompanyBreak, error) {
			var b domain.IntercompanyBreak
			return b, row.Scan(&b.TransferID, &b.SourceLedgerID, &b.TargetLedgerID, &b.Asset, &b.Net)
		})
		if err != nil {
			return err
		}
		return insertOutbox(ctx, tx, events.TopicIntercompanyChecked, tenantID, app.NewIntercompanyCheckedEvent(breaks, now))
	})
	return breaks, mapErr(err)
}
