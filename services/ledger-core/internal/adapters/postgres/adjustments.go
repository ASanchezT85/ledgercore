// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// requestPosting is one leg as stored in adjustment_requests.postings, the
// shape adjustment_request_canonical reads (migration 0018).
type requestPosting struct {
	AccountID uuid.UUID `json:"account_id"`
	Direction string    `json:"direction"`
	Asset     string    `json:"asset"`
	Amount    int64     `json:"amount"`
}

func requestPostings(ps []domain.Posting) []requestPosting {
	out := make([]requestPosting, len(ps))
	for i, p := range ps {
		out[i] = requestPosting{AccountID: p.AccountID, Direction: string(p.Direction), Asset: p.Amount.Asset, Amount: p.Amount.Units}
	}
	return out
}

const adjustmentColumns = `id, tenant_id, ledger_id, idempotency_key, reference, description, effective_at,
	adjusts_period_id, metadata, postings, request_hash, maker, status, transaction_id, created_at, updated_at,
	origin_source_id, origin_external_ref`

func scanAdjustment(row pgx.Row) (domain.AdjustmentRequest, error) {
	var r domain.AdjustmentRequest
	var status string
	var ps []requestPosting
	var originSource *uuid.UUID
	var originRef *string
	err := row.Scan(&r.ID, &r.TenantID, &r.LedgerID, &r.IdempotencyKey, &r.Reference, &r.Description, &r.EffectiveAt,
		&r.AdjustsPeriodID, &r.Metadata, &ps, &r.RequestHash, &r.Maker, &status, &r.TransactionID, &r.CreatedAt, &r.UpdatedAt,
		&originSource, &originRef)
	r.Status = domain.AdjustmentStatus(status)
	if originSource != nil && originRef != nil {
		r.Origin = &domain.AdjustmentOrigin{SourceID: *originSource, ExternalRef: *originRef}
	}
	r.Postings = make([]domain.Posting, len(ps))
	for i, p := range ps {
		r.Postings[i] = domain.Posting{AccountID: p.AccountID, Direction: domain.Direction(p.Direction),
			Amount: money.Amount{Asset: p.Asset, Units: p.Amount}}
	}
	return r, err
}

// loadApprovals fills the approvals of the given requests, oldest first.
func loadApprovals(ctx context.Context, tx pgx.Tx, rs []domain.AdjustmentRequest) error {
	if len(rs) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(rs))
	index := make(map[uuid.UUID]int, len(rs))
	for i, r := range rs {
		ids[i], index[r.ID] = r.ID, i
	}
	rows, err := tx.Query(ctx, `
		SELECT request_id, approver, request_hash, approved_at FROM adjustment_approvals
		WHERE request_id = ANY($1) ORDER BY approved_at, approver`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var a domain.AdjustmentApproval
		if err := rows.Scan(&id, &a.Approver, &a.RequestHash, &a.ApprovedAt); err != nil {
			return err
		}
		rs[index[id]].Approvals = append(rs[index[id]].Approvals, a)
	}
	return rows.Err()
}

func loadAdjustmentTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, forUpdate bool) (domain.AdjustmentRequest, error) {
	q := `SELECT ` + adjustmentColumns + ` FROM adjustment_requests WHERE id = $1`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	r, err := scanAdjustment(tx.QueryRow(ctx, q, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, fmt.Errorf("adjustment request %s: %w", id, app.ErrNotFound)
	}
	if err != nil {
		return r, err
	}
	rs := []domain.AdjustmentRequest{r}
	err = loadApprovals(ctx, tx, rs)
	return rs[0], err
}

// replayAdjustmentTx looks the request's idempotency key up. found is false
// when the key is new; otherwise the stored request is returned when r has
// the same content (same request_hash, computed by the database's own
// function) and ErrIdempotencyConflict when it does not.
func replayAdjustmentTx(ctx context.Context, tx pgx.Tx, r domain.AdjustmentRequest) (domain.AdjustmentRequest, bool, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM adjustment_requests WHERE idempotency_key = $1`, r.IdempotencyKey).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	stored, err := loadAdjustmentTx(ctx, tx, id, false)
	if err != nil {
		return r, false, err
	}
	var hash []byte
	if err := tx.QueryRow(ctx, `SELECT sha256(convert_to(adjustment_request_canonical($1, $2, $3, $4, $5, $6, $7, $8), 'UTF8'))`,
		r.IdempotencyKey, r.LedgerID, r.EffectiveAt, r.AdjustsPeriodID, r.Reference, r.Description,
		requestPostings(r.Postings), meta(r.Metadata)).Scan(&hash); err != nil {
		return r, false, err
	}
	if !bytes.Equal(hash, stored.RequestHash) || !sameOrigin(r.Origin, stored.Origin) {
		return r, false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
	}
	return stored, true, nil
}

func sameOrigin(a, b *domain.AdjustmentOrigin) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func originArgs(o *domain.AdjustmentOrigin) (*uuid.UUID, *string) {
	if o == nil {
		return nil, nil
	}
	return &o.SourceID, &o.ExternalRef
}

// autoApproveTx applies the reconciliation rule to a request just created
// (domain.AutoApproves): the rule's approval and the move to approved, with
// an adjustment_request.auto_approve audit row. The caller holds the ledger
// FOR KEY SHARE (a policy change waits) and the period FOR SHARE (a close
// waits); the database guards check the same conditions again.
func autoApproveTx(ctx context.Context, tx pgx.Tx, r domain.AdjustmentRequest, now time.Time) (domain.AdjustmentRequest, error) {
	if r.Origin == nil {
		return r, nil
	}
	var optedIn bool
	if err := tx.QueryRow(ctx, `SELECT auto_approve_reconciliation FROM ledgers WHERE id = $1`, r.LedgerID).Scan(&optedIn); err != nil {
		return r, err
	}
	period, err := optionalPeriod(tx.QueryRow(ctx, `
		SELECT `+periodColumns+` FROM accounting_periods
		WHERE ledger_id = $1 AND starts_at <= $2 AND $2 < ends_at`, r.LedgerID, r.EffectiveAt))
	if err != nil || !domain.AutoApproves(optedIn, period, r) {
		return r, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO adjustment_approvals (request_id, tenant_id, request_hash, maker, approver, approved_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, r.ID, r.TenantID, r.RequestHash, r.Maker, domain.RuleApprover, now); err != nil {
		return r, err
	}
	if _, err := tx.Exec(ctx, `UPDATE adjustment_requests SET status = 'approved', updated_at = $2 WHERE id = $1`, r.ID, now); err != nil {
		return r, err
	}
	before := adjustmentAudit(r)
	out, err := loadAdjustmentTx(ctx, tx, r.ID, false)
	if err != nil {
		return r, err
	}
	after := adjustmentAudit(out)
	after["rule"] = "reconciliation_auto_approval"
	after["origin_source_id"] = r.Origin.SourceID.String()
	after["origin_external_ref"] = r.Origin.ExternalRef
	return out, audit.Record(ctx, tx, audit.Event{
		TenantID: r.TenantID, Action: "adjustment_request.auto_approve", ResourceType: "adjustment_request",
		ResourceID: r.ID.String(), Before: before, After: after,
	})
}

// adjustmentAudit is the state an audit row keeps of a request: never its
// content (metadata may be sensitive), which request_hash identifies.
func adjustmentAudit(r domain.AdjustmentRequest) map[string]any {
	return map[string]any{"status": r.Status, "approvals": len(r.Approvals), "request_hash": hex.EncodeToString(r.RequestHash)}
}

// CreateAdjustmentRequest judges the proposed transaction as CreateTransaction
// would (ledger allowlist, accounts, period rules) and stores it pending. The
// database computes request_hash (migration 0018). A concurrent request with
// the same key waits on the unique index and then replays.
func (s *Store) CreateAdjustmentRequest(ctx context.Context, r domain.AdjustmentRequest) (domain.AdjustmentRequest, bool, error) {
	var out domain.AdjustmentRequest
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, r.TenantID, func(tx pgx.Tx) error {
		var err error
		if out, replayed, err = replayAdjustmentTx(ctx, tx, r); err != nil || replayed {
			return err
		}
		policy, err := lockLedgerPolicy(ctx, tx, r.LedgerID, "KEY SHARE")
		if err != nil {
			return err
		}
		originSource, originRef := originArgs(r.Origin)
		if err := domain.CheckAllowedKeys(r.Metadata, policy.TransactionKeys); err != nil {
			return err
		}
		accounts, err := lockPostingAccounts(ctx, tx, r.LedgerID, r.Postings)
		if err != nil {
			return err
		}
		if err := checkPostable(accounts, r.Postings); err != nil {
			return err
		}
		if err := checkPeriodTx(ctx, tx, domain.Transaction{
			LedgerID: r.LedgerID, EffectiveAt: r.EffectiveAt, AdjustsPeriodID: r.AdjustsPeriodID,
		}); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			INSERT INTO adjustment_requests (id, tenant_id, ledger_id, idempotency_key, reference, description,
				effective_at, adjusts_period_id, metadata, postings, maker, status, created_at, updated_at,
				origin_source_id, origin_external_ref)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (tenant_id, idempotency_key) DO NOTHING
			RETURNING `+adjustmentColumns,
			r.ID, r.TenantID, r.LedgerID, r.IdempotencyKey, r.Reference, r.Description, r.EffectiveAt,
			r.AdjustsPeriodID, meta(r.Metadata), requestPostings(r.Postings), r.Maker, string(r.Status), r.CreatedAt, r.UpdatedAt,
			originSource, originRef)
		if err != nil {
			return err
		}
		created, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.AdjustmentRequest, error) {
			return scanAdjustment(row)
		})
		if err != nil {
			return err
		}
		if len(created) == 0 { // lost the race for the key
			out, replayed, err = replayAdjustmentTx(ctx, tx, r)
			return err
		}
		out = created[0]
		if err := audit.Record(ctx, tx, audit.Event{
			TenantID: r.TenantID, Action: "adjustment_request.create", ResourceType: "adjustment_request",
			ResourceID: out.ID.String(), After: adjustmentAudit(out),
		}); err != nil {
			return err
		}
		out, err = autoApproveTx(ctx, tx, out, r.CreatedAt)
		return err
	})
	return out, replayed, mapErr(err)
}

