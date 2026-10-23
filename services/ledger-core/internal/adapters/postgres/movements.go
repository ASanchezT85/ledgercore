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
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

const movementColumns = `id, tenant_id, ledger_id, idempotency_key, type, reference, status, fx_quote_id,
	opened_at, last_stage_at, closed_at, metadata, transit_residual, stale_at, parent_movement_id`

// residualRow is one asset of movements.transit_residual, stored as
// [{"asset": "USD", "amount": "400"}], the wire shape of event money.
type residualRow struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

func residualJSON(amounts []money.Amount) []byte {
	if len(amounts) == 0 {
		return nil
	}
	rows := make([]residualRow, len(amounts))
	for i, a := range amounts {
		rows[i] = residualRow{a.Asset, strconv.FormatInt(a.Units, 10)}
	}
	body, _ := json.Marshal(rows)
	return body
}

func eventMoneys(amounts []money.Amount) []app.EventMoney {
	out := make([]app.EventMoney, len(amounts))
	for i, a := range amounts {
		out[i] = app.NewEventMoney(a)
	}
	return out
}

// scanMovement scans movementColumns; extra destinations, when given, take the
// columns selected before them.
func scanMovement(row pgx.Row, extra ...any) (domain.Movement, error) {
	var m domain.Movement
	var status string
	var residual []byte
	err := row.Scan(append(extra, &m.ID, &m.TenantID, &m.LedgerID, &m.IdempotencyKey, &m.Type, &m.Reference, &status, &m.FXQuoteID,
		&m.OpenedAt, &m.LastStageAt, &m.ClosedAt, &m.Metadata, &residual, &m.StaleAt, &m.ParentMovementID)...)
	if err == nil && len(residual) > 0 {
		var rows []residualRow
		if err = json.Unmarshal(residual, &rows); err != nil {
			return m, fmt.Errorf("movement %s: transit_residual: %w", m.ID, err)
		}
		for _, r := range rows {
			units, perr := strconv.ParseInt(r.Amount, 10, 64)
			if perr != nil {
				return m, fmt.Errorf("movement %s: transit_residual: %w", m.ID, perr)
			}
			m.TransitResidual = append(m.TransitResidual, money.Amount{Asset: r.Asset, Units: units})
		}
	}
	m.Status = domain.MovementStatus(status)
	m.OpenedAt, m.LastStageAt = m.OpenedAt.UTC(), m.LastStageAt.UTC()
	if m.ClosedAt != nil {
		c := m.ClosedAt.UTC()
		m.ClosedAt = &c
	}
	return m, err
}

// movementFingerprint is the SHA-256 of the semantic open request (R-008):
// everything the client chose, nothing the server did.
func movementFingerprint(m domain.Movement) []byte {
	body, _ := json.Marshal(struct {
		LedgerID  string            `json:"ledger_id"`
		Type      string            `json:"type"`
		Reference string            `json:"reference"`
		FXQuoteID *string           `json:"fx_quote_id"`
		Metadata  map[string]string `json:"metadata"`
		// omitempty keeps the fingerprint of movements opened before returns.
		Parent *string `json:"parent_movement_id,omitempty"`
	}{m.LedgerID.String(), m.Type, m.Reference, uuidString(m.FXQuoteID), meta(m.Metadata), uuidString(m.ParentMovementID)})
	sum := sha256.Sum256(body)
	return sum[:]
}

func uuidString(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	s := id.String()
	return &s
}

