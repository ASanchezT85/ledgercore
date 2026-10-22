// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

const movementColumns = `id, tenant_id, ledger_id, idempotency_key, type, reference, status, fx_quote_id,
	opened_at, last_stage_at, closed_at, metadata`

// scanMovement scans movementColumns; extra destinations, when given, take the
// columns selected before them.
func scanMovement(row pgx.Row, extra ...any) (domain.Movement, error) {
	var m domain.Movement
	var status string
	err := row.Scan(append(extra, &m.ID, &m.TenantID, &m.LedgerID, &m.IdempotencyKey, &m.Type, &m.Reference, &status, &m.FXQuoteID,
		&m.OpenedAt, &m.LastStageAt, &m.ClosedAt, &m.Metadata)...)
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
	}{m.LedgerID.String(), m.Type, m.Reference, uuidString(m.FXQuoteID), meta(m.Metadata)})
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
		out, err = scanMovement(tx.QueryRow(ctx, `
			INSERT INTO movements (id, tenant_id, ledger_id, idempotency_key, request_hash, type, reference, status,
				fx_quote_id, opened_at, last_stage_at, metadata)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			RETURNING `+movementColumns,
			m.ID, m.TenantID, m.LedgerID, m.IdempotencyKey, fingerprint, m.Type, m.Reference, string(m.Status),
			m.FXQuoteID, m.OpenedAt, m.LastStageAt, meta(m.Metadata)))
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

// GetMovement reads one movement.
func (s *Store) GetMovement(ctx context.Context, tenantID, id uuid.UUID) (domain.Movement, error) {
	var out domain.Movement
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = scanMovement(tx.QueryRow(ctx, `SELECT `+movementColumns+` FROM movements WHERE id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("movement %s: %w", id, app.ErrNotFound)
		}
		return err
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
		return rows.Err()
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

// checkMovementTransitTx is the no-overdraw rule (ADR-019 §3): at the end of a
// tagged write, the movement's transit in every asset must not have gone below
// zero. The transit of a movement is derived, never stored: the net of the
// postings on transit accounts of its posted (or since reversed) transactions,
// each account signed by its normal balance. The caller holds the movement's
// row lock, so the figure cannot move under it.
func checkMovementTransitTx(ctx context.Context, tx pgx.Tx, movementID uuid.UUID) error {
	rows, err := tx.Query(ctx, `
		SELECT p.asset,
		       sum(CASE WHEN (a.normal_balance = 'debit') = (p.direction = 'DEBIT') THEN p.amount ELSE -p.amount END) AS net
		FROM transactions t
		JOIN postings p ON p.transaction_id = t.id
		JOIN accounts a ON a.id = p.account_id AND a.transit
		WHERE t.movement_id = $1 AND t.status IN ('posted', 'reversed')
		GROUP BY p.asset
		HAVING sum(CASE WHEN (a.normal_balance = 'debit') = (p.direction = 'DEBIT') THEN p.amount ELSE -p.amount END) < 0
		ORDER BY p.asset`, movementID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var overdrawn []string
	for rows.Next() {
		var asset string
		var net int64
		if err := rows.Scan(&asset, &net); err != nil {
			return err
		}
		overdrawn = append(overdrawn, fmt.Sprintf("%d %s", -net, asset))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(overdrawn) > 0 {
		return fmt.Errorf("%w: movement %s would pay out or book %s more than it captured", domain.ErrMovementTransitOverdrawn, movementID, strings.Join(overdrawn, ", "))
	}
	return nil
}
