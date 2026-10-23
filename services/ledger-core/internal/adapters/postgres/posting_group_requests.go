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
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Posting group requests (6.32): the maker-checker of adjustment_requests,
// for a large batch. The request stores the group as sent; execution rebuilds
// it and writes it through createGroupTx, the path of every posting group.

const groupRequestColumns = `id, tenant_id, ledger_id, idempotency_key, payload, members, request_hash,
	maker, status, group_id, created_at, updated_at`

func scanGroupRequest(row pgx.Row) (domain.PostingGroupRequest, error) {
	var r domain.PostingGroupRequest
	var status string
	err := row.Scan(&r.ID, &r.TenantID, &r.LedgerID, &r.IdempotencyKey, &r.Payload, &r.Members, &r.RequestHash,
		&r.Maker, &status, &r.GroupID, &r.CreatedAt, &r.UpdatedAt)
	r.Status = domain.AdjustmentStatus(status)
	return r, err
}

func loadGroupRequestTx(ctx context.Context, tx pgx.Tx, cond string, arg any, forUpdate bool) (domain.PostingGroupRequest, error) {
	q := `SELECT ` + groupRequestColumns + ` FROM posting_group_requests WHERE ` + cond
	if forUpdate {
		q += ` FOR UPDATE`
	}
	r, err := scanGroupRequest(tx.QueryRow(ctx, q, arg))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, fmt.Errorf("posting group request: %w", app.ErrNotFound)
	}
	if err != nil {
		return r, err
	}
	rows, err := tx.Query(ctx, `
		SELECT approver, request_hash, approved_at FROM posting_group_approvals
		WHERE request_id = $1 ORDER BY approved_at, approver`, r.ID)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		var a domain.AdjustmentApproval
		if err := rows.Scan(&a.Approver, &a.RequestHash, &a.ApprovedAt); err != nil {
			return r, err
		}
		r.Approvals = append(r.Approvals, a)
	}
	return r, rows.Err()
}

// groupRequestAudit is the state an audit row keeps of a request: never its
// payload (a payroll), which request_hash identifies.
func groupRequestAudit(r domain.PostingGroupRequest) map[string]any {
	return map[string]any{"status": r.Status, "approvals": len(r.Approvals), "members": r.Members,
		"request_hash": hex.EncodeToString(r.RequestHash)}
}

// CreatePostingGroupRequest stores the request pending, after checking that
// the group's accounts exist, belong to the ledger and can take postings. g is
// the group built from the request; its fingerprint is the request_hash. A
// repeat of the key with the same hash replays; another hash is a conflict.
func (s *Store) CreatePostingGroupRequest(ctx context.Context, r domain.PostingGroupRequest, g domain.PostingGroup) (domain.PostingGroupRequest, bool, error) {
	r.RequestHash = groupFingerprint(g)
	var out domain.PostingGroupRequest
	replayed := false
	replay := func(tx pgx.Tx) (bool, error) {
		stored, err := loadGroupRequestTx(ctx, tx, `idempotency_key = $1`, r.IdempotencyKey, false)
		if errors.Is(err, app.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !bytes.Equal(stored.RequestHash, r.RequestHash) {
			return false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
		}
		out, replayed = stored, true
		return true, nil
	}
	err := pgxutil.WithTenantTx(ctx, s.pool, r.TenantID, func(tx pgx.Tx) error {
		if ok, err := replay(tx); err != nil || ok {
			return err
		}
		policy, err := lockLedgerPolicy(ctx, tx, r.LedgerID, "KEY SHARE")
		if err != nil {
			return err
		}
		var all []domain.Posting
		for _, t := range g.Transactions {
			if err := domain.CheckAllowedKeys(t.Metadata, policy.TransactionKeys); err != nil {
				return err
			}
			all = append(all, t.Postings...)
		}
		accounts, err := lockPostingAccounts(ctx, tx, r.LedgerID, all)
		if err != nil {
			return err
		}
		if err := checkPostable(accounts, all); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO posting_group_requests (id, tenant_id, ledger_id, idempotency_key, payload, members,
				request_hash, maker, status, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (tenant_id, idempotency_key) DO NOTHING`,
			r.ID, r.TenantID, r.LedgerID, r.IdempotencyKey, r.Payload, r.Members, r.RequestHash, r.Maker,
			string(r.Status), r.CreatedAt, r.UpdatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 { // lost the race for the key
			_, err := replay(tx)
			return err
		}
		out = r
		return audit.Record(ctx, tx, audit.Event{
			TenantID: r.TenantID, Action: "posting_group_request.create", ResourceType: "posting_group_request",
			ResourceID: r.ID.String(), After: groupRequestAudit(r),
		})
	})
	return out, replayed, mapErr(err)
}

// GetPostingGroupRequest fetches one request with its approvals.
func (s *Store) GetPostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroupRequest, error) {
	var out domain.PostingGroupRequest
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = loadGroupRequestTx(ctx, tx, `id = $1`, id, false)
		return err
	})
	return out, err
}

// ApprovePostingGroupRequest records one approval under the request's row
// lock, so concurrent approvals are judged one after the other.
func (s *Store) ApprovePostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID, approver string, requestHash []byte, now time.Time) (domain.PostingGroupRequest, error) {
	var out domain.PostingGroupRequest
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := loadGroupRequestTx(ctx, tx, `id = $1`, id, true)
		if err != nil {
			return err
		}
		after, a, err := before.Approve(approver, requestHash, now)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO posting_group_approvals (request_id, tenant_id, request_hash, maker, approver, approved_at)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			id, tenantID, a.RequestHash, before.Maker, a.Approver, a.ApprovedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE posting_group_requests SET status = $2, updated_at = $3 WHERE id = $1`,
			id, string(after.Status), after.UpdatedAt); err != nil {
			return err
		}
		out = after
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "posting_group_request.approve", ResourceType: "posting_group_request",
			ResourceID: id.String(), Before: groupRequestAudit(before), After: groupRequestAudit(after),
		})
	})
	return out, mapErr(err)
}