// OpenMovement inserts the movement under the ledger's FOR KEY SHARE lock, so
// it is judged by the metadata allowlist committed before it (like a
// transaction), and returns it as the database stored it. A key already used
// replays that movement when the request is the same.
func (s *Store) OpenMovement(ctx context.Context, m domain.Movement) (domain.Movement, bool, error) {
	fingerprint := movementFingerprint(m)
	var out domain.Movement
	replay := func(tx pgx.Tx) (bool, error) {
		var hash []byte
		stored, err := scanMovement(tx.QueryRow(ctx,
			`SELECT request_hash, `+movementColumns+` FROM movements WHERE idempotency_key = $1`, m.IdempotencyKey), &hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !bytes.Equal(hash, fingerprint) {
			return false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
		}
		out = stored
		return true, nil
	}
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, m.TenantID, func(tx pgx.Tx) error {
		ok, err := replay(tx)
		if err != nil || ok {
			replayed = ok
			return err
		}
		policy, err := lockLedgerPolicy(ctx, tx, m.LedgerID, "KEY SHARE")
		if err != nil {
			return err
		}
		if err := domain.CheckAllowedKeys(m.Metadata, policy.TransactionKeys); err != nil {
			return err
		}
		if m.FXQuoteID != nil {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM fx_quotes WHERE id = $1)`, *m.FXQuoteID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("fx quote %s: %w", *m.FXQuoteID, app.ErrNotFound)
			}
		}
		if m.ParentMovementID != nil {
			// KEY SHARE: the parent cannot go away, and its status no longer
			// changes once completed.
			parent, err := scanMovement(tx.QueryRow(ctx,
				`SELECT `+movementColumns+` FROM movements WHERE id = $1 FOR KEY SHARE`, *m.ParentMovementID))
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("movement %s: %w", *m.ParentMovementID, app.ErrNotFound)
			}
			if err != nil {
				return err
			}
			if parent.LedgerID != m.LedgerID {
				return fmt.Errorf("%w: movement %s belongs to another ledger", app.ErrValidation, parent.ID)
			}
			if err := domain.CheckReturnParent(parent); err != nil {
				return err
			}
		}
		out, err = scanMovement(tx.QueryRow(ctx, `
			INSERT INTO movements (id, tenant_id, ledger_id, idempotency_key, request_hash, type, reference, status,
				fx_quote_id, opened_at, last_stage_at, metadata, parent_movement_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			RETURNING `+movementColumns,
			m.ID, m.TenantID, m.LedgerID, m.IdempotencyKey, fingerprint, m.Type, m.Reference, string(m.Status),
			m.FXQuoteID, m.OpenedAt, m.LastStageAt, meta(m.Metadata), m.ParentMovementID))
		return err
	})
	if err != nil && isUniqueViolation(err) {
		// A concurrent request with the same key won: serve its movement.
		lerr := pgxutil.WithTenantTx(ctx, s.pool, m.TenantID, func(tx pgx.Tx) error {
			var innerErr error
			replayed, innerErr = replay(tx)
			return innerErr
		})
		if lerr != nil {
			return domain.Movement{}, false, mapErr(lerr)
		}
		if replayed {
			return out, true, nil
		}
	}
	if err != nil {
		return domain.Movement{}, false, mapErr(err)
	}
	return out, replayed, nil
}

// GetMovement reads one movement with its figures.
func (s *Store) GetMovement(ctx context.Context, tenantID, id uuid.UUID) (domain.Movement, error) {
	var out domain.Movement
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = scanMovement(tx.QueryRow(ctx, `SELECT `+movementColumns+` FROM movements WHERE id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("movement %s: %w", id, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		ms := []domain.Movement{out}
		err = withFiguresTx(ctx, tx, ms)
		out = ms[0]
		return err
	})
	return out, mapErr(err)
}

// withFiguresTx sets the figures of ms (ADR-019 §5) in one query: per movement
// and asset, its own transit, and revenue and cost over its own transactions
// and those of its returns, posted or since reversed (a reversal is a
// transaction of its own, counted where it is tagged).
func withFiguresTx(ctx context.Context, tx pgx.Tx, ms []domain.Movement) error {
	if len(ms) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(ms))
	at := make(map[uuid.UUID]int, len(ms))
	for i, m := range ms {
		ids[i], at[m.ID] = m.ID, i
		ms[i].Figures = []domain.MovementFigures{}
	}
	rows, err := tx.Query(ctx, `
		WITH own AS (
			SELECT id AS root, id FROM movements WHERE id = ANY($1)
			UNION ALL
			SELECT parent_movement_id, id FROM movements WHERE parent_movement_id = ANY($1)
		)
		SELECT o.root, p.asset,
		       COALESCE(sum(CASE WHEN a.transit AND o.id = o.root THEN
		           CASE WHEN (a.normal_balance = 'debit') = (p.direction = 'DEBIT') THEN p.amount ELSE -p.amount END END), 0)::bigint,
		       COALESCE(sum(CASE WHEN a.type = 'revenue' THEN
		           CASE WHEN p.direction = 'CREDIT' THEN p.amount ELSE -p.amount END END), 0)::bigint,
		       COALESCE(sum(CASE WHEN a.type = 'expense' THEN
		           CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END END), 0)::bigint
		FROM own o
		JOIN transactions t ON t.movement_id = o.id AND t.status IN ('posted', 'reversed')
		JOIN postings p ON p.transaction_id = t.id
		JOIN accounts a ON a.id = p.account_id
		GROUP BY o.root, p.asset
		ORDER BY o.root, p.asset`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var root uuid.UUID
		var f domain.MovementFigures
		if err := rows.Scan(&root, &f.Asset, &f.Transit, &f.Revenue, &f.Cost); err != nil {
			return err
		}
		if f.Transit != 0 || f.Revenue != 0 || f.Cost != 0 {
			ms[at[root]].Figures = append(ms[at[root]].Figures, f)
		}
	}
	return rows.Err()
}

// SummarizeMovements sums the own figures of the movements closed in [from,
// to) by type and asset (ADR-019 §5). A nil bound is open.
func (s *Store) SummarizeMovements(ctx context.Context, tenantID uuid.UUID, ledgerID *uuid.UUID, from, to *time.Time) ([]domain.MovementSummaryRow, error) {
	var out []domain.MovementSummaryRow
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT m.type, p.asset, count(DISTINCT m.id),
			       COALESCE(sum(CASE WHEN a.type = 'revenue' THEN
			           CASE WHEN p.direction = 'CREDIT' THEN p.amount ELSE -p.amount END END), 0)::bigint,
			       COALESCE(sum(CASE WHEN a.type = 'expense' THEN
			           CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END END), 0)::bigint
			FROM movements m
			JOIN transactions t ON t.movement_id = m.id AND t.status IN ('posted', 'reversed')
			JOIN postings p ON p.transaction_id = t.id
			JOIN accounts a ON a.id = p.account_id
			WHERE m.closed_at IS NOT NULL
			  AND ($1::uuid IS NULL OR m.ledger_id = $1)
			  AND ($2::timestamptz IS NULL OR m.closed_at >= $2)
			  AND ($3::timestamptz IS NULL OR m.closed_at < $3)
			GROUP BY m.type, p.asset
			ORDER BY m.type, p.asset`, ledgerID, from, to)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r domain.MovementSummaryRow
			if err := rows.Scan(&r.Type, &r.Asset, &r.Movements, &r.Revenue, &r.Cost); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, mapErr(err)
}

// ListMovements pages through the tenant's movements by opened_at, newest
// first.
func (s *Store) ListMovements(ctx context.Context, tenantID uuid.UUID, f app.MovementFilter, page app.Page) ([]domain.Movement, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var ledgerID, typ, reference, statuses any
	if f.LedgerID != nil {
		ledgerID = *f.LedgerID
	}
	if f.Type != "" {
		typ = f.Type
	}
	if f.Reference != "" {
		reference = f.Reference
	}
	if len(f.Statuses) > 0 {
		list := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			list[i] = string(st)
		}
		statuses = list
	}
	var before, after any
	if f.OpenedBefore != nil {
		before = *f.OpenedBefore
	}
	if f.OpenedAfter != nil {
		after = *f.OpenedAfter
	}
	var out []domain.Movement
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+movementColumns+`
			FROM movements
			WHERE ($1::uuid IS NULL OR ledger_id = $1)
			  AND ($2::text IS NULL OR type = $2)
			  AND ($3::text IS NULL OR reference = $3)
			  AND ($4::text[] IS NULL OR status = ANY($4))
			  AND ($5::timestamptz IS NULL OR opened_at < $5)
			  AND ($6::timestamptz IS NULL OR opened_at > $6)
			  AND ($7::timestamptz IS NULL OR (opened_at, id) < ($7, $8::uuid))
			ORDER BY opened_at DESC, id DESC
			LIMIT $9`, ledgerID, typ, reference, statuses, before, after, cAt, cID, normalizeLimit(page.Limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanMovement(rows)
			if err != nil {
				return err
			}
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return withFiguresTx(ctx, tx, out)
	})
	return out, mapErr(err)
}

// ---- tagged writes (ADR-019 §1-3) -------------------------------------------------

// movementRef rebuilds the reference stored on a transaction or hold; nil when
// the write names no movement.
func movementRef(id *uuid.UUID, stage *string) *domain.MovementRef {
	if id == nil || stage == nil {
		return nil
	}
	return &domain.MovementRef{ID: *id, Stage: domain.MovementStage(*stage)}
}

func movementIDOf(ref *domain.MovementRef) *uuid.UUID {
	if ref == nil {
		return nil
	}
	return &ref.ID
}

func movementStageOf(ref *domain.MovementRef) *string {
	if ref == nil {
		return nil
	}
	s := string(ref.Stage)
	return &s
}

// lockMovementTx reads a movement FOR UPDATE: the stages of one movement
// serialize on this row, and two movements never wait on each other. A movement
// of another ledger than the write's is a validation error, so the composite
// foreign key never has to say it; a nil ledgerID skips that check, for the
// callers that know the ledger only after they have the lock.
func lockMovementTx(ctx context.Context, tx pgx.Tx, id, ledgerID uuid.UUID) (domain.Movement, error) {
	m, err := scanMovement(tx.QueryRow(ctx, `SELECT `+movementColumns+` FROM movements WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Movement{}, fmt.Errorf("movement %s: %w", id, app.ErrNotFound)
	}
	if err != nil {
		return domain.Movement{}, err
	}
	if ledgerID != uuid.Nil && m.LedgerID != ledgerID {
		return domain.Movement{}, fmt.Errorf("%w: movement %s belongs to another ledger", app.ErrValidation, id)
	}
	return m, nil
}