// GetAdjustmentRequest fetches one request with its approvals.
func (s *Store) GetAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.AdjustmentRequest, error) {
	var out domain.AdjustmentRequest
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = loadAdjustmentTx(ctx, tx, id, false)
		return err
	})
	return out, err
}

// ListAdjustmentRequests pages through a ledger's requests, newest first.
func (s *Store) ListAdjustmentRequests(ctx context.Context, tenantID, ledgerID uuid.UUID, status *domain.AdjustmentStatus, page app.Page) ([]domain.AdjustmentRequest, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var st any
	if status != nil {
		st = string(*status)
	}
	var out []domain.AdjustmentRequest
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+adjustmentColumns+`
			FROM adjustment_requests
			WHERE ledger_id = $1
			  AND ($2::text IS NULL OR status = $2)
			  AND ($3::timestamptz IS NULL OR (created_at, id) < ($3, $4::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $5`, ledgerID, st, cAt, cID, normalizeLimit(page.Limit))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.AdjustmentRequest, error) {
			return scanAdjustment(row)
		})
		if err != nil {
			return err
		}
		return loadApprovals(ctx, tx, out)
	})
	return out, err
}

// ApproveAdjustmentRequest records one approval. The request row is locked
// FOR UPDATE, so concurrent approvals are judged one after the other and the
// second one sees the first. Approval, status change and audit row commit
// together.
func (s *Store) ApproveAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID, approver string, requestHash []byte, now time.Time) (domain.AdjustmentRequest, error) {
	var out domain.AdjustmentRequest
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := loadAdjustmentTx(ctx, tx, id, true)
		if err != nil {
			return err
		}
		after, a, err := before.Approve(approver, requestHash, now)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO adjustment_approvals (request_id, tenant_id, request_hash, maker, approver, approved_at)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			id, tenantID, a.RequestHash, before.Maker, a.Approver, a.ApprovedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE adjustment_requests SET status = $2, updated_at = $3 WHERE id = $1`,
			id, string(after.Status), after.UpdatedAt); err != nil {
			return err
		}
		out = after
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "adjustment_request.approve", ResourceType: "adjustment_request",
			ResourceID: id.String(), Before: adjustmentAudit(before), After: adjustmentAudit(after),
		})
	})
	return out, mapErr(err)
}

// CloseAdjustmentRequest rejects or cancels a request; closing it to the
// status it already has is a no-op that writes nothing.
func (s *Store) CloseAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID, to domain.AdjustmentStatus, now time.Time) (domain.AdjustmentRequest, error) {
	var out domain.AdjustmentRequest
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := loadAdjustmentTx(ctx, tx, id, true)
		if err != nil {
			return err
		}
		after, changed, err := before.Close(to, now)
		if err != nil || !changed {
			out = after
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE adjustment_requests SET status = $2, updated_at = $3 WHERE id = $1`,
			id, string(after.Status), after.UpdatedAt); err != nil {
			return err
		}
		out = after
		action := "adjustment_request.reject"
		if to == domain.AdjustmentCancelled {
			action = "adjustment_request.cancel"
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: action, ResourceType: "adjustment_request",
			ResourceID: id.String(), Before: adjustmentAudit(before), After: adjustmentAudit(after),
		})
	})
	return out, mapErr(err)
}

// ExecuteAdjustmentRequest writes the transaction of an approved request. The
// request row is locked FOR UPDATE: of two concurrent executions the second
// waits, then finds the request executed and returns its transaction. The
// request is linked first (its foreign key to the transaction is deferred),
// so the transactions_require_approval trigger sees an executed request when
// the adjustment row goes in.
func (s *Store) ExecuteAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (domain.Transaction, bool, error) {
	var out domain.Transaction
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		r, err := loadAdjustmentTx(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if r.Status == domain.AdjustmentExecuted {
			out, err = loadTransactionTx(ctx, tx, *r.TransactionID, false)
			replayed = true
			return err
		}
		t, err := r.Transaction(uuid.NewV7, now)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE adjustment_requests SET status = 'executed', transaction_id = $2, updated_at = $3 WHERE id = $1`,
			id, t.ID, now); err != nil {
			return err
		}
		created, dup, err := createTransactionTx(ctx, tx, t, transactionFingerprint(t), txOpts{})
		if err != nil {
			return err
		}
		if dup {
			// Only this function writes "adjustment-request:<id>" keys, and it
			// never gets here twice; a hit means someone else used the key.
			return fmt.Errorf("%w: idempotency key %s is already taken", app.ErrConflict, t.IdempotencyKey)
		}
		out = created
		executed := r
		executed.Status, executed.TransactionID = domain.AdjustmentExecuted, &t.ID
		after := adjustmentAudit(executed)
		after["transaction_id"] = t.ID
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "adjustment_request.execute", ResourceType: "adjustment_request",
			ResourceID: id.String(), Before: adjustmentAudit(r), After: after,
		})
	})
	return out, replayed, mapErr(err)
}