// ClosePostingGroupRequest rejects or cancels a request; closing it to the
// status it already has is a no-op that writes nothing.
func (s *Store) ClosePostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID, to domain.AdjustmentStatus, now time.Time) (domain.PostingGroupRequest, error) {
	var out domain.PostingGroupRequest
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := loadGroupRequestTx(ctx, tx, `id = $1`, id, true)
		if err != nil {
			return err
		}
		after, changed, err := before.Close(to, now)
		if err != nil || !changed {
			out = after
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE posting_group_requests SET status = $2, updated_at = $3 WHERE id = $1`,
			id, string(after.Status), after.UpdatedAt); err != nil {
			return err
		}
		out = after
		action := "posting_group_request.reject"
		if to == domain.AdjustmentCancelled {
			action = "posting_group_request.cancel"
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: action, ResourceType: "posting_group_request",
			ResourceID: id.String(), Before: groupRequestAudit(before), After: groupRequestAudit(after),
		})
	})
	return out, mapErr(err)
}

// ExecutePostingGroupRequest writes the group of an approved request, in the
// same database transaction that marks the request executed: all members and
// the status change commit together or not at all. The request row is locked
// FOR UPDATE, so of two concurrent executions the second waits and then
// replays the group already written. build rebuilds the group from the stored
// payload as of now; its fingerprint must still be the approved request_hash.
func (s *Store) ExecutePostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID, now time.Time, build func(payload []byte, now time.Time) (domain.PostingGroup, error)) (domain.PostingGroup, bool, error) {
	var out domain.PostingGroup
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		r, err := loadGroupRequestTx(ctx, tx, `id = $1`, id, true)
		if err != nil {
			return err
		}
		if r.Status == domain.AdjustmentExecuted {
			g, _, ok, err := loadGroupTx(ctx, tx, `id = $1`, *r.GroupID)
			if err == nil && !ok {
				err = fmt.Errorf("posting group %s: %w", *r.GroupID, app.ErrNotFound)
			}
			out, replayed = g, true
			return err
		}
		if r.Status != domain.AdjustmentApproved {
			return fmt.Errorf("%w: request %s is %s, not approved", domain.ErrAdjustmentState, r.ID, r.Status)
		}
		g, err := build(r.Payload, now)
		if err != nil {
			return err
		}
		fingerprint := groupFingerprint(g)
		if !bytes.Equal(fingerprint, r.RequestHash) {
			return fmt.Errorf("%w: the stored group no longer matches its request_hash", app.ErrConflict)
		}
		if _, err := tx.Exec(ctx, `UPDATE posting_group_requests SET status = 'executed', group_id = $2, updated_at = $3 WHERE id = $1`,
			id, g.ID, now); err != nil {
			return err
		}
		if err := createGroupTx(ctx, tx, g, fingerprint); err != nil {
			return err
		}
		out = g
		executed := r
		executed.Status, executed.GroupID = domain.AdjustmentExecuted, &g.ID
		after := groupRequestAudit(executed)
		after["group_id"] = g.ID
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "posting_group_request.execute", ResourceType: "posting_group_request",
			ResourceID: id.String(), Before: groupRequestAudit(r), After: after,
		})
	})
	return out, replayed, mapErr(err)
}