// admitMovementTx judges a write at stage against the locked movement and, when
// accepted, moves its status forward (an ordered stage) and stamps last_stage_at.
func admitMovementTx(ctx context.Context, tx pgx.Tx, m domain.Movement, stage domain.MovementStage, at time.Time) error {
	next, err := m.Admit(stage)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE movements SET status = $2, last_stage_at = GREATEST(last_stage_at, $3) WHERE id = $1`,
		m.ID, string(next), at)
	return err
}

// enterMovementTx locks the movement a write names and admits the write to it.
// It returns the movement as it was before the write.
func enterMovementTx(ctx context.Context, tx pgx.Tx, ref *domain.MovementRef, ledgerID uuid.UUID, at time.Time) (domain.Movement, error) {
	m, err := lockMovementTx(ctx, tx, ref.ID, ledgerID)
	if err != nil {
		return domain.Movement{}, err
	}
	return m, admitMovementTx(ctx, tx, m, ref.Stage, at)
}

// movementTransitTx is the transit of a movement per asset, the assets where
// it is not zero, in asset order. It is derived, never stored: the net of the
// postings on transit accounts of its posted (or since reversed) transactions,
// each account signed by its normal balance. The caller holds the movement's
// row lock, so the figure cannot move under it.
func movementTransitTx(ctx context.Context, tx pgx.Tx, movementID uuid.UUID) ([]money.Amount, error) {
	rows, err := tx.Query(ctx, `
		SELECT p.asset,
		       sum(CASE WHEN (a.normal_balance = 'debit') = (p.direction = 'DEBIT') THEN p.amount ELSE -p.amount END) AS net
		FROM transactions t
		JOIN postings p ON p.transaction_id = t.id
		JOIN accounts a ON a.id = p.account_id AND a.transit
		WHERE t.movement_id = $1 AND t.status IN ('posted', 'reversed')
		GROUP BY p.asset
		HAVING sum(CASE WHEN (a.normal_balance = 'debit') = (p.direction = 'DEBIT') THEN p.amount ELSE -p.amount END) <> 0
		ORDER BY p.asset`, movementID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []money.Amount
	for rows.Next() {
		var a money.Amount
		if err := rows.Scan(&a.Asset, &a.Units); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// finishMovementTx ends a tagged write, under the movement's row lock (ADR-019
// §3, §4): the no-overdraw rule, then for a write at stage correct the new
// residual (cleared, with ledger.movement.transit_cleared, once transit is back
// to zero) and its audit row, then the close the write asked for, if any.
// writeID is the transaction written, the last member for a posting group.
func finishMovementTx(ctx context.Context, tx pgx.Tx, ref *domain.MovementRef, writeID uuid.UUID, now time.Time) error {
	transit, err := movementTransitTx(ctx, tx, ref.ID)
	if err != nil {
		return err
	}
	var overdrawn []string
	for _, a := range transit {
		if a.Units < 0 {
			overdrawn = append(overdrawn, fmt.Sprintf("%d %s", -a.Units, a.Asset))
		}
	}
	if len(overdrawn) > 0 {
		return fmt.Errorf("%w: movement %s would pay out or book %s more than it captured", domain.ErrMovementTransitOverdrawn, ref.ID, strings.Join(overdrawn, ", "))
	}
	if ref.Stage == domain.StageCorrect {
		if err := correctMovementTx(ctx, tx, ref, transit, writeID, now); err != nil {
			return err
		}
	}
	if ref.Close != "" {
		m, err := lockMovementTx(ctx, tx, ref.ID, uuid.Nil)
		if err != nil {
			return err
		}
		if _, err := closeMovementTx(ctx, tx, m, ref.Close, now); err != nil {
			return err
		}
	}
	return nil
}

// correctMovementTx records what a write at stage correct left: the closed
// movement's residual becomes its transit now, and when that is zero the
// residual is cleared and ledger.movement.transit_cleared emitted (I-14).
func correctMovementTx(ctx context.Context, tx pgx.Tx, ref *domain.MovementRef, transit []money.Amount, writeID uuid.UUID, now time.Time) error {
	m, err := lockMovementTx(ctx, tx, ref.ID, uuid.Nil)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE movements SET transit_residual = $2 WHERE id = $1`, m.ID, residualJSON(transit)); err != nil {
		return err
	}
	if len(transit) == 0 {
		if err := insertOutbox(ctx, tx, events.TopicMovementTransitCleared, m.TenantID, app.MovementTransitClearedEvent{
			MovementID: m.ID, LedgerID: m.LedgerID, TransactionID: writeID, ClearedAt: now,
		}); err != nil {
			return err
		}
	}
	return audit.Record(ctx, tx, audit.Event{
		TenantID: m.TenantID, Action: "movement.correct", ResourceType: "movement", ResourceID: m.ID.String(),
		Before: map[string]any{"transit_residual": eventMoneys(m.TransitResidual)},
		After:  map[string]any{"transit_residual": eventMoneys(transit), "transaction_id": writeID, "reason": ref.Reason},
	})
}

