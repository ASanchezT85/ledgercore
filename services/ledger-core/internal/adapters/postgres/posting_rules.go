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

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// ---- posting rules (ADR-014) ---------------------------------------------------

const postingRuleColumns = `id, tenant_id, ledger_id, event_type, version, description, computed, lines, fx, rule_hash, created_at`

func scanPostingRule(row pgx.Row) (domain.PostingRule, error) {
	var r domain.PostingRule
	err := row.Scan(&r.ID, &r.TenantID, &r.LedgerID, &r.EventType, &r.Version, &r.Description, &r.Computed, &r.Lines, &r.FX, &r.RuleHash, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.PostingRule{}, fmt.Errorf("posting rule: %w", app.ErrNotFound)
	}
	return r, err
}

// CreatePostingRule publishes version n+1 of the rule for its ledger and
// event type. A per-(ledger, event type) advisory lock serialises publishers,
// so versions are gap-free; the unique constraint is the backstop.
func (s *Store) CreatePostingRule(ctx context.Context, r domain.PostingRule) (domain.PostingRule, error) {
	err := pgxutil.WithTenantTx(ctx, s.pool, r.TenantID, func(tx pgx.Tx) error {
		if err := lockLedger(ctx, tx, r.LedgerID, "KEY SHARE"); err != nil {
			return err
		}
		var fixed []uuid.UUID
		for _, l := range r.Lines {
			for _, id := range []*uuid.UUID{l.AccountID, l.NegativeAccountID} {
				if id != nil {
					fixed = append(fixed, *id)
				}
			}
		}
		if r.FX != nil && r.FX.AccountID != nil {
			fixed = append(fixed, *r.FX.AccountID)
		}
		if len(fixed) > 0 {
			accounts, err := lockPostingAccounts(ctx, tx, r.LedgerID, linesAsPostings(fixed))
			if err != nil {
				return err
			}
			for _, a := range accounts {
				if err := a.CheckPostable(); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ledgercore.rule:' || $1::text || ':' || $2, 0))`,
			r.LedgerID, r.EventType); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version), 0) + 1 FROM posting_rules WHERE ledger_id = $1 AND event_type = $2`,
			r.LedgerID, r.EventType).Scan(&r.Version); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO posting_rules (id, tenant_id, ledger_id, event_type, version, description, computed, lines, fx, rule_hash, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			r.ID, r.TenantID, r.LedgerID, r.EventType, r.Version, r.Description, computedOrEmpty(r.Computed), r.Lines, r.FX,
			r.RuleHash, r.CreatedAt)
		return err
	})
	return r, mapErr(err)
}

// computedOrEmpty stores a rule without computed amounts as [].
func computedOrEmpty(c []domain.RuleAmount) []domain.RuleAmount {
	if c == nil {
		return []domain.RuleAmount{}
	}
	return c
}

// linesAsPostings lets lockPostingAccounts check a rule's fixed accounts.
func linesAsPostings(ids []uuid.UUID) []domain.Posting {
	out := make([]domain.Posting, len(ids))
	for i, id := range ids {
		out[i].AccountID = id
	}
	return out
}

// GetPostingRule fetches one rule version.
func (s *Store) GetPostingRule(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingRule, error) {
	var out domain.PostingRule
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = scanPostingRule(tx.QueryRow(ctx, `SELECT `+postingRuleColumns+` FROM posting_rules WHERE id = $1`, id))
		return err
	})
	return out, err
}

// ListPostingRules pages through a ledger's rules, newest first.
func (s *Store) ListPostingRules(ctx context.Context, tenantID, ledgerID uuid.UUID, eventType string, page app.Page) ([]domain.PostingRule, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var out []domain.PostingRule
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+postingRuleColumns+`
			FROM posting_rules
			WHERE ledger_id = $1
			  AND ($2 = '' OR event_type = $2)
			  AND ($3::timestamptz IS NULL OR (created_at, id) < ($3, $4::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $5`, ledgerID, eventType, cAt, cID, normalizeLimit(page.Limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanPostingRule(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// ---- posting events (ADR-014) --------------------------------------------------

// eventFingerprint is the SHA-256 of the semantic event request (R-008). The
// rule version is hashed as requested (0 = latest), so a retry still replays
// after a newer version was published. hold_id and movement are omitted when
// unset, so the fingerprints of events without them are unchanged.
func eventFingerprint(ev domain.PostingEvent, requestedVersion int, t domain.Transaction) []byte {
	var effectiveAt *string
	if t.EffectiveAtProvided {
		s := t.EffectiveAt.UTC().Format(time.RFC3339Nano)
		effectiveAt = &s
	}
	body, _ := json.Marshal(struct {
		LedgerID    string             `json:"ledger_id"`
		EventType   string             `json:"event_type"`
		RuleVersion int                `json:"rule_version"`
		Reference   string             `json:"reference"`
		Description string             `json:"description"`
		EffectiveAt *string            `json:"effective_at"`
		Metadata    map[string]string  `json:"metadata"`
		Params      domain.EventParams `json:"params"`
		HoldID      *uuid.UUID         `json:"hold_id,omitempty"`
		// Same rule for the movement the event is booked under (ADR-019).
		Movement *domain.MovementRef `json:"movement,omitempty"`
	}{ev.LedgerID.String(), ev.EventType, requestedVersion, t.Reference, t.Description, effectiveAt, meta(t.Metadata), ev.Params, t.HoldID, t.Movement})
	sum := sha256.Sum256(body)
	return sum[:]
}

const postingEventColumns = `id, tenant_id, ledger_id, event_type, idempotency_key, request_hash, rule_id,
	(SELECT version FROM posting_rules r WHERE r.id = e.rule_id), params, transaction_id, posting_group_id, created_at`

func loadPostingEventTx(ctx context.Context, tx pgx.Tx, cond string, arg any) (domain.PostingEvent, []byte, domain.Transaction, bool, error) {
	var ev domain.PostingEvent
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT `+postingEventColumns+` FROM posting_events e WHERE `+cond, arg).Scan(
		&ev.ID, &ev.TenantID, &ev.LedgerID, &ev.EventType, &ev.IdempotencyKey, &hash, &ev.RuleID,
		&ev.RuleVersion, &ev.Params, &ev.TransactionID, &ev.PostingGroupID, &ev.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ev, nil, domain.Transaction{}, false, nil
	}
	if err != nil {
		return ev, nil, domain.Transaction{}, false, err
	}
	t, err := loadTransactionTx(ctx, tx, ev.TransactionID, false)
	return ev, hash, t, err == nil, err
}

// BookPostingEvent applies the rule and writes transaction and event in one
// database transaction. The transaction goes through createTransactionTx,
// the path of every posted entry, under the event's idempotency key.
func (s *Store) BookPostingEvent(ctx context.Context, ev domain.PostingEvent, requestedVersion int, tmpl domain.Transaction) (domain.PostingEvent, domain.Transaction, bool, error) {
	fingerprint := eventFingerprint(ev, requestedVersion, tmpl)
	var outEv domain.PostingEvent
	var outTx domain.Transaction
	replayed := false
	replay := func(tx pgx.Tx) (bool, error) {
		stored, hash, t, ok, err := loadPostingEventTx(ctx, tx, `idempotency_key = $1`, ev.IdempotencyKey)
		if err != nil || !ok {
			return false, err
		}
		if !bytes.Equal(hash, fingerprint) {
			return false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
		}
		outEv, outTx = stored, t
		return true, nil
	}
	err := pgxutil.WithTenantTx(ctx, s.pool, ev.TenantID, func(tx pgx.Tx) error {
		ok, err := replay(tx)
		if err != nil || ok {
			replayed = ok
			return err
		}
		// Under a movement, "latest" is the latest version that existed when the
		// movement opened (ADR-019 §6): a rule published meanwhile does not change
		// how an open movement completes. A version named in the event wins.
		var pinnedAt *time.Time
		if tmpl.Movement != nil && requestedVersion == 0 {
			m, err := lockMovementTx(ctx, tx, tmpl.Movement.ID, ev.LedgerID)
			if err != nil {
				return err
			}
			pinnedAt = &m.OpenedAt
		}
		q := `SELECT ` + postingRuleColumns + ` FROM posting_rules WHERE ledger_id = $1 AND event_type = $2 AND ($3 = 0 OR version = $3)
			AND ($4::timestamptz IS NULL OR created_at <= $4)
			ORDER BY version DESC LIMIT 1`
		rule, err := scanPostingRule(tx.QueryRow(ctx, q, ev.LedgerID, ev.EventType, requestedVersion, pinnedAt))
		if errors.Is(err, app.ErrNotFound) {
			if pinnedAt != nil {
				return fmt.Errorf("posting rule %s of ledger %s had no version when movement %s opened: %w", ev.EventType, ev.LedgerID, tmpl.Movement.ID, app.ErrNotFound)
			}
			return fmt.Errorf("posting rule %s v%d of ledger %s: %w", ev.EventType, requestedVersion, ev.LedgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		var quote *domain.FXQuote
		if rule.FX != nil && ev.Params.FXQuoteID != nil {
			q, err := scanFXQuote(tx.QueryRow(ctx, `SELECT `+fxQuoteColumns+` FROM fx_quotes WHERE id = $1`, *ev.Params.FXQuoteID))
			if err != nil {
				return err
			}
			quote = &q
		}
		postings, err := rule.ApplyQuote(ev.Params, quote)
		if err != nil {
			return err
		}
		for i := range postings {
			if postings[i].ID, err = uuid.NewV7(); err != nil {
				return err
			}
		}
		if err := domain.ValidateBalanced(postings); err != nil {
			return err
		}
		t := tmpl
		t.Postings, t.PostingRuleID = postings, &rule.ID
		if rule.FX != nil {
			g, err := ruleGroup(rule, ev.Params, t, *quote)
			if err != nil {
				return err
			}
			if err := createGroupTx(ctx, tx, g, groupFingerprint(g)); err != nil {
				return err
			}
			t, ev.PostingGroupID = g.Transactions[0], &g.ID
		} else {
			_, dup, err := createTransactionTx(ctx, tx, t, transactionFingerprint(t), txOpts{})
			if err != nil {
				return err
			}
			if dup {
				return fmt.Errorf("%w: idempotency key %q is already used by another transaction", app.ErrIdempotencyConflict, t.IdempotencyKey)
			}
		}
		ev.RuleID, ev.RuleVersion, ev.TransactionID = rule.ID, rule.Version, t.ID
		if _, err := tx.Exec(ctx, `
			INSERT INTO posting_events (id, tenant_id, ledger_id, event_type, idempotency_key, request_hash, rule_id,
				params, transaction_id, posting_group_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			ev.ID, ev.TenantID, ev.LedgerID, ev.EventType, ev.IdempotencyKey, fingerprint, ev.RuleID,
			ev.Params, ev.TransactionID, ev.PostingGroupID, ev.CreatedAt); err != nil {
			return err
		}
		outEv, outTx = ev, t
		return nil
	})
	if err != nil && isUniqueViolation(err) {
		// A concurrent request with the same key won: serve its event.
		lerr := pgxutil.WithTenantTx(ctx, s.pool, ev.TenantID, func(tx pgx.Tx) error {
			var innerErr error
			replayed, innerErr = replay(tx)
			return innerErr
		})
		if lerr != nil {
			return domain.PostingEvent{}, domain.Transaction{}, false, lerr
		}
		if replayed {
			return outEv, outTx, true, nil
		}
	}
	if err != nil {
		return domain.PostingEvent{}, domain.Transaction{}, false, mapErr(err)
	}
	return outEv, outTx, replayed, nil
}

// ruleGroup turns a converting rule's transaction t (ADR-028) into a posting
// group citing quote q: one posted member per asset, in the order each asset
// first appears, under the derived keys <key>/1, <key>/2, … like any group;
// the first member keeps t's id. Every member carries the rule.
func ruleGroup(rule domain.PostingRule, p domain.EventParams, t domain.Transaction, q domain.FXQuote) (domain.PostingGroup, error) {
	if t.HoldID != nil {
		return domain.PostingGroup{}, fmt.Errorf("%w: a converting rule books a posting group, which cannot settle a hold", domain.ErrInvalidEvent)
	}
	if len(t.IdempotencyKey) > 240 {
		return domain.PostingGroup{}, fmt.Errorf("%w: a converting rule's idempotency_key is at most 240 characters", app.ErrValidation)
	}
	account, err := rule.ConversionAccount(p)
	if err != nil {
		return domain.PostingGroup{}, err
	}
	gid, err := uuid.NewV7()
	if err != nil {
		return domain.PostingGroup{}, err
	}
	g := domain.PostingGroup{
		ID: gid, TenantID: t.TenantID, LedgerID: t.LedgerID, IdempotencyKey: t.IdempotencyKey,
		Reference: t.Reference, Description: t.Description, FX: &domain.GroupFX{QuoteID: q.ID, AccountID: account},
		Movement: t.Movement, EffectiveAtProvided: t.EffectiveAtProvided, CreatedAt: t.CreatedAt,
	}
	for i, ps := range domain.SplitByAsset(t.Postings) {
		m := t
		if i > 0 {
			if m.ID, err = uuid.NewV7(); err != nil {
				return domain.PostingGroup{}, err
			}
		}
		m.IdempotencyKey = fmt.Sprintf("%s/%d", t.IdempotencyKey, i+1)
		m.Postings, m.PostingGroupID = ps, &gid
		g.Transactions = append(g.Transactions, m)
	}
	return g, domain.ValidateGroupMembers(g.Transactions)
}

// GetPostingEvent fetches one event with its transaction.
func (s *Store) GetPostingEvent(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingEvent, domain.Transaction, error) {
	var ev domain.PostingEvent
	var t domain.Transaction
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var ok bool
		var err error
		ev, _, t, ok, err = loadPostingEventTx(ctx, tx, `id = $1`, id)
		if err == nil && !ok {
			err = fmt.Errorf("posting event %s: %w", id, app.ErrNotFound)
		}
		return err
	})
	return ev, t, err
}