// closeMovementTx makes the locked movement terminal with outcome (ADR-019 §2,
// §4): it releases the movement's active holds (reason movement_closed), sets
// transit_residual to whatever transit is left, emits ledger.movement.closed
// and writes the audit row. The close is never refused for a residual: the
// outcome is a fact, and the residual is recorded instead. The same outcome
// again returns the movement unchanged.
func closeMovementTx(ctx context.Context, tx pgx.Tx, m domain.Movement, outcome domain.MovementStatus, now time.Time) (domain.Movement, error) {
	replay, err := m.CloseTo(outcome)
	if err != nil || replay {
		return m, err
	}
	// Movement, then holds: the order every write of the movement takes.
	rows, err := tx.Query(ctx, `SELECT `+holdColumns+` FROM holds
		WHERE movement_id = $1 AND status = 'active' ORDER BY id FOR UPDATE`, m.ID)
	if err != nil {
		return m, err
	}
	var holds []domain.Hold
	for rows.Next() {
		h, err := scanHold(rows)
		if err != nil {
			rows.Close()
			return m, err
		}
		holds = append(holds, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return m, err
	}
	for _, h := range holds {
		if err := releaseHoldTx(ctx, tx, h, "movement_closed", now); err != nil {
			return m, err
		}
	}
	transit, err := movementTransitTx(ctx, tx, m.ID)
	if err != nil {
		return m, err
	}
	closed, err := scanMovement(tx.QueryRow(ctx, `
		UPDATE movements SET status = $2, closed_at = $3, last_stage_at = GREATEST(last_stage_at, $3), transit_residual = $4
		WHERE id = $1
		RETURNING `+movementColumns, m.ID, string(outcome), now, residualJSON(transit)))
	if err != nil {
		return m, err
	}
	if err := insertOutbox(ctx, tx, events.TopicMovementClosed, m.TenantID, app.MovementClosedEvent{
		MovementID: m.ID, LedgerID: m.LedgerID, Type: m.Type, Reference: m.Reference, Outcome: string(outcome),
		TransitResidual: eventMoneys(transit), ClosedAt: now, StaleAt: m.StaleAt,
	}); err != nil {
		return m, err
	}
	return closed, audit.Record(ctx, tx, audit.Event{
		TenantID: m.TenantID, Action: "movement.close", ResourceType: "movement", ResourceID: m.ID.String(),
		Before: map[string]any{"status": m.Status},
		After:  map[string]any{"status": outcome, "transit_residual": eventMoneys(transit), "holds_released": len(holds)},
	})
}

// DueStaleMovements lists up to limit open movements past their ledger's
// stale_movement_after at now and not yet reported, across tenants, through
// the maint-owned due_stale_movements() (movements are FORCE RLS).
func (s *Store) DueStaleMovements(ctx context.Context, now time.Time, limit int) ([]app.MovementRef, error) {
	rows, err := s.pool.Query(ctx, `SELECT tenant_id, id FROM due_stale_movements($1, $2)`, now, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (app.MovementRef, error) {
		var ref app.MovementRef
		return ref, r.Scan(&ref.TenantID, &ref.ID)
	})
}

// MarkMovementStale sets stale_at on one due movement and emits
// ledger.movement.stale in the same transaction (ADR-019 §8). The check is
// repeated under the row lock, so a movement closed, already marked or under a
// changed policy since the listing is skipped: false, nothing written. The
// audit row is written by "system", like a hold expiry.
func (s *Store) MarkMovementStale(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (bool, error) {
	marked := false
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		m, err := lockMovementTx(ctx, tx, id, uuid.Nil)
		if err != nil {
			return err
		}
		var staleSecs *int64
		if err := tx.QueryRow(ctx, `SELECT extract(epoch FROM stale_movement_after)::bigint FROM ledgers WHERE id = $1`,
			m.LedgerID).Scan(&staleSecs); err != nil {
			return err
		}
		if m.ClosedAt != nil || m.StaleAt != nil || staleSecs == nil ||
			m.OpenedAt.Add(time.Duration(*staleSecs)*time.Second).After(now) {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE movements SET stale_at = $2 WHERE id = $1`, m.ID, now); err != nil {
			return err
		}
		if err := insertOutbox(ctx, tx, events.TopicMovementStale, m.TenantID, app.MovementStaleEvent{
			MovementID: m.ID, LedgerID: m.LedgerID, Type: m.Type, Reference: m.Reference, Status: string(m.Status),
			OpenedAt: m.OpenedAt, StaleAfterSeconds: *staleSecs, StaleAt: now,
		}); err != nil {
			return err
		}
		marked = true
		return audit.Record(audit.WithActor(ctx, audit.ActorSystem), tx, audit.Event{
			TenantID: m.TenantID, Action: "movement.stale", ResourceType: "movement", ResourceID: m.ID.String(),
			Before: map[string]any{"stale_at": nil},
			After:  map[string]any{"stale_at": now, "status": m.Status, "stale_after_seconds": *staleSecs},
		})
	})
	return marked, mapErr(err)
}

// CloseMovement locks the movement and closes it (closeMovementTx).
func (s *Store) CloseMovement(ctx context.Context, tenantID, id uuid.UUID, outcome domain.MovementStatus, now time.Time) (domain.Movement, error) {
	var out domain.Movement
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		m, err := lockMovementTx(ctx, tx, id, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = closeMovementTx(ctx, tx, m, outcome, now)
		return err
	})
	return out, mapErr(err)
}
