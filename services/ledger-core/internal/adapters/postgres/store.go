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
	"log/slog"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Store implements app.Store on PostgreSQL. Every method opens a single
// tenant-scoped transaction (RLS via SET LOCAL app.tenant_id), so multi-step
// operations are atomic and cross-tenant access is impossible.
type Store struct {
	pool *pgxpool.Pool
}

// Compile-time check that Store satisfies the application port.
var _ app.Store = (*Store)(nil)

// NewStore wraps a pgx pool (search_path=ledger) as the persistence adapter.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// ---- shared helpers -----------------------------------------------------------

// constraintError is a sentinel that remembers which database constraint
// raised it. Error() is the sentinel's text only: the constraint name names a
// table or column, so it stays out of anything a client can read; tests and the
// log read it through errors.As.
type constraintError struct {
	err        error
	Constraint string
}

func (e constraintError) Error() string { return e.err.Error() }
func (e constraintError) Unwrap() error { return e.err }

// mapErr converts PostgreSQL error classes into application sentinels. The
// driver's message and constraint name never reach the returned text (see
// constraintError).
func mapErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation
			return constraintError{app.ErrConflict, pgErr.ConstraintName}
		case "23503": // foreign_key_violation
			return constraintError{app.ErrNotFound, pgErr.ConstraintName}
		case "23514": // check_violation
			if sentinel, ok := checkSentinels[pgErr.ConstraintName]; ok {
				return constraintError{sentinel, pgErr.ConstraintName}
			}
			slog.Warn("database check constraint rejected a request", "constraint", pgErr.ConstraintName)
			return constraintError{fmt.Errorf("%w: the request breaks a data rule", app.ErrValidation), pgErr.ConstraintName}
		}
	}
	return err
}

// checkSentinels maps the check_violation constraints raised by the period
// guards (migration 0016), the maker-checker guards (0018) and the transit
// attribution guard (0030) onto the domain
// errors the application raises for the same rules, so a writer that slips
// past the domain check gets the same typed answer.
var checkSentinels = map[string]error{
	"transaction_period_closed":            domain.ErrPeriodClosed,
	"transaction_adjustment_reference":     domain.ErrInvalidAdjustment,
	"accounting_periods_contiguous":        domain.ErrPeriodNotContiguous,
	"accounting_periods_forward_only":      domain.ErrPeriodBackward,
	"transaction_requires_approval":        domain.ErrApprovalRequired,
	"transactions_adjustment_not_draft":    domain.ErrInvalidAdjustment,
	"adjustment_approvals_not_maker":       domain.ErrSelfApproval,
	"adjustment_approvals_pending_only":    domain.ErrAdjustmentState,
	"adjustment_requests_forward_only":     domain.ErrAdjustmentState,
	"posting_group_approvals_not_maker":    domain.ErrSelfApproval,
	"posting_group_approvals_pending_only": domain.ErrAdjustmentState,
	"posting_group_requests_forward_only":  domain.ErrAdjustmentState,
	"posting_group_member_single_asset":    domain.ErrMixedAssetEntry,
	"ledger_transfer_eliminates":           domain.ErrTransferUnbalanced,
	"ledger_transfer_pair":                 domain.ErrInvalidTransfer,
	"ledger_transfers_two_ledgers":         domain.ErrInvalidTransfer,
	"movement_required":                    domain.ErrMovementRequired,
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// meta normalizes nil metadata so jsonb columns always store an object.
func meta(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// cursorArgs turns a keyset cursor into SQL arguments (NULLs on first page).
func cursorArgs(c httpx.Cursor) (any, any) {
	if c.IsZero() {
		return nil, nil
	}
	return c.CreatedAt, c.ID
}

// normalizeLimit clamps the fetch size. Handlers ask for page size + 1 (max
// httpx.MaxLimit+1) so the presence of a next page is known without an extra
// query; the clamp only guards direct programmatic callers.
func normalizeLimit(limit int) int {
	switch {
	case limit <= 0:
		return httpx.DefaultLimit + 1
	case limit > httpx.MaxLimit+1:
		return httpx.MaxLimit + 1
	default:
		return limit
	}
}

// insertOutbox serializes the event envelope and appends it to the outbox
// inside the caller's transaction: same commit as the business change.
func insertOutbox(ctx context.Context, tx pgx.Tx, topic string, tenantID uuid.UUID, payload any) error {
	env, err := events.NewEnvelope(topic, tenantID, payload)
	if err != nil {
		return err
	}
	body, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal envelope: %w", err)
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO outbox (tenant_id, topic, envelope) VALUES ($1, $2, $3)`,
		tenantID, topic, body)
	if err != nil {
		return fmt.Errorf("insert outbox: %w", err)
	}
	return nil
}

// ---- ledgers ------------------------------------------------------------------

// CreateLedger inserts a ledger.
func (s *Store) CreateLedger(ctx context.Context, l domain.Ledger) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, l.TenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO ledgers (id, tenant_id, name, description, environment, metadata, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			l.ID, l.TenantID, l.Name, l.Description, l.Environment, meta(l.Metadata), l.CreatedAt)
		return err
	})
	return mapErr(err)
}

const ledgerColumns = `id, tenant_id, name, description, environment, metadata, created_at,
	metadata_transaction_keys, metadata_account_keys, require_fx_quote, loss_allocation,
	extract(epoch FROM stale_movement_after)::bigint, step_up_thresholds, auto_approve_reconciliation`

func scanLedger(row pgx.Row) (domain.Ledger, error) {
	var l domain.Ledger
	var loss *string
	var staleSecs *int64
	err := row.Scan(&l.ID, &l.TenantID, &l.Name, &l.Description, &l.Environment, &l.Metadata, &l.CreatedAt,
		&l.MetadataPolicy.TransactionKeys, &l.MetadataPolicy.AccountKeys, &l.RequireFXQuote, &loss, &staleSecs,
		&l.StepUpThresholds, &l.AutoApproveReconciliation)
	if loss != nil {
		l.LossAllocation = domain.LossAllocation(*loss)
	}
	if staleSecs != nil {
		l.StaleMovementAfter = time.Duration(*staleSecs) * time.Second
	}
	return l, err
}

// SetLossAllocation sets the ledger's loss_allocation (ADR-020 §6), audited
// as ledger.custody_policy.update. Like SetFXPolicy it locks the ledger FOR
// UPDATE; setting the rule the ledger already has is a no-op.
func (s *Store) SetLossAllocation(ctx context.Context, tenantID, ledgerID uuid.UUID, rule domain.LossAllocation) (domain.Ledger, error) {
	var out domain.Ledger
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanLedger(tx.QueryRow(ctx,
			`SELECT `+ledgerColumns+` FROM ledgers WHERE id = $1 FOR UPDATE`, ledgerID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		out = before
		if before.LossAllocation == rule {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE ledgers SET loss_allocation = $2 WHERE id = $1`, ledgerID, string(rule)); err != nil {
			return err
		}
		out.LossAllocation = rule
		// before is null the first time: the rule was never configured.
		var prev *string
		if before.LossAllocation != "" {
			p := string(before.LossAllocation)
			prev = &p
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "ledger.custody_policy.update", ResourceType: "ledger", ResourceID: ledgerID.String(),
			Before: map[string]*string{"loss_allocation": prev},
			After:  map[string]string{"loss_allocation": string(rule)},
		})
	})
	return out, mapErr(err)
}

// SetMovementPolicy sets the ledger's stale_movement_after (ADR-019 §8); zero
// turns the check off. Audited as ledger.movement_policy.update; setting the
// value the ledger already has is a no-op.
func (s *Store) SetMovementPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, staleAfter time.Duration) (domain.Ledger, error) {
	var out domain.Ledger
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanLedger(tx.QueryRow(ctx,
			`SELECT `+ledgerColumns+` FROM ledgers WHERE id = $1 FOR UPDATE`, ledgerID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		out = before
		if before.StaleMovementAfter == staleAfter {
			return nil
		}
		if _, err := tx.Exec(ctx,
			`UPDATE ledgers SET stale_movement_after = $2::bigint * interval '1 second' WHERE id = $1`,
			ledgerID, staleSeconds(staleAfter)); err != nil {
			return err
		}
		out.StaleMovementAfter = staleAfter
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "ledger.movement_policy.update", ResourceType: "ledger", ResourceID: ledgerID.String(),
			Before: map[string]*int64{"stale_movement_after_seconds": staleSeconds(before.StaleMovementAfter)},
			After:  map[string]*int64{"stale_movement_after_seconds": staleSeconds(staleAfter)},
		})
	})
	return out, mapErr(err)
}

// staleSeconds is stale_movement_after in whole seconds, nil when off.
func staleSeconds(d time.Duration) *int64 {
	if d == 0 {
		return nil
	}
	secs := int64(d / time.Second)
	return &secs
}

// SetStepUpPolicy replaces the ledger's step_up_thresholds (ADR-030), audited
// as ledger.step_up_policy.update. A person who has not stepped up may turn
// the policy on, but not change or remove one that is on.
func (s *Store) SetStepUpPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, t domain.StepUpThresholds) (domain.Ledger, error) {
	var out domain.Ledger
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanLedger(tx.QueryRow(ctx,
			`SELECT `+ledgerColumns+` FROM ledgers WHERE id = $1 FOR UPDATE`, ledgerID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		out = before
		if maps.Equal(before.StepUpThresholds, t) {
			return nil
		}
		if len(before.StepUpThresholds) > 0 && app.StepUpPending(ctx) {
			return fmt.Errorf("%w: changing an active step-up policy", app.ErrStepUpRequired)
		}
		if _, err := tx.Exec(ctx, `UPDATE ledgers SET step_up_thresholds = $2 WHERE id = $1`, ledgerID, t); err != nil {
			return err
		}
		out.StepUpThresholds = t
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "ledger.step_up_policy.update", ResourceType: "ledger", ResourceID: ledgerID.String(),
			Before: map[string]domain.StepUpThresholds{"step_up_thresholds": before.StepUpThresholds},
			After:  map[string]domain.StepUpThresholds{"step_up_thresholds": t},
		})
	})
	return out, mapErr(err)
}

// checkStepUp refuses to post postings that reach the ledger's step-up
// threshold when the request comes from a person who has not stepped up
// (ADR-030). It reads nothing for machine credentials and background work.
func checkStepUp(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID, postings []domain.Posting) error {
	if !app.StepUpPending(ctx) {
		return nil
	}
	var t domain.StepUpThresholds
	if err := tx.QueryRow(ctx, `SELECT step_up_thresholds FROM ledgers WHERE id = $1`, ledgerID).Scan(&t); err != nil {
		return err
	}
	if asset, ok := t.Reached(postings); ok {
		return fmt.Errorf("%w: the amount in %s reaches the ledger's step-up threshold", app.ErrStepUpRequired, asset)
	}
	return nil
}

// SetFXPolicy turns the ledger's require_fx_quote on or off (ADR-018). Like
// SetMetadataPolicy it locks the ledger FOR UPDATE, so it waits for the
// movements in flight and every movement that commits after it was judged by
// it. Setting the value the ledger already has is a no-op.
func (s *Store) SetFXPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, require bool) (domain.Ledger, error) {
	var out domain.Ledger
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanLedger(tx.QueryRow(ctx,
			`SELECT `+ledgerColumns+` FROM ledgers WHERE id = $1 FOR UPDATE`, ledgerID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		out = before
		if before.RequireFXQuote == require {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE ledgers SET require_fx_quote = $2 WHERE id = $1`, ledgerID, require); err != nil {
			return err
		}
		out.RequireFXQuote = require
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "ledger.fx_policy.update", ResourceType: "ledger", ResourceID: ledgerID.String(),
			Before: map[string]bool{"require_fx_quote": before.RequireFXQuote},
			After:  map[string]bool{"require_fx_quote": require},
		})
	})
	return out, mapErr(err)
}

// SetAdjustmentPolicy turns the ledger's reconciliation auto-approval rule
// on or off (6.20). Like SetFXPolicy it locks the ledger FOR UPDATE, so it
// waits for the requests being created (FOR KEY SHARE) and every later one
// is judged by the new value. Audited; setting the current value is a no-op.
func (s *Store) SetAdjustmentPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, autoApprove bool) (domain.Ledger, error) {
	var out domain.Ledger
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanLedger(tx.QueryRow(ctx,
			`SELECT `+ledgerColumns+` FROM ledgers WHERE id = $1 FOR UPDATE`, ledgerID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		out = before
		if before.AutoApproveReconciliation == autoApprove {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE ledgers SET auto_approve_reconciliation = $2 WHERE id = $1`, ledgerID, autoApprove); err != nil {
			return err
		}
		out.AutoApproveReconciliation = autoApprove
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "ledger.adjustment_policy.update", ResourceType: "ledger", ResourceID: ledgerID.String(),
			Before: map[string]bool{"auto_approve_reconciliation": before.AutoApproveReconciliation},
			After:  map[string]bool{"auto_approve_reconciliation": autoApprove},
		})
	})
	return out, mapErr(err)
}

// requiresFXQuote reads the ledger's require_fx_quote. The caller already
// holds the ledger lock (lockLedger), so the value read is the one every
// concurrent SetFXPolicy has to wait behind.
func requiresFXQuote(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID) (bool, error) {
	var require bool
	err := tx.QueryRow(ctx, `SELECT require_fx_quote FROM ledgers WHERE id = $1`, ledgerID).Scan(&require)
	return require, err
}

// SetMetadataPolicy replaces the ledger's metadata allowlists. FOR UPDATE
// conflicts with the FOR KEY SHARE every movement and account creation takes
// on the ledger (lockLedgerPolicy), so the change waits for the writes in
// flight and every write that commits after it was judged by it.
func (s *Store) SetMetadataPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, p domain.MetadataPolicy) (domain.Ledger, error) {
	var out domain.Ledger
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanLedger(tx.QueryRow(ctx,
			`SELECT `+ledgerColumns+` FROM ledgers WHERE id = $1 FOR UPDATE`, ledgerID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		out = before
		if before.MetadataPolicy.Equal(p) {
			return nil
		}
		if _, err := tx.Exec(ctx,
			`UPDATE ledgers SET metadata_transaction_keys = $2, metadata_account_keys = $3 WHERE id = $1`,
			ledgerID, p.TransactionKeys, p.AccountKeys); err != nil {
			return err
		}
		out.MetadataPolicy = p
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "ledger.metadata_policy.update", ResourceType: "ledger", ResourceID: ledgerID.String(),
			Before: before.MetadataPolicy, After: p,
		})
	})
	return out, mapErr(err)
}

// GetLedger fetches one ledger; RLS guarantees tenant scoping.
func (s *Store) GetLedger(ctx context.Context, tenantID, id uuid.UUID) (domain.Ledger, error) {
	var out domain.Ledger
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		l, err := scanLedger(tx.QueryRow(ctx,
			`SELECT `+ledgerColumns+` FROM ledgers WHERE id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", id, app.ErrNotFound)
		}
		out = l
		return err
	})
	return out, err
}

// ListLedgers pages through ledgers, newest first.
func (s *Store) ListLedgers(ctx context.Context, tenantID uuid.UUID, page app.Page) ([]domain.Ledger, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var out []domain.Ledger
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+ledgerColumns+`
			FROM ledgers
			WHERE ($1::timestamptz IS NULL OR (created_at, id) < ($1, $2::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $3`, cAt, cID, normalizeLimit(page.Limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanLedger(rows)
			if err != nil {
				return err
			}
			out = append(out, l)
		}
		return rows.Err()
	})
	return out, err
}

// ---- accounts -----------------------------------------------------------------

// lockLedger locks the ledger row and reports ErrNotFound when it does not
// exist. Movements (transactions, holds) take it FOR KEY SHARE — the lock the
// foreign key from transactions/holds takes anyway, so they never wait on each
// other — and account creation under a path takes it FOR UPDATE, which
// conflicts with it. That serialises "is this account a parent?" against
// "does this parent have activity?" without a lock per ancestor, including an
// ancestor created concurrently with its own child.
func lockLedger(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID, mode string) error {
	_, err := lockLedgerPolicy(ctx, tx, ledgerID, mode)
	return err
}

// lockLedgerPolicy is lockLedger that also returns the ledger's metadata
// allowlists, read under the lock (see SetMetadataPolicy).
func lockLedgerPolicy(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID, mode string) (domain.MetadataPolicy, error) {
	var p domain.MetadataPolicy
	err := tx.QueryRow(ctx, `SELECT metadata_transaction_keys, metadata_account_keys FROM ledgers WHERE id = $1 FOR `+mode,
		ledgerID).Scan(&p.TransactionKeys, &p.AccountKeys)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
	}
	return p, err
}

// CreateAccount inserts an account after checking that its ledger exists.
// When the path places it under existing accounts, those become aggregates;
// that is refused if any of them already has postings or active holds, since
// it could then never move them again.
func (s *Store) CreateAccount(ctx context.Context, a domain.Account) (domain.Account, error) {
	var out domain.Account
	err := pgxutil.WithTenantTx(ctx, s.pool, a.TenantID, func(tx pgx.Tx) error {
		mode := "KEY SHARE"
		if len(domain.AncestorPaths(a.Path)) > 0 {
			mode = "UPDATE"
		}
		policy, err := lockLedgerPolicy(ctx, tx, a.LedgerID, mode)
		if err != nil {
			return err
		}
		if err := domain.CheckAllowedKeys(a.Metadata, policy.AccountKeys); err != nil {
			return err
		}
		out, err = insertAccountTx(ctx, tx, a)
		return err
	})
	return out, mapErr(err)
}

// insertAccountTx inserts a under a ledger lock the caller holds (FOR UPDATE
// when the path has ancestors), refusing to turn an account with postings or
// active holds into a parent.
func insertAccountTx(ctx context.Context, tx pgx.Tx, a domain.Account) (domain.Account, error) {
	liquidity := a.Liquidity
	if liquidity == "" {
		liquidity = domain.LiquidityLiquid
	}
	fundClass := a.FundClass
	if fundClass == "" {
		fundClass = domain.DefaultFundClass(a.Type)
	}
	if ancestors := domain.AncestorPaths(a.Path); len(ancestors) > 0 {
		var busy string
		err := tx.QueryRow(ctx, `
			SELECT a.path FROM accounts a
			WHERE a.ledger_id = $1 AND a.path = ANY($2)
			  AND (EXISTS (SELECT 1 FROM postings p WHERE p.account_id = a.id)
			       OR EXISTS (SELECT 1 FROM holds h WHERE h.account_id = a.id AND h.status = 'active'))
			ORDER BY length(a.path)
			LIMIT 1`, a.LedgerID, ancestors).Scan(&busy)
		if err == nil {
			return domain.Account{}, fmt.Errorf("%w: %s cannot become a parent of %s", domain.ErrParentHasActivity, busy, a.Path)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return domain.Account{}, err
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO accounts (id, tenant_id, ledger_id, name, path, type, normal_balance, status, allow_negative, fund_class, liquidity, transit, suspense, metadata, created_at, provider, claim_provider)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, NULLIF($16, ''), NULLIF($17, ''))`,
		a.ID, a.TenantID, a.LedgerID, a.Name, a.Path, string(a.Type), string(a.NormalBalance),
		a.Status, a.AllowNegative, string(fundClass), string(liquidity), a.Transit, a.Suspense, meta(a.Metadata), a.CreatedAt, a.Provider, a.ClaimProvider); err != nil {
		return domain.Account{}, err
	}
	return getAccountTx(ctx, tx, a.ID)
}

// accountColumns selects an account row from an unaliased `accounts`. The
// last column derives Postable: no other account of the ledger lives under
// this path. Descendants of P are the paths in [P || ':', P || ';') under the
// "C" collation (';' is the byte after ':'), served by
// accounts_ledger_path_c_idx.
const accountColumns = `id, tenant_id, ledger_id, name, path, type, normal_balance, status, allow_negative, fund_class, liquidity, transit, suspense, metadata, created_at,
	COALESCE(provider, ''), COALESCE(claim_provider, ''),
	COALESCE(freeze_mode, ''), COALESCE(freeze_reason, ''), COALESCE(freeze_case_ref, ''),
	NOT EXISTS (SELECT 1 FROM accounts c WHERE c.ledger_id = accounts.ledger_id
		AND c.path COLLATE "C" >= accounts.path || ':' AND c.path COLLATE "C" < accounts.path || ';') AS postable`

func scanAccount(row pgx.Row) (domain.Account, error) {
	var a domain.Account
	var typ, nb, fc, lq, fm string
	err := row.Scan(&a.ID, &a.TenantID, &a.LedgerID, &a.Name, &a.Path, &typ, &nb, &a.Status, &a.AllowNegative, &fc, &lq, &a.Transit, &a.Suspense, &a.Metadata, &a.CreatedAt, &a.Provider, &a.ClaimProvider, &fm, &a.FreezeReason, &a.FreezeCaseRef, &a.Postable)
	a.Type = domain.AccountType(typ)
	a.NormalBalance = domain.NormalBalance(nb)
	a.FundClass = domain.FundClass(fc)
	a.Liquidity = domain.Liquidity(lq)
	a.FreezeMode = domain.FreezeMode(fm)
	return a, err
}

func getAccountTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (domain.Account, error) {
	return getAccountLockedTx(ctx, tx, id, "")
}

// getAccountLockedTx reads one account with an optional row lock clause
// ("FOR SHARE" for a movement, "FOR UPDATE" for a change of its controls).
func getAccountLockedTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, lock string) (domain.Account, error) {
	a, err := scanAccount(tx.QueryRow(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE id = $1 `+lock, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Account{}, fmt.Errorf("account %s: %w", id, app.ErrNotFound)
	}
	return a, err
}

// GetAccount fetches one account.
func (s *Store) GetAccount(ctx context.Context, tenantID, id uuid.UUID) (domain.Account, error) {
	var out domain.Account
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		a, err := getAccountTx(ctx, tx, id)
		out = a
		return err
	})
	return out, err
}

// ListAccounts pages through accounts, newest first, optionally filtered by
// ledger and type.
func (s *Store) ListAccounts(ctx context.Context, tenantID uuid.UUID, filter app.AccountFilter, page app.Page) ([]domain.Account, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var ledgerID any
	if filter.LedgerID != nil {
		ledgerID = *filter.LedgerID
	}
	var typ any
	if filter.Type != nil {
		typ = string(*filter.Type)
	}
	var out []domain.Account
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+accountColumns+`
			FROM accounts
			WHERE ($1::uuid IS NULL OR ledger_id = $1)
			  AND ($2::text IS NULL OR type = $2)
			  AND ($3::timestamptz IS NULL OR (created_at, id) < ($3, $4::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $5`, ledgerID, typ, cAt, cID, normalizeLimit(page.Limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// UpdateAccount changes an account's status, overdraft policy and/or fund
// class.
//
// The account row is locked FOR UPDATE. Every movement reads the accounts it
// touches FOR SHARE (lockPostingAccounts, CreateHold), so this waits for the
// postings and holds already in flight on the account to commit, and new ones
// wait for this change: a freeze never lands between a movement's status
// check and its commit, and the emptiness check of a close reads balances no
// movement can change until the close commits.
//
// Like a movement, it first takes the ledger FOR KEY SHARE and only then
// reads the account, so Postable is settled against a concurrent child
// creation (which locks the ledger FOR UPDATE; see lockLedger) and the lock
// order — ledger, then account — is the same as every movement's.
func (s *Store) UpdateAccount(ctx context.Context, tenantID, id uuid.UUID, u domain.AccountUpdate, now time.Time) (domain.Account, error) {
	var out domain.Account
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		peek, err := getAccountTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := lockLedger(ctx, tx, peek.LedgerID, "KEY SHARE"); err != nil {
			return err
		}
		before, err := getAccountLockedTx(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		// Only a postable (leaf) account can be changed, so its own rows are
		// all there is to check.
		balances, err := loadOwnBalancesTx(ctx, tx, id)
		if err != nil {
			return err
		}
		after, changed, err := before.Apply(u, balances)
		if err != nil {
			return err
		}
		out = after
		if !changed {
			return nil
		}
		return writeAccountControlsTx(ctx, tx, tenantID, before, after, now)
	})
	return out, mapErr(err)
}

// writeAccountControlsTx stores a change of an account's controls the caller
// has locked and judged with Account.Apply: the row, its audit row and its
// ledger.account.updated event.
func writeAccountControlsTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, before, after domain.Account, now time.Time) error {
	if _, err := tx.Exec(ctx,
		`UPDATE accounts SET status = $2, allow_negative = $3, fund_class = $4, liquidity = $5,
			freeze_mode = NULLIF($6, ''), freeze_reason = NULLIF($7, ''), freeze_case_ref = NULLIF($8, ''), suspense = $9 WHERE id = $1`,
		after.ID, after.Status, after.AllowNegative, string(after.FundClass), string(after.Liquidity),
		string(after.FreezeMode), after.FreezeReason, after.FreezeCaseRef, after.Suspense); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		TenantID: tenantID, Action: "account.update", ResourceType: "account", ResourceID: after.ID.String(),
		Before: accountControls(before), After: accountControls(after),
	}); err != nil {
		return err
	}
	return insertOutbox(ctx, tx, events.TopicAccountUpdated, tenantID,
		app.NewAccountUpdatedEvent(before, after, now))
}

// FreezeSubtree freezes (or unfreezes) the account and every account under its
// path in ONE database transaction, so no movement commits between the first
// leaf and the last (6.17, ADR-020 §4).
//
// Lock order is the one every movement uses: the ledger FOR KEY SHARE (a
// concurrent child creation, which takes it FOR UPDATE, waits, so no leaf
// appears mid-freeze), then the account rows FOR UPDATE in id order. A posting
// holds its accounts FOR SHARE, so the freeze waits for the ones in flight and
// the ones that arrive afterwards wait and then see the new state.
//
// Closed accounts are left as they are. Each account that changes gets its
// own account.freeze / account.unfreeze audit row and ledger.account.updated
// event; one that is already in the requested state gets neither, so a retry
// is a no-op. The result is every account of the subtree after the change.
func (s *Store) FreezeSubtree(ctx context.Context, tenantID, id uuid.UUID, c domain.FreezeChange, now time.Time) ([]domain.Account, error) {
	var out []domain.Account
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		root, err := getAccountTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := lockLedger(ctx, tx, root.LedgerID, "KEY SHARE"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT `+accountColumns+` FROM accounts
			WHERE id = $1
			   OR (ledger_id = $2 AND path COLLATE "C" >= $3::text || ':' AND path COLLATE "C" < $3::text || ';')
			ORDER BY id FOR UPDATE`, id, root.LedgerID, root.Path)
		if err != nil {
			return err
		}
		var locked []domain.Account
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				rows.Close()
				return err
			}
			locked = append(locked, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		out, err = freezeLocked(ctx, tx, tenantID, locked, c, now, map[string]any{"root_account_id": id})
		return err
	})
	return out, mapErr(err)
}

// OnboardAccounts creates the missing accounts of specs under one ledger lock
// (6.5): a repeat call finds them and creates nothing, so two concurrent calls
// cannot both insert. An existing account of another shape fails the whole
// call before anything is written.
func (s *Store) OnboardAccounts(ctx context.Context, tenantID, ledgerID uuid.UUID, specs []domain.Account) ([]app.OnboardedAccount, error) {
	out := make([]app.OnboardedAccount, 0, len(specs))
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		if _, err := lockLedgerPolicy(ctx, tx, ledgerID, "UPDATE"); err != nil {
			return err
		}
		for _, want := range specs {
			have, err := scanAccount(tx.QueryRow(ctx, `SELECT `+accountColumns+` FROM accounts WHERE ledger_id = $1 AND path = $2`, ledgerID, want.Path))
			switch {
			case err == nil:
				if !have.SameShape(want) {
					return fmt.Errorf("account %s exists as %s/%s/%s provider %q, not the %s/%s/%s provider %q that onboarding creates: %w",
						want.Path, have.Type, have.FundClass, have.Liquidity, have.Provider, want.Type, want.FundClass, want.Liquidity, want.Provider, app.ErrInvalidState)
				}
				out = append(out, app.OnboardedAccount{Account: have})
			case errors.Is(err, pgx.ErrNoRows):
				a, err := insertAccountTx(ctx, tx, want)
				if err != nil {
					return err
				}
				out = append(out, app.OnboardedAccount{Account: a, Created: true})
			default:
				return err
			}
		}
		// A parent was read before its leaves existed: refresh postable.
		for i := range out {
			a, err := getAccountTx(ctx, tx, out[i].Account.ID)
			if err != nil {
				return err
			}
			out[i].Account = a
		}
		return nil
	})
	return out, mapErr(err)
}

// FreezeProvider freezes (or unfreezes) every asset and liability account of
// the ledger that identifies provider P (accounts.provider: custody,
// receivable, payable) in ONE transaction, with the locks and the audit trail
// of FreezeSubtree. The holders' wallets do not carry P's name and stay as they
// are (6.26, ADR-020 §4). An unknown provider is not found.
//
// ponytail: the provider's accounts are picked by reading every asset and
// liability account of the ledger. Fine for thousands; give accounts a stored
// provider column (6.6) and filter in SQL if a ledger ever has millions.
func (s *Store) FreezeProvider(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string, c domain.FreezeChange, now time.Time) ([]domain.Account, error) {
	var out []domain.Account
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		// Under the ledger lock no account appears (or turns into a parent)
		// between the selection and the row locks, and the rule cannot change
		// (SetLossAllocation takes the ledger FOR UPDATE).
		var rule string
		err := tx.QueryRow(ctx, `SELECT COALESCE(loss_allocation, '') FROM ledgers WHERE id = $1 FOR KEY SHARE`, ledgerID).Scan(&rule)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		// Under by_provider the freeze also moves the holders' traced portions
		// at P (ADR-020 §4). The ledger FOR UPDATE waits for the writes in
		// flight and keeps new ones out until commit, so the fold and the move
		// see the same books.
		claim := !c.Unfreeze && domain.LossAllocation(rule) == domain.LossByProvider
		if claim {
			if err := lockLedger(ctx, tx, ledgerID, "UPDATE"); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `SELECT `+accountColumns+` FROM accounts
			WHERE ledger_id = $1 AND type IN ('asset', 'liability')`, ledgerID)
		if err != nil {
			return err
		}
		var ids []uuid.UUID
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				rows.Close()
				return err
			}
			if a.Provider == provider {
				ids = append(ids, a.ID)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return fmt.Errorf("provider %q has no accounts in ledger %s: %w", provider, ledgerID, app.ErrNotFound)
		}
		locked, err := lockAccountsInOrder(ctx, tx, ids)
		if err != nil {
			return err
		}
		out, err = freezeLocked(ctx, tx, tenantID, locked, c, now, map[string]any{"provider": provider, "ledger_id": ledgerID})
		if err != nil || !claim {
			return err
		}
		claims, err := moveProviderClaimsTx(ctx, tx, tenantID, ledgerID, provider, c, now)
		out = append(out, claims...)
		return err
	})
	return out, mapErr(err)
}

// moveProviderClaimsTx moves each holder's traced portion at P out of its
// wallet into liabilities:holder:<h>:provider_claim:<P> (created when
// missing) in one transaction, and freezes the claim accounts (6.26, ADR-020
// §4). The wallet legs come from the holder's postable customer liabilities,
// available first, each capped at what it has free of holds; held money stays
// where it is. The transaction carries the freeze reason as frozen_override,
// so a holder frozen on its own is moved too. The caller holds the ledger FOR
// UPDATE. Returns the claim accounts after the freeze.
func moveProviderClaimsTx(ctx context.Context, tx pgx.Tx, tenantID, ledgerID uuid.UUID, provider string, c domain.FreezeChange, now time.Time) ([]domain.Account, error) {
	accts, postings, err := providerTraceTx(ctx, tx, ledgerID, nil)
	if err != nil {
		return nil, err
	}
	claims := domain.TracedClaims(accts, postings, provider)
	if len(claims) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT `+accountColumns+` FROM accounts
		WHERE ledger_id = $1 AND type = 'liability' AND fund_class = 'customer' AND NOT transit ORDER BY path`, ledgerID)
	if err != nil {
		return nil, err
	}
	wallets := map[string][]domain.Account{}
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		h, named := domain.HolderOf(a.Path, a.Metadata)
		if a.Postable && named && a.Provider == "" && a.ClaimProvider == "" {
			wallets[h] = append(wallets[h], a)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, ws := range wallets {
		sort.SliceStable(ws, func(i, j int) bool {
			return strings.HasSuffix(ws[i].Path, ":available") && !strings.HasSuffix(ws[j].Path, ":available")
		})
	}
	var legs []domain.Posting
	claimAccts := map[string]domain.Account{}
	for _, cl := range claims {
		left := cl.Amount
		for _, w := range wallets[cl.Holder] {
			bals, err := loadOwnBalancesTx(ctx, tx, w.ID)
			if err != nil {
				return nil, err
			}
			for _, b := range bals {
				if take := min(left, b.Available(w.NormalBalance)); b.Asset == cl.Asset && take > 0 {
					legs = append(legs, domain.Posting{ID: uuid.New(), AccountID: w.ID, Direction: domain.DirectionDebit,
						Amount: money.Amount{Asset: cl.Asset, Units: take}})
					left -= take
				}
			}
		}
		moved := cl.Amount - left
		if moved == 0 {
			continue
		}
		ca, ok := claimAccts[cl.Holder]
		if !ok {
			if ca, err = providerClaimAccountTx(ctx, tx, tenantID, ledgerID, cl.Holder, provider, now); err != nil {
				return nil, err
			}
			claimAccts[cl.Holder] = ca
		}
		legs = append(legs, domain.Posting{ID: uuid.New(), AccountID: ca.ID, Direction: domain.DirectionCredit,
			Amount: money.Amount{Asset: cl.Asset, Units: moved}})
	}
	if len(legs) == 0 {
		return nil, nil
	}
	t := domain.Transaction{ID: uuid.New(), TenantID: tenantID, LedgerID: ledgerID,
		Reference: "provider_claim:" + provider, Description: "freeze of provider " + provider + ": " + c.Reason,
		Status: domain.TransactionPosted, EffectiveAt: now, PostedAt: &now, CreatedAt: now,
		Postings: legs, FrozenOverrideReason: c.Reason}
	t.IdempotencyKey = "provider_claim:" + t.ID.String()
	if _, _, err := createTransactionTx(ctx, tx, t, transactionFingerprint(t), txOpts{noStepUp: true}); err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(claimAccts))
	for _, a := range claimAccts {
		ids = append(ids, a.ID)
	}
	locked, err := lockAccountsInOrder(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	return freezeLocked(ctx, tx, tenantID, locked,
		domain.FreezeChange{Mode: domain.FreezeAll, Reason: c.Reason, CaseRef: c.CaseRef}, now,
		map[string]any{"provider": provider, "ledger_id": ledgerID, "provider_claim": true})
}

// providerClaimAccountTx returns holder h's provider_claim account for P,
// creating it (customer-class liability) when the ledger has none.
func providerClaimAccountTx(ctx context.Context, tx pgx.Tx, tenantID, ledgerID uuid.UUID, holder, provider string, now time.Time) (domain.Account, error) {
	path := domain.ProviderClaimPath(holder, provider)
	a, err := scanAccount(tx.QueryRow(ctx, `SELECT `+accountColumns+` FROM accounts WHERE ledger_id = $1 AND path = $2`, ledgerID, path))
	if !errors.Is(err, pgx.ErrNoRows) {
		return a, err
	}
	return insertAccountTx(ctx, tx, domain.Account{ID: uuid.New(), TenantID: tenantID, LedgerID: ledgerID, Name: path, Path: path,
		Type: domain.AccountLiability, NormalBalance: domain.NormalCredit, Status: "active",
		FundClass: domain.FundCustomer, ClaimProvider: provider, CreatedAt: now})
}

// ProviderCustody returns the one account that is P's custody in the ledger: a
// leaf asset account that identifies P (accounts.provider), is customer-class
// and liquid, the same accounts ProviderExposures counts as custody (6.4). It is
// ErrNotFound with none and ErrInvalidState with several. Status is not
// filtered: a frozen custody is refused later, by the hold itself.
func (s *Store) ProviderCustody(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string) (domain.Account, error) {
	var found []domain.Account
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+accountColumns+` FROM accounts
			WHERE ledger_id = $1 AND type = 'asset'`, ledgerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var cands []domain.Account
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				return err
			}
			if a.Provider == provider &&
				a.FundClass == domain.FundCustomer && a.Liquidity == domain.LiquidityLiquid {
				cands = append(cands, a)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		found = domain.Leaves(cands)
		return nil
	})
	if err != nil {
		return domain.Account{}, mapErr(err)
	}
	switch len(found) {
	case 0:
		return domain.Account{}, fmt.Errorf("provider %q has no custody account in ledger %s: %w", provider, ledgerID, app.ErrNotFound)
	case 1:
		return found[0], nil
	}
	return domain.Account{}, fmt.Errorf("provider %q has %d custody accounts in ledger %s; name the account with POST /v1/holds: %w", provider, len(found), ledgerID, app.ErrInvalidState)
}

// lockAccountsInOrder reads the accounts FOR UPDATE in id order, the lock
// order every movement uses.
func lockAccountsInOrder(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) ([]domain.Account, error) {
	rows, err := tx.Query(ctx, `SELECT `+accountColumns+` FROM accounts WHERE id = ANY($1) ORDER BY id FOR UPDATE`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var locked []domain.Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		locked = append(locked, a)
	}
	return locked, rows.Err()
}

// freezeLocked applies c to accounts the caller holds FOR UPDATE. Each one that
// changes gets its own audit row and ledger.account.updated event; one already
// in the requested state gets neither. scope is recorded in every row (the
// root account, or the provider) so a bulk freeze can be told from a single one.
func freezeLocked(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, locked []domain.Account, c domain.FreezeChange, now time.Time, scope map[string]any) ([]domain.Account, error) {
	action := "account.freeze"
	if c.Unfreeze {
		action = "account.unfreeze"
	}
	out := make([]domain.Account, 0, len(locked))
	for _, before := range locked {
		after, changed := before.Freeze(c)
		out = append(out, after)
		if !changed {
			continue
		}
		if _, err := tx.Exec(ctx, `
			UPDATE accounts SET status = $2, freeze_mode = NULLIF($3, ''), freeze_reason = NULLIF($4, ''), freeze_case_ref = NULLIF($5, '')
			WHERE id = $1`,
			after.ID, after.Status, string(after.FreezeMode), after.FreezeReason, after.FreezeCaseRef); err != nil {
			return nil, err
		}
		if err := audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: action, ResourceType: "account", ResourceID: after.ID.String(),
			Before: freezeState(before, nil, nil),
			After:  freezeState(after, &c, scope),
		}); err != nil {
			return nil, err
		}
		ev := app.NewAccountUpdatedEvent(before, after, now)
		ev.Reason, ev.CaseRef = c.Reason, c.CaseRef
		// ponytail: one outbox row per changed account; batch if a subtree ever has hundreds.
		if err := insertOutbox(ctx, tx, events.TopicAccountUpdated, tenantID, ev); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// freezeState is the audited freeze state of an account; with the change that
// made it, also the reason, the case and the scope of the call (the account it
// was made on, or the provider).
func freezeState(a domain.Account, c *domain.FreezeChange, scope map[string]any) map[string]any {
	m := map[string]any{"status": a.Status}
	if a.FreezeMode != "" {
		m["freeze_mode"] = a.FreezeMode
	}
	if c != nil {
		for k, v := range scope {
			m[k] = v
		}
		m["reason"] = c.Reason
		if c.CaseRef != "" {
			m["case_ref"] = c.CaseRef
		}
	}
	return m
}

// accountControls is the audited state of an account: the fields PATCH changes.
func accountControls(a domain.Account) map[string]any {
	return map[string]any{"status": a.Status, "allow_negative": a.AllowNegative, "fund_class": a.FundClass, "liquidity": a.Liquidity, "suspense": a.Suspense}
}

// loadOwnBalancesTx returns one Balance row per asset the account itself has
// touched; unlike GetBalances it never sums a subtree.
func loadOwnBalancesTx(ctx context.Context, tx pgx.Tx, accountID uuid.UUID) ([]domain.Balance, error) {
	rows, err := tx.Query(ctx, `
		SELECT asset, posted_debits, posted_credits, pending_debits, pending_credits, held, version
		FROM account_balances
		WHERE account_id = $1
		ORDER BY asset`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var balances []domain.Balance
	for rows.Next() {
		var b domain.Balance
		if err := rows.Scan(&b.Asset, &b.PostedDebits, &b.PostedCredits,
			&b.PendingDebits, &b.PendingCredits, &b.Held, &b.Version); err != nil {
			return nil, err
		}
		balances = append(balances, b)
	}
	return balances, rows.Err()
}

// GetBalances returns the account plus one Balance row per asset.
func (s *Store) GetBalances(ctx context.Context, tenantID, accountID uuid.UUID) (domain.Account, []domain.Balance, error) {
	var account domain.Account
	var balances []domain.Balance
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		a, err := getAccountTx(ctx, tx, accountID)
		if err != nil {
			return err
		}
		account = a
		// A leaf reads its own rows. An aggregate reads its whole subtree —
		// itself included, which only matters for a parent that had postings
		// before children existed — and sums it below; nothing is stored twice.
		rows, err := tx.Query(ctx, `
			SELECT b.asset, b.posted_debits, b.posted_credits, b.pending_debits, b.pending_credits, b.held, b.version
			FROM account_balances b
			JOIN accounts c ON c.id = b.account_id
			WHERE c.id = $1
			   OR (NOT $2::boolean AND c.ledger_id = $3
			       AND c.path COLLATE "C" >= $4::text || ':' AND c.path COLLATE "C" < $4::text || ';')
			ORDER BY b.asset`, a.ID, a.Postable, a.LedgerID, a.Path)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b domain.Balance
			if err := rows.Scan(&b.Asset, &b.PostedDebits, &b.PostedCredits,
				&b.PendingDebits, &b.PendingCredits, &b.Held, &b.Version); err != nil {
				return err
			}
			balances = append(balances, b)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if !a.Postable {
			balances = domain.AggregateBalances(balances)
		}
		return nil
	})
	return account, balances, err
}

// ListEntries pages through the postings that hit an account, newest first.
func (s *Store) ListEntries(ctx context.Context, tenantID, accountID uuid.UUID, asset string, meta *app.MetadataMatch, page app.Page) ([]domain.Entry, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var assetArg any
	if asset != "" {
		assetArg = asset
	}
	var out []domain.Entry
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		acc, err := getAccountTx(ctx, tx, accountID)
		if err != nil {
			return err
		}
		// A parent account lists the entries of its whole subtree.
		args := []any{assetArg, cAt, cID, normalizeLimit(page.Limit), acc.LedgerID, acc.ID, acc.Path}
		extra := ""
		if meta != nil {
			args = append(args, metaContains(meta))
			extra = fmt.Sprintf(` AND transaction_id IN (SELECT id FROM transactions WHERE metadata @> $%d::jsonb)`, len(args))
		}
		rows, err := tx.Query(ctx, `
			SELECT id, transaction_id, account_id, direction, asset, amount, created_at
			FROM postings
			WHERE account_id IN (`+subtreeIDs(5)+`)
			  AND ($1::varchar IS NULL OR asset = $1)
			  AND ($2::timestamptz IS NULL OR (created_at, id) < ($2, $3::uuid))`+extra+`
			ORDER BY created_at DESC, id DESC
			LIMIT $4`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.Entry
			var dir string
			var units int64
			var assetCode string
			if err := rows.Scan(&e.ID, &e.TransactionID, &e.AccountID, &dir, &assetCode, &units, &e.CreatedAt); err != nil {
				return err
			}
			e.Direction = domain.Direction(dir)
			e.Amount = money.Amount{Asset: assetCode, Units: units}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// ---- balance application --------------------------------------------------------

const upsertPostedBalance = `
	INSERT INTO account_balances (account_id, tenant_id, asset, posted_debits, posted_credits, version)
	VALUES ($1, $2, $3, $4, $5, 1)
	ON CONFLICT (account_id, asset) DO UPDATE SET
		posted_debits  = account_balances.posted_debits  + EXCLUDED.posted_debits,
		posted_credits = account_balances.posted_credits + EXCLUDED.posted_credits,
		version        = account_balances.version + 1,
		updated_at     = now()`

const upsertPendingBalance = `
	INSERT INTO account_balances (account_id, tenant_id, asset, pending_debits, pending_credits, version)
	VALUES ($1, $2, $3, $4, $5, 1)
	ON CONFLICT (account_id, asset) DO UPDATE SET
		pending_debits  = account_balances.pending_debits  + EXCLUDED.pending_debits,
		pending_credits = account_balances.pending_credits + EXCLUDED.pending_credits,
		version         = account_balances.version + 1,
		updated_at      = now()`

const movePendingToPosted = `
	UPDATE account_balances SET
		posted_debits   = posted_debits   + $1,
		posted_credits  = posted_credits  + $2,
		pending_debits  = pending_debits  - $1,
		pending_credits = pending_credits - $2,
		version         = version + 1,
		updated_at      = now()
	WHERE account_id = $3 AND asset = $4`

// applyBalances writes one balance row per (account, asset) delta with the
// given statement, in BalanceDeltas order, and returns each row as it stands
// after the write. The UPDATE (or ON CONFLICT DO UPDATE) row-locks every
// touched balance until COMMIT, so the returned figures already include every
// concurrent writer that committed first, nobody can change them before the
// overdraft check reads them, and two writers always lock in the same order.
func applyBalances(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, deltas []domain.BalanceDelta, stmt string) ([]domain.Balance, error) {
	batch := &pgx.Batch{}
	for _, d := range deltas {
		batch.Queue(stmt+balanceReturning, d.AccountID, tenantID, d.Asset, d.Debits, d.Credits)
	}
	return scanBalanceBatch(tx.SendBatch(ctx, batch), deltas)
}

// promoteBalances moves draft (pending) amounts into posted for every delta,
// with the same ordering and locking as applyBalances.
func promoteBalances(ctx context.Context, tx pgx.Tx, deltas []domain.BalanceDelta) ([]domain.Balance, error) {
	batch := &pgx.Batch{}
	for _, d := range deltas {
		batch.Queue(movePendingToPosted+balanceReturning, d.Debits, d.Credits, d.AccountID, d.Asset)
	}
	return scanBalanceBatch(tx.SendBatch(ctx, batch), deltas)
}

const balanceReturning = ` RETURNING posted_debits, posted_credits, held`

func scanBalanceBatch(br pgx.BatchResults, deltas []domain.BalanceDelta) ([]domain.Balance, error) {
	out := make([]domain.Balance, len(deltas))
	for i, d := range deltas {
		out[i].Asset = d.Asset
		if err := br.QueryRow().Scan(&out[i].PostedDebits, &out[i].PostedCredits, &out[i].Held); err != nil {
			_ = br.Close()
			return nil, err
		}
	}
	return out, br.Close()
}

// checkOverdrafts applies each touched account's overdraft policy to the
// balances returned by applyBalances/promoteBalances.
func checkOverdrafts(accounts map[uuid.UUID]domain.Account, deltas []domain.BalanceDelta, after []domain.Balance) error {
	for i, d := range deltas {
		if err := domain.CheckOverdraft(accounts[d.AccountID], d, after[i]); err != nil {
			return err
		}
	}
	return nil
}

// postBalances applies posted deltas and enforces the overdraft policy under
// the balance-row locks the write itself took.
// When settled is set (a hold captured by this transaction), its reservation
// is released before the check — on a row this transaction already locked —
// so the payment can spend the funds the hold set aside for it.
func postBalances(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, accounts map[uuid.UUID]domain.Account, postings []domain.Posting, settled *domain.Hold) error {
	deltas := domain.BalanceDeltas(postings)
	after, err := applyBalances(ctx, tx, tenantID, deltas, upsertPostedBalance)
	if err != nil {
		return err
	}
	if settled != nil {
		if err := releaseHeld(ctx, tx, *settled); err != nil {
			return err
		}
		for i, d := range deltas {
			if d.AccountID == settled.AccountID && d.Asset == settled.Amount.Asset {
				after[i].Held -= settled.Amount.Units
			}
		}
	}
	return checkOverdrafts(accounts, deltas, after)
}

// captureHoldForTx locks and captures the hold a posted transaction settles,
// linking it to the transaction and emitting ledger.hold.captured. The hold
// must be active, in the same ledger, and the transaction must lower the held
// account in the held asset; the captured amount is that decrease, capped at
// the hold, and any remainder is released. The hold row is locked before any
// balance row, the same order capture and release use.
func captureHoldForTx(ctx context.Context, tx pgx.Tx, t domain.Transaction, accounts map[uuid.UUID]domain.Account) (domain.Hold, error) {
	h, err := getHoldTx(ctx, tx, *t.HoldID, true)
	if err != nil {
		return domain.Hold{}, err
	}
	// A due hold is refused but not expired here: the whole transaction rolls
	// back, so the sweeper moves it to expired.
	if err := checkHoldSettleable(h, t.CreatedAt); err != nil {
		return domain.Hold{}, err
	}
	if h.LedgerID != t.LedgerID {
		return domain.Hold{}, fmt.Errorf("%w: hold %s belongs to another ledger", app.ErrValidation, h.ID)
	}
	// A hold of a movement is settled inside that movement, never outside it or
	// in another one (ADR-019).
	if err := checkHoldMovement(h, t.Movement); err != nil {
		return domain.Hold{}, err
	}
	var decrease int64
	for _, d := range domain.BalanceDeltas(t.Postings) {
		if d.AccountID == h.AccountID && d.Asset == h.Amount.Asset {
			decrease = -domain.SignRaw(accounts[d.AccountID].NormalBalance, d.Debits-d.Credits)
		}
	}
	if decrease <= 0 {
		return domain.Hold{}, fmt.Errorf("%w: transaction does not draw %s from held account %s",
			app.ErrValidation, h.Amount.Asset, h.AccountID)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE holds SET status = 'captured', captured_transaction_id = $2, updated_at = $3
		WHERE id = $1`, h.ID, t.ID, t.CreatedAt); err != nil {
		return domain.Hold{}, err
	}
	captured := money.Amount{Asset: h.Amount.Asset, Units: min(decrease, h.Amount.Units)}
	payload := app.HoldCapturedEvent{
		HoldID:         h.ID,
		LedgerID:       h.LedgerID,
		AccountID:      h.AccountID,
		CapturedAmount: app.NewEventMoney(captured),
		TransactionID:  &t.ID,
		CapturedAt:     t.CreatedAt,
	}
	if captured.Units < h.Amount.Units {
		remainder := app.NewEventMoney(money.Amount{Asset: h.Amount.Asset, Units: h.Amount.Units - captured.Units})
		payload.ReleasedAmount = &remainder
	}
	if err := insertOutbox(ctx, tx, events.TopicHoldCaptured, h.TenantID, payload); err != nil {
		return domain.Hold{}, err
	}
	// Same row as POST /v1/holds/{id}/capture: capturing is privileged
	// whichever endpoint does it.
	if err := audit.Record(ctx, tx, audit.Event{
		TenantID: h.TenantID, Action: "hold.capture", ResourceType: "hold", ResourceID: h.ID.String(),
		Before: map[string]any{"status": h.Status},
		After: map[string]any{"status": domain.HoldCaptured,
			"captured_amount": payload.CapturedAmount, "transaction_id": t.ID},
	}); err != nil {
		return domain.Hold{}, err
	}
	return h, nil
}

// checkHoldMovement refuses to settle a hold that belongs to a movement unless
// the write names that same movement. A hold with no movement can be settled by
// any write.
func checkHoldMovement(h domain.Hold, ref *domain.MovementRef) error {
	if h.Movement == nil || (ref != nil && ref.ID == h.Movement.ID) {
		return nil
	}
	return fmt.Errorf("%w: hold %s belongs to movement %s; the write must name it", app.ErrValidation, h.ID, h.Movement.ID)
}

// ---- transactions ----------------------------------------------------------------

const transactionColumns = `id, tenant_id, ledger_id, reference, description, idempotency_key,
	status, effective_at, posted_at, reversed_by_id, reverses_id, adjusts_period_id, posting_group_id, posting_rule_id, transfer_id,
	movement_id, movement_stage, metadata, created_at`

func scanTransaction(row pgx.Row) (domain.Transaction, error) {
	var t domain.Transaction
	var status string
	var movementID *uuid.UUID
	var movementStage *string
	err := row.Scan(&t.ID, &t.TenantID, &t.LedgerID, &t.Reference, &t.Description, &t.IdempotencyKey,
		&status, &t.EffectiveAt, &t.PostedAt, &t.ReversedByID, &t.ReversesID, &t.AdjustsPeriodID, &t.PostingGroupID, &t.PostingRuleID, &t.TransferID,
		&movementID, &movementStage, &t.Metadata, &t.CreatedAt)
	t.Status = domain.TransactionStatus(status)
	t.Movement = movementRef(movementID, movementStage)
	return t, err
}

func loadPostings(ctx context.Context, tx pgx.Tx, transactionIDs []uuid.UUID) (map[uuid.UUID][]domain.Posting, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, transaction_id, account_id, direction, asset, amount
		FROM postings
		WHERE transaction_id = ANY($1)
		ORDER BY created_at, id`, transactionIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[uuid.UUID][]domain.Posting, len(transactionIDs))
	for rows.Next() {
		var p domain.Posting
		var txID uuid.UUID
		var dir, asset string
		var units int64
		if err := rows.Scan(&p.ID, &txID, &p.AccountID, &dir, &asset, &units); err != nil {
			return nil, err
		}
		p.Direction = domain.Direction(dir)
		p.Amount = money.Amount{Asset: asset, Units: units}
		out[txID] = append(out[txID], p)
	}
	return out, rows.Err()
}

func loadTransactionTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, forUpdate bool) (domain.Transaction, error) {
	q := `SELECT ` + transactionColumns + ` FROM transactions WHERE id = $1`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	t, err := scanTransaction(tx.QueryRow(ctx, q, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Transaction{}, fmt.Errorf("transaction %s: %w", id, app.ErrNotFound)
	}
	if err != nil {
		return domain.Transaction{}, err
	}
	postings, err := loadPostings(ctx, tx, []uuid.UUID{id})
	if err != nil {
		return domain.Transaction{}, err
	}
	t.Postings = postings[id]
	return t, nil
}

func insertTransactionTx(ctx context.Context, tx pgx.Tx, t domain.Transaction) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO transactions (id, tenant_id, ledger_id, reference, description, idempotency_key,
			status, effective_at, posted_at, reversed_by_id, reverses_id, adjusts_period_id, posting_group_id, posting_rule_id, transfer_id,
			movement_id, movement_stage, metadata, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)`,
		t.ID, t.TenantID, t.LedgerID, t.Reference, t.Description, t.IdempotencyKey,
		string(t.Status), t.EffectiveAt, t.PostedAt, t.ReversedByID, t.ReversesID, t.AdjustsPeriodID, t.PostingGroupID, t.PostingRuleID, t.TransferID,
		movementIDOf(t.Movement), movementStageOf(t.Movement), meta(t.Metadata), t.CreatedAt)
	if err != nil {
		return err
	}
	batch := &pgx.Batch{}
	for _, p := range t.Postings {
		batch.Queue(`
			INSERT INTO postings (id, tenant_id, ledger_id, transaction_id, account_id, direction, asset, amount, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			p.ID, t.TenantID, t.LedgerID, t.ID, p.AccountID, string(p.Direction), p.Amount.Asset, p.Amount.Units, t.CreatedAt)
	}
	return tx.SendBatch(ctx, batch).Close()
}

// lockPostingAccounts loads every account a set of postings touches and
// verifies that it exists, belongs to the ledger and is active. Rows are read
// FOR SHARE in id order: a concurrent status change waits for this
// transaction, so a movement never lands on an account frozen mid-flight,
// while other postings (which only share-lock too) are not serialised here.
func lockPostingAccounts(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID, postings []domain.Posting) (map[uuid.UUID]domain.Account, error) {
	return lockPostingAccountsOverride(ctx, tx, ledgerID, postings, false)
}

// lockPostingAccountsOverride is lockPostingAccounts that, with frozenOverride,
// also accepts frozen accounts. Closed accounts are rejected either way. The
// caller finds the frozen ones it relaxed with frozenAccountIDs.
func lockPostingAccountsOverride(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID, postings []domain.Posting, frozenOverride bool) (map[uuid.UUID]domain.Account, error) {
	ids := make([]uuid.UUID, 0, len(postings))
	seen := make(map[uuid.UUID]bool, len(postings))
	for _, p := range postings {
		if !seen[p.AccountID] {
			seen[p.AccountID] = true
			ids = append(ids, p.AccountID)
		}
	}
	rows, err := tx.Query(ctx, `SELECT `+accountColumns+` FROM accounts WHERE id = ANY($1) ORDER BY id FOR SHARE`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[uuid.UUID]domain.Account, len(ids))
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		found[a.ID] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		a, ok := found[id]
		if !ok {
			return nil, fmt.Errorf("account %s: %w", id, app.ErrNotFound)
		}
		if a.LedgerID != ledgerID {
			return nil, fmt.Errorf("%w: account %s belongs to another ledger", app.ErrValidation, id)
		}
	}
	// Each posting is judged by its own direction: a debits freeze refuses
	// the money going out of a wallet and still takes the money coming in.
	for _, p := range postings {
		if err := found[p.AccountID].CheckMovable(frozenOverride, p.Direction); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// frozenAccountIDs lists, in id order, the frozen accounts the postings could
// not have touched without the override: a debits freeze that only takes a
// credit relaxed nothing.
func frozenAccountIDs(accounts map[uuid.UUID]domain.Account, postings []domain.Posting) []string {
	seen := make(map[string]bool)
	var out []string
	for _, p := range postings {
		a := accounts[p.AccountID]
		if a.Status == domain.AccountFrozen && a.FreezeMode.Blocks(p.Direction) && !seen[a.ID.String()] {
			seen[a.ID.String()] = true
			out = append(out, a.ID.String())
		}
	}
	sort.Strings(out)
	return out
}

// auditFrozenOverride records, in the movement's own database transaction, that
// a frozen-account override relaxed the check. No frozen account touched means
// nothing was relaxed, so no row.
func auditFrozenOverride(ctx context.Context, tx pgx.Tx, t domain.Transaction, accounts map[uuid.UUID]domain.Account, extra map[string]any) error {
	frozen := frozenAccountIDs(accounts, t.Postings)
	if t.FrozenOverrideReason == "" || len(frozen) == 0 {
		return nil
	}
	after := map[string]any{"frozen_accounts": frozen, "reason": t.FrozenOverrideReason}
	for k, v := range extra {
		after[k] = v
	}
	return audit.Record(ctx, tx, audit.Event{
		TenantID: t.TenantID, Action: "transaction.frozen_override", ResourceType: "transaction",
		ResourceID: t.ID.String(), After: after,
	})
}

// checkPostable rejects a new movement on an aggregate account, in posting
// order so the error names the first offending leg. Only new movements are
// judged: posting a draft or reversing a transaction re-touches accounts that
// already had postings, which can never have gained children since.
func checkPostable(accounts map[uuid.UUID]domain.Account, postings []domain.Posting) error {
	for _, p := range postings {
		if err := accounts[p.AccountID].CheckPostable(); err != nil {
			return err
		}
	}
	return nil
}

// canonicalPosting is a stable, order-independent view of a posting used to
// fingerprint a transaction request.
type canonicalPosting struct {
	AccountID string `json:"account_id"`
	Direction string `json:"direction"`
	Asset     string `json:"asset"`
	Units     int64  `json:"units"`
}

// transactionFingerprint is the SHA-256 of a canonical JSON of the
// semantically relevant request fields (LC-006 / R-008). It excludes purely
// server-generated, per-request values (ids, created_at) so two identical
// requests hash equal, while any meaningful difference — a changed amount,
// account, direction, reference, metadata OR a client-supplied effective_at —
// hashes differently. Postings are sorted so ordering is not significant.
//
// effective_at is included ONLY as the client provided it: when the client
// omits it (EffectiveAtProvided == false) the canonical value is null, so two
// "omitted" requests still match despite the server defaulting each to a
// different now(); when the client sends it explicitly the RFC3339Nano value
// is hashed, so reusing a key with a different — or newly present/absent —
// effective_at is a conflict (409) rather than a silent replay. This preserves
// the distinction between "field omitted" and "field provided".
func transactionFingerprint(t domain.Transaction) []byte {
	ps := canonicalPostings(t.Postings)
	var effectiveAt *string
	if t.EffectiveAtProvided {
		s := t.EffectiveAt.UTC().Format(time.RFC3339Nano)
		effectiveAt = &s
	}
	canon := struct {
		LedgerID    string             `json:"ledger_id"`
		Reference   string             `json:"reference"`
		Description string             `json:"description"`
		Status      string             `json:"status"`
		EffectiveAt *string            `json:"effective_at"` // null when the client omitted it
		Metadata    map[string]string  `json:"metadata"`
		Postings    []canonicalPosting `json:"postings"`
		// omitempty keeps the fingerprint of hold-less (and non-adjustment)
		// requests byte-identical to the ones stored before these fields existed.
		HoldID          *uuid.UUID `json:"hold_id,omitempty"`
		AdjustsPeriodID *uuid.UUID `json:"adjusts_period_id,omitempty"`
		PostingGroupID  *uuid.UUID `json:"posting_group_id,omitempty"`
		PostingRuleID   *uuid.UUID `json:"posting_rule_id,omitempty"`
		TransferID      *uuid.UUID `json:"transfer_id,omitempty"`
		FrozenOverride  string     `json:"frozen_override,omitempty"`
		// Absent when untagged, for the same reason (ADR-019).
		Movement *domain.MovementRef `json:"movement,omitempty"`
	}{
		Movement:        t.Movement,
		FrozenOverride:  t.FrozenOverrideReason,
		HoldID:          t.HoldID,
		AdjustsPeriodID: t.AdjustsPeriodID,
		PostingGroupID:  t.PostingGroupID,
		PostingRuleID:   t.PostingRuleID,
		TransferID:      t.TransferID,
		LedgerID:        t.LedgerID.String(),
		Reference:       t.Reference,
		Description:     t.Description,
		Status:          string(t.Status),
		EffectiveAt:     effectiveAt,
		Metadata:        meta(t.Metadata),
		Postings:        ps,
	}
	body, _ := json.Marshal(canon) // struct + sorted map: deterministic, cannot fail.
	sum := sha256.Sum256(body)
	return sum[:]
}

// canonicalPostings is the order-independent form of a set of postings that
// request fingerprints hash.
func canonicalPostings(postings []domain.Posting) []canonicalPosting {
	ps := make([]canonicalPosting, len(postings))
	for i, p := range postings {
		ps[i] = canonicalPosting{
			AccountID: p.AccountID.String(),
			Direction: string(p.Direction),
			Asset:     p.Amount.Asset,
			Units:     p.Amount.Units,
		}
	}
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].AccountID != ps[j].AccountID {
			return ps[i].AccountID < ps[j].AccountID
		}
		if ps[i].Direction != ps[j].Direction {
			return ps[i].Direction < ps[j].Direction
		}
		if ps[i].Asset != ps[j].Asset {
			return ps[i].Asset < ps[j].Asset
		}
		return ps[i].Units < ps[j].Units
	})
	return ps
}

// holdFingerprint is the SHA-256 of the semantically relevant fields of a hold
// request (LC-006 / R-008). It excludes the derived ledger_id, but includes a
// client-supplied expires_at (ExpiresAtProvided): when omitted the canonical
// value is null so two default-TTL requests still match, while an explicit
// expires_at is hashed so reusing a key with a different — or newly
// present/absent — expiry is a conflict (409) rather than a silent replay.
func holdFingerprint(h domain.Hold) []byte {
	var expiresAt *string
	if h.ExpiresAtProvided {
		s := h.ExpiresAt.UTC().Format(time.RFC3339Nano)
		expiresAt = &s
	}
	canon := struct {
		AccountID string            `json:"account_id"`
		Asset     string            `json:"asset"`
		Units     int64             `json:"units"`
		ExpiresAt *string           `json:"expires_at"` // null when the client omitted it
		Metadata  map[string]string `json:"metadata"`
		// Absent when the hold names no movement, so older fingerprints still match.
		Movement *domain.MovementRef `json:"movement,omitempty"`
	}{
		AccountID: h.AccountID.String(),
		Asset:     h.Amount.Asset,
		Units:     h.Amount.Units,
		ExpiresAt: expiresAt,
		Metadata:  meta(h.Metadata),
		Movement:  h.Movement,
	}
	body, _ := json.Marshal(canon)
	sum := sha256.Sum256(body)
	return sum[:]
}

func storeIdempotentResponse(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, key string, statusCode int, t domain.Transaction, requestHash []byte) error {
	body, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal idempotent response: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO idempotency_keys (tenant_id, idempotency_key, status_code, response, request_hash)
		VALUES ($1, $2, $3, $4, $5)`, tenantID, key, statusCode, body, requestHash)
	return err
}

// lookupIdempotentTx returns the stored transaction and its request fingerprint
// for a key, if any. The hash is nil for rows written before migration 0004.
func lookupIdempotentTx(ctx context.Context, tx pgx.Tx, key string) (domain.Transaction, []byte, bool, error) {
	var raw []byte
	var hash []byte
	err := tx.QueryRow(ctx,
		`SELECT response, request_hash FROM idempotency_keys WHERE idempotency_key = $1`, key).Scan(&raw, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Transaction{}, nil, false, nil
	}
	if err != nil {
		return domain.Transaction{}, nil, false, err
	}
	var t domain.Transaction
	if err := json.Unmarshal(raw, &t); err != nil {
		return domain.Transaction{}, nil, false, fmt.Errorf("unmarshal stored response: %w", err)
	}
	return t, hash, true, nil
}

// createTransactionTx is CreateTransaction inside the caller's database
// transaction; adjustment execution shares it, so an adjustment is written
// exactly like any other entry. The bool result reports an idempotent replay.
//
// enforceFX applies the ledger's require_fx_quote to the transaction. Only the
// raw API path sets it: posting groups, transfers, rules and adjustments judge
// (or are exempt from) conversions in their own way (ADR-018).
//
// A transaction that names a movement (ADR-019) takes the movement's row lock
// first, is judged against its status, and ends with the no-overdraw check on
// the movement's transit; a group of members does that last check once, for
// all of them (deferTransitCheck).
type txOpts struct {
	enforceFX         bool
	deferTransitCheck bool
	// noStepUp skips the step-up gate (ADR-030) for writes that protect
	// value rather than move it out: a provider freeze reclassing claims.
	noStepUp bool
}

func createTransactionTx(ctx context.Context, tx pgx.Tx, t domain.Transaction, fingerprint []byte, opts txOpts) (domain.Transaction, bool, error) {
	// 1. Idempotency first: an existing key returns the stored response,
	// but only when the request payload matches its fingerprint; a reused
	// key with a different payload is a conflict (LC-006).
	stored, storedHash, ok, err := lookupIdempotentTx(ctx, tx, t.IdempotencyKey)
	if err != nil {
		return domain.Transaction{}, false, err
	}
	if ok {
		if len(storedHash) > 0 && !bytes.Equal(storedHash, fingerprint) {
			return domain.Transaction{}, false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
		}
		return stored, true, nil
	}
	// 2. The movement, when there is one: its row is locked before anything
	// else, so the stages of one movement serialize and the status is judged
	// in this same database transaction. A replay above never gets here.
	if t.Movement != nil {
		if _, err := enterMovementTx(ctx, tx, t.Movement, t.LedgerID, t.CreatedAt); err != nil {
			return domain.Transaction{}, false, err
		}
	}
	// Referential checks. The ledger lock comes next so the accounts
	// read next see every committed child (see lockLedger). The metadata
	// allowlist is judged before the row is written, so what the hash
	// chain covers is what passed it.
	policy, err := lockLedgerPolicy(ctx, tx, t.LedgerID, "KEY SHARE")
	if err != nil {
		return domain.Transaction{}, false, err
	}
	if err := domain.CheckAllowedKeys(t.Metadata, policy.TransactionKeys); err != nil {
		return domain.Transaction{}, false, err
	}
	if opts.enforceFX && domain.MovesSeveralAssets(t) {
		require, err := requiresFXQuote(ctx, tx, t.LedgerID)
		if err != nil {
			return domain.Transaction{}, false, err
		}
		if require {
			return domain.Transaction{}, false, fmt.Errorf("%w: use a posting group or a ledger transfer with fx", domain.ErrFXQuoteRequired)
		}
	}
	accounts, err := lockPostingAccountsOverride(ctx, tx, t.LedgerID, t.Postings, t.FrozenOverrideReason != "")
	if err != nil {
		return domain.Transaction{}, false, err
	}
	if err := checkPostable(accounts, t.Postings); err != nil {
		return domain.Transaction{}, false, err
	}
	if err := t.CheckNotDraftAdjustment(); err != nil {
		return domain.Transaction{}, false, err
	}
	if err := checkPeriodTx(ctx, tx, t); err != nil {
		return domain.Transaction{}, false, err
	}
	if t.Status == domain.TransactionPosted && !opts.noStepUp {
		if err := checkStepUp(ctx, tx, t.LedgerID, t.Postings); err != nil {
			return domain.Transaction{}, false, err
		}
	}
	// 3. Transaction + postings.
	if err := insertTransactionTx(ctx, tx, t); err != nil {
		return domain.Transaction{}, false, err
	}
	// 4. Balances + outbox when posted; pending when draft.
	if t.Status == domain.TransactionPosted {
		var settled *domain.Hold
		if t.HoldID != nil {
			h, err := captureHoldForTx(ctx, tx, t, accounts)
			if err != nil {
				return domain.Transaction{}, false, err
			}
			settled = &h
		}
		if err := postBalances(ctx, tx, t.TenantID, accounts, t.Postings, settled); err != nil {
			return domain.Transaction{}, false, err
		}
		if t.Movement != nil && !opts.deferTransitCheck {
			if err := finishMovementTx(ctx, tx, t.Movement, t.ID, t.CreatedAt); err != nil {
				return domain.Transaction{}, false, err
			}
		}
		postedAt := t.CreatedAt
		if t.PostedAt != nil {
			postedAt = *t.PostedAt
		}
		payload := app.NewTransactionPostedEvent(t, postedAt)
		if err := insertOutbox(ctx, tx, events.TopicTransactionPosted, t.TenantID, payload); err != nil {
			return domain.Transaction{}, false, err
		}
	} else {
		if _, err := applyBalances(ctx, tx, t.TenantID, domain.BalanceDeltas(t.Postings), upsertPendingBalance); err != nil {
			return domain.Transaction{}, false, err
		}
	}
	// 5. Idempotency record with the response snapshot and payload fingerprint.
	if err := storeIdempotentResponse(ctx, tx, t.TenantID, t.IdempotencyKey, 201, t, fingerprint); err != nil {
		return domain.Transaction{}, false, err
	}
	if err := auditFrozenOverride(ctx, tx, t, accounts, nil); err != nil {
		return domain.Transaction{}, false, err
	}
	return t, false, nil
}

// CreateTransaction persists the transaction atomically: idempotency check,
// domain rows, balance application, outbox event and idempotency record all
// commit together or not at all.
func (s *Store) CreateTransaction(ctx context.Context, t domain.Transaction) (domain.Transaction, bool, error) {
	fingerprint := transactionFingerprint(t)
	var out domain.Transaction
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, t.TenantID, func(tx pgx.Tx) error {
		var err error
		out, replayed, err = createTransactionTx(ctx, tx, t, fingerprint, txOpts{enforceFX: true})
		return err
	})
	if err != nil {
		// Concurrent duplicate: another request with the same key won the
		// race. Retry the lookup once and serve the stored response (unless the
		// winner's payload differs, which is a conflict).
		if isUniqueViolation(err) {
			var stored domain.Transaction
			var storedHash []byte
			var ok bool
			lerr := pgxutil.WithTenantTx(ctx, s.pool, t.TenantID, func(tx pgx.Tx) error {
				var innerErr error
				stored, storedHash, ok, innerErr = lookupIdempotentTx(ctx, tx, t.IdempotencyKey)
				return innerErr
			})
			if lerr == nil && ok {
				if len(storedHash) > 0 && !bytes.Equal(storedHash, fingerprint) {
					return domain.Transaction{}, false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
				}
				return stored, true, nil
			}
			return domain.Transaction{}, false, mapErr(err)
		}
		return domain.Transaction{}, false, mapErr(err)
	}
	return out, replayed, nil
}

// GetTransaction fetches one transaction with its postings.
func (s *Store) GetTransaction(ctx context.Context, tenantID, id uuid.UUID) (domain.Transaction, error) {
	var out domain.Transaction
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		t, err := loadTransactionTx(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if t.Status == domain.TransactionPosted || t.Status == domain.TransactionReversed {
			reversed, err := effectiveReversedTx(ctx, tx, id)
			if err != nil {
				return err
			}
			st := domain.NewReversalState(t, reversed)
			t.Reversal = &st
		}
		out = t
		return nil
	})
	return out, err
}

// subtreeIDs is a SQL subquery of the ids of an account and of every account
// under its path, taking three parameters starting at $n: the ledger, the
// account id and its path. A leaf has no descendants, so for it the range is
// empty and only the account itself matches.
func subtreeIDs(n int) string {
	return fmt.Sprintf(`SELECT c.id FROM accounts c WHERE c.ledger_id = $%[1]d
		AND (c.id = $%[2]d OR (c.path COLLATE "C" >= $%[3]d::text || ':' AND c.path COLLATE "C" < $%[3]d::text || ';'))`, n, n+1, n+2)
}

// metaContains is the containment object a MetadataMatch searches for; the
// GIN index on transactions.metadata (migration 0036) serves `@>`.
func metaContains(m *app.MetadataMatch) string {
	b, _ := json.Marshal(map[string]string{m.Key: m.Value})
	return string(b)
}

// ListTransactions pages through transactions with their postings, newest first.
func (s *Store) ListTransactions(ctx context.Context, tenantID uuid.UUID, filter app.TransactionFilter, page app.Page) ([]domain.Transaction, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var ledgerID any
	if filter.LedgerID != nil {
		ledgerID = *filter.LedgerID
	}
	var status any
	if filter.Status != nil {
		status = string(*filter.Status)
	}
	var out []domain.Transaction
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		// The optional clauses are appended, not written as `$n IS NULL OR`,
		// so a generic plan can still use the metadata and posting indexes.
		args := []any{ledgerID, status, cAt, cID, normalizeLimit(page.Limit)}
		extra := ""
		if filter.AccountID != nil {
			acc, err := getAccountTx(ctx, tx, *filter.AccountID)
			if err != nil {
				return err
			}
			args = append(args, acc.LedgerID, acc.ID, acc.Path)
			extra += ` AND id IN (SELECT p.transaction_id FROM postings p WHERE p.account_id IN (` + subtreeIDs(6) + `))`
		}
		if filter.Metadata != nil {
			args = append(args, metaContains(filter.Metadata))
			extra += fmt.Sprintf(` AND metadata @> $%d::jsonb`, len(args))
		}
		rows, err := tx.Query(ctx, `
			SELECT `+transactionColumns+`
			FROM transactions
			WHERE ($1::uuid IS NULL OR ledger_id = $1)
			  AND ($2::text IS NULL OR status = $2)
			  AND ($3::timestamptz IS NULL OR (created_at, id) < ($3, $4::uuid))`+extra+`
			ORDER BY created_at DESC, id DESC
			LIMIT $5`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		ids := make([]uuid.UUID, 0, 32)
		for rows.Next() {
			t, err := scanTransaction(rows)
			if err != nil {
				return err
			}
			out = append(out, t)
			ids = append(ids, t.ID)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		postings, err := loadPostings(ctx, tx, ids)
		if err != nil {
			return err
		}
		for i := range out {
			out[i].Postings = postings[out[i].ID]
		}
		return nil
	})
	return out, err
}

// PostTransaction transitions draft -> posted: moves pending balances to
// posted and emits ledger.transaction.posted. Already-posted transactions are
// returned unchanged (idempotent).
func (s *Store) PostTransaction(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (domain.Transaction, error) {
	var out domain.Transaction
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		t, err := loadTransactionTx(ctx, tx, id, true)
		if err != nil {
			return err
		}
		switch t.Status {
		case domain.TransactionPosted:
			out = t // idempotent no-op
			return nil
		case domain.TransactionReversed, domain.TransactionDiscarded:
			return fmt.Errorf("%w: transaction is %s and cannot be posted", app.ErrInvalidState, t.Status)
		}
		accounts, err := lockPostingAccounts(ctx, tx, t.LedgerID, t.Postings)
		if err != nil {
			return err
		}
		// The period may have closed since the draft was written.
		if err := checkPeriodTx(ctx, tx, t); err != nil {
			return err
		}
		if err := checkStepUp(ctx, tx, t.LedgerID, t.Postings); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE transactions SET status = 'posted', posted_at = $2 WHERE id = $1`, id, now); err != nil {
			return err
		}
		deltas := domain.BalanceDeltas(t.Postings)
		after, err := promoteBalances(ctx, tx, deltas)
		if err != nil {
			return err
		}
		if err := checkOverdrafts(accounts, deltas, after); err != nil {
			return err
		}
		t.Status = domain.TransactionPosted
		t.PostedAt = &now
		payload := app.NewTransactionPostedEvent(t, now)
		if err := insertOutbox(ctx, tx, events.TopicTransactionPosted, t.TenantID, payload); err != nil {
			return err
		}
		out = t
		return nil
	})
	return out, mapErr(err)
}

// DiscardTransaction transitions draft -> discarded (ADR-009): releases the
// pending balance, writes a transaction.discard audit row and emits
// ledger.transaction.discarded. The postings stay; the status excludes them.
// No period check: discarding is the exit for a draft whose period closed.
// Already-discarded transactions are returned unchanged (idempotent).
func (s *Store) DiscardTransaction(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (domain.Transaction, error) {
	var out domain.Transaction
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		t, err := loadTransactionTx(ctx, tx, id, true)
		if err != nil {
			return err
		}
		switch t.Status {
		case domain.TransactionDiscarded:
			out = t // idempotent no-op
			return nil
		case domain.TransactionPosted, domain.TransactionReversed:
			return fmt.Errorf("%w: transaction is %s and cannot be discarded", app.ErrInvalidState, t.Status)
		}
		// Same lock order as posting: accounts, then their balance rows.
		if _, err := lockPostingAccounts(ctx, tx, t.LedgerID, t.Postings); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE transactions SET status = 'discarded' WHERE id = $1`, id); err != nil {
			return err
		}
		if _, err := applyBalances(ctx, tx, t.TenantID, negate(domain.BalanceDeltas(t.Postings)), upsertPendingBalance); err != nil {
			return err
		}
		t.Status = domain.TransactionDiscarded
		payload := app.TransactionDiscardedEvent{
			TransactionID: t.ID, LedgerID: t.LedgerID, IdempotencyKey: t.IdempotencyKey, DiscardedAt: now,
		}
		if err := insertOutbox(ctx, tx, events.TopicTransactionDiscarded, t.TenantID, payload); err != nil {
			return err
		}
		out = t
		return audit.Record(ctx, tx, audit.Event{
			TenantID: t.TenantID, Action: "transaction.discard", ResourceType: "transaction",
			ResourceID: t.ID.String(),
			Before:     map[string]any{"status": domain.TransactionDraft},
			After:      map[string]any{"status": domain.TransactionDiscarded},
		})
	})
	return out, mapErr(err)
}

// negate flips the sign of every delta, to take back what they added.
func negate(deltas []domain.BalanceDelta) []domain.BalanceDelta {
	out := make([]domain.BalanceDelta, len(deltas))
	for i, d := range deltas {
		d.Debits, d.Credits = -d.Debits, -d.Credits
		out[i] = d
	}
	return out
}

// reverseFingerprint is the SHA-256 of the semantic reversal request (R-008):
// which transaction is being reversed and with what reason. Reusing a reversal
// idempotency key with a different target or reason is a conflict (409), while
// a genuine retry of the same reversal replays the stored result.
func reverseFingerprint(originalID uuid.UUID, reason, frozenOverride string, metadata map[string]string, movement *domain.MovementRef, scope domain.ReversalScope) []byte {
	canon := struct {
		ReversesID     string `json:"reverses_id"`
		Reason         string `json:"reason"`
		FrozenOverride string `json:"frozen_override,omitempty"`
		// omitempty keeps the fingerprint of reversals without metadata what it
		// was before the field existed, so stored replays still match.
		Metadata map[string]string `json:"metadata,omitempty"`
		// Same for the movement the reversal is written under (ADR-019).
		Movement *domain.MovementRef `json:"movement,omitempty"`
		// And for a partial or redirected reversal (6.12).
		Amount           *money.Amount           `json:"amount,omitempty"`
		AccountOverrides map[uuid.UUID]uuid.UUID `json:"account_overrides,omitempty"`
	}{
		ReversesID:       originalID.String(),
		Reason:           reason,
		FrozenOverride:   frozenOverride,
		Metadata:         metadata,
		Movement:         movement,
		Amount:           scope.Amount,
		AccountOverrides: scope.AccountOverrides,
	}
	body, _ := json.Marshal(canon)
	sum := sha256.Sum256(body)
	return sum[:]
}

// effectiveReversedTx is how much of a transaction its reversals still undo
// (6.12): the debit total of each reversal in force. A reversal is in force
// when its chain of reversed_by links has even length (0: never reversed; 1: a
// dispute won reversed it; 2: that was reversed again). Reversals of reversals
// are always full, so each link undoes the whole previous one.
func effectiveReversedTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (int64, error) {
	var units int64
	err := tx.QueryRow(ctx, `
		WITH RECURSIVE chain (root, id, depth) AS (
			SELECT id, id, 0 FROM transactions WHERE reverses_id = $1
			UNION ALL
			SELECT c.root, t.reversed_by_id, c.depth + 1
			FROM chain c JOIN transactions t ON t.id = c.id
			WHERE t.reversed_by_id IS NOT NULL
		)
		SELECT COALESCE(SUM(p.amount), 0)::bigint
		FROM (SELECT root, max(depth) AS depth FROM chain GROUP BY root) r
		JOIN postings p ON p.transaction_id = r.root AND p.direction = 'DEBIT'
		WHERE r.depth % 2 = 0`, id).Scan(&units)
	return units, err
}

// ReverseTransaction creates and posts the mirror transaction, marks the
// original reversed and emits ledger.transaction.reversed — atomically. It is
// idempotent by reversal idempotency key (R-008): a retry with the same key and
// the same (target, reason) replays the stored reversal; a reused key with a
// different target/reason is an idempotency conflict. The bool result reports a
// replay.
func (s *Store) ReverseTransaction(ctx context.Context, tenantID, id uuid.UUID, idempotencyKey, reason, frozenOverride string, metadata map[string]string, movement *domain.MovementRef, scope domain.ReversalScope, now time.Time) (domain.Transaction, bool, error) {
	// The effective key matches domain.Reverse's default when none is supplied.
	effectiveKey := idempotencyKey
	if effectiveKey == "" {
		effectiveKey = domain.ReversalReferencePrefix + id.String()
	}
	fingerprint := reverseFingerprint(id, reason, frozenOverride, metadata, movement, scope)

	var out domain.Transaction
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		return reverseTx(ctx, tx, id, idempotencyKey, reason, frozenOverride, metadata, movement, scope, now, &out, &replayed)
	})
	if err != nil {
		// Concurrent duplicate reversal: another request with the same key won
		// the race (unique on transactions.(tenant,idempotency_key) or on the
		// idempotency_keys PK). Serve the stored reversal, unless the winner's
		// request differs, which is a conflict.
		if isUniqueViolation(err) {
			var stored domain.Transaction
			var storedHash []byte
			var ok bool
			lerr := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
				var innerErr error
				stored, storedHash, ok, innerErr = lookupIdempotentTx(ctx, tx, effectiveKey)
				return innerErr
			})
			if lerr == nil && ok {
				if len(storedHash) > 0 && !bytes.Equal(storedHash, fingerprint) {
					return domain.Transaction{}, false, fmt.Errorf("%w: reversal idempotency key reused with a different request", app.ErrIdempotencyConflict)
				}
				return stored, true, nil
			}
		}
		err = mapErr(err)
		if errors.Is(err, domain.ErrTransferUnbalanced) {
			// Only a leg of a transfer can trip the elimination check on a
			// reversal: refuse the one-sided reversal and say what to call.
			err = fmt.Errorf("%w: a side of a ledger transfer cannot be reversed alone; reverse the pair with POST /v1/ledger-transfers/{id}/reverse", err)
		}
		return domain.Transaction{}, false, err
	}
	return out, replayed, nil
}

// reverseTx is one reversal inside an open tenant transaction: ReverseTransaction
// runs it alone, ReverseLedgerTransfer once per side of a transfer.
func reverseTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, idempotencyKey, reason, frozenOverride string, metadata map[string]string, movement *domain.MovementRef, scope domain.ReversalScope, now time.Time, out *domain.Transaction, replayed *bool) error {
	effectiveKey := idempotencyKey
	if effectiveKey == "" {
		effectiveKey = domain.ReversalReferencePrefix + id.String()
	}
	fingerprint := reverseFingerprint(id, reason, frozenOverride, metadata, movement, scope)
	// Idempotency first: a stored reversal under this key replays when the
	// request matches its fingerprint; a different target/reason is a 409.
	stored, storedHash, ok, err := lookupIdempotentTx(ctx, tx, effectiveKey)
	if err != nil {
		return err
	}
	if ok {
		if len(storedHash) > 0 && !bytes.Equal(storedHash, fingerprint) {
			return fmt.Errorf("%w: reversal idempotency key reused with a different request", app.ErrIdempotencyConflict)
		}
		*out, *replayed = stored, true
		return nil
	}

	original, err := loadTransactionTx(ctx, tx, id, true)
	if err != nil {
		return err
	}
	revID, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("generate reversal id: %w", err)
	}
	rev, err := domain.Reverse(original, revID, now)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrAlreadyReversed):
			return fmt.Errorf("%w: transaction is already reversed", app.ErrInvalidState)
		case errors.Is(err, domain.ErrNotPosted):
			return fmt.Errorf("%w: only posted transactions can be reversed", app.ErrInvalidState)
		}
		return err
	}
	// A partial reversal leaves the original posted until the reversals in
	// force cover all of it (6.12); the original's row lock serializes them.
	reversed, err := effectiveReversedTx(ctx, tx, original.ID)
	if err != nil {
		return err
	}
	full, err := domain.ApplyReversalScope(&rev, original, scope, reversed)
	if err != nil {
		if errors.Is(err, domain.ErrReversalExceedsRemain) {
			return fmt.Errorf("%w: %v", app.ErrInvalidState, err)
		}
		return fmt.Errorf("%w: %v", app.ErrValidation, err)
	}
	partial := !full || reversed > 0
	if idempotencyKey != "" {
		rev.IdempotencyKey = idempotencyKey
	} else if partial {
		// The default key names only the original; a second partial
		// reversal would collide with the first.
		return fmt.Errorf("%w: a partial reversal needs an idempotency_key", app.ErrValidation)
	}
	rev.Description = "Reversal of " + original.IdempotencyKey
	if reason != "" {
		rev.Description += ": " + reason
	}
	rev.FrozenOverrideReason = frozenOverride
	rev.Metadata = metadata
	rev.Movement = movement
	// The movement, when named, comes first (see createTransactionTx).
	if movement != nil {
		if _, err := enterMovementTx(ctx, tx, movement, original.LedgerID, now); err != nil {
			return err
		}
	}
	// The allowlist is judged before the row is written, as for any
	// transaction (see createTransactionTx).
	policy, err := lockLedgerPolicy(ctx, tx, original.LedgerID, "KEY SHARE")
	if err != nil {
		return err
	}
	if err := domain.CheckAllowedKeys(rev.Metadata, policy.TransactionKeys); err != nil {
		return err
	}
	accounts, err := lockPostingAccountsOverride(ctx, tx, original.LedgerID, rev.Postings, frozenOverride != "")
	if err != nil {
		return err
	}
	if err := checkPeriodTx(ctx, tx, rev); err != nil {
		return err
	}
	if err := checkStepUp(ctx, tx, rev.LedgerID, rev.Postings); err != nil {
		return err
	}
	if err := insertTransactionTx(ctx, tx, rev); err != nil {
		return err
	}
	if err := postBalances(ctx, tx, rev.TenantID, accounts, rev.Postings, nil); err != nil {
		return err
	}
	if full {
		if _, err := tx.Exec(ctx, `
			UPDATE transactions SET status = 'reversed', reversed_by_id = $2 WHERE id = $1`, id, rev.ID); err != nil {
			return err
		}
	}
	if movement != nil {
		if err := finishMovementTx(ctx, tx, movement, rev.ID, now); err != nil {
			return err
		}
	}
	if err := storeIdempotentResponse(ctx, tx, rev.TenantID, rev.IdempotencyKey, 201, rev, fingerprint); err != nil {
		return err
	}
	// The reversal is a posted transaction of its own: emit .posted for
	// it like any other, so consumers that mirror postings (reconciliation)
	// see the compensating legs (ADR-009 follow-up #2).
	if err := insertOutbox(ctx, tx, events.TopicTransactionPosted, rev.TenantID, app.NewTransactionPostedEvent(rev, now)); err != nil {
		return err
	}
	payload := app.TransactionReversedEvent{
		TransactionID:         original.ID,
		ReversalTransactionID: rev.ID,
		LedgerID:              original.LedgerID,
		Reason:                reason,
		Metadata:              metadata,
		ReversedAt:            now,
	}
	if partial {
		asset, units, _ := domain.PostingTotal(rev)
		payload.Partial, payload.Asset, payload.Amount = true, asset, strconv.FormatInt(units, 10)
	}
	if err := insertOutbox(ctx, tx, events.TopicTransactionReversed, rev.TenantID, payload); err != nil {
		return err
	}
	*out = rev
	return auditFrozenOverride(ctx, tx, rev, accounts, map[string]any{"reverses": original.ID.String()})
}

// ---- holds --------------------------------------------------------------------

const holdColumns = `id, tenant_id, ledger_id, account_id, idempotency_key, asset, amount,
	status, expires_at, captured_transaction_id, movement_id, movement_stage, metadata, created_at`

func scanHold(row pgx.Row) (domain.Hold, error) {
	var h domain.Hold
	var status, asset string
	var units int64
	var movementID *uuid.UUID
	var movementStage *string
	err := row.Scan(&h.ID, &h.TenantID, &h.LedgerID, &h.AccountID, &h.IdempotencyKey, &asset, &units,
		&status, &h.ExpiresAt, &h.CapturedTransactionID, &movementID, &movementStage, &h.Metadata, &h.CreatedAt)
	h.Status = domain.HoldStatus(status)
	h.Amount = money.Amount{Asset: asset, Units: units}
	h.Movement = movementRef(movementID, movementStage)
	return h, err
}

// lookupHoldTx returns the hold and its stored request fingerprint for an
// idempotency key. The hash is nil for holds written before migration 0008.
func lookupHoldTx(ctx context.Context, tx pgx.Tx, key string) (domain.Hold, []byte, error) {
	var h domain.Hold
	var status, asset string
	var units int64
	var hash []byte
	var movementID *uuid.UUID
	var movementStage *string
	err := tx.QueryRow(ctx,
		`SELECT `+holdColumns+`, request_hash FROM holds WHERE idempotency_key = $1`, key).
		Scan(&h.ID, &h.TenantID, &h.LedgerID, &h.AccountID, &h.IdempotencyKey, &asset, &units,
			&status, &h.ExpiresAt, &h.CapturedTransactionID, &movementID, &movementStage, &h.Metadata, &h.CreatedAt, &hash)
	if err != nil {
		return domain.Hold{}, nil, err
	}
	h.Status = domain.HoldStatus(status)
	h.Amount = money.Amount{Asset: asset, Units: units}
	h.Movement = movementRef(movementID, movementStage)
	return h, hash, nil
}

func getHoldTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, forUpdate bool) (domain.Hold, error) {
	q := `SELECT ` + holdColumns + ` FROM holds WHERE id = $1`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	h, err := scanHold(tx.QueryRow(ctx, q, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Hold{}, fmt.Errorf("hold %s: %w", id, app.ErrNotFound)
	}
	return h, err
}

// CreateHold reserves funds: checks available balance, inserts the hold and
// bumps account_balances.held in one transaction, then emits
// ledger.hold.created via the outbox.
func (s *Store) CreateHold(ctx context.Context, h domain.Hold) (domain.Hold, bool, error) {
	fingerprint := holdFingerprint(h)
	var out domain.Hold
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, h.TenantID, func(tx pgx.Tx) error {
		// Idempotent replay: same key must carry the same payload (LC-006 /
		// R-008). Compare the STORED request fingerprint (captured at creation)
		// against this request's fingerprint, so a client-supplied expires_at is
		// honoured; a legacy row with a NULL hash replays without the check.
		existing, storedHash, err := lookupHoldTx(ctx, tx, h.IdempotencyKey)
		if err == nil {
			if len(storedHash) > 0 && !bytes.Equal(storedHash, fingerprint) {
				return fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
			}
			out, replayed = existing, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		account, err := getAccountTx(ctx, tx, h.AccountID)
		if err != nil {
			return err
		}
		if h.LedgerID != uuid.Nil && h.LedgerID != account.LedgerID {
			return fmt.Errorf("%w: account %s belongs to another ledger", app.ErrValidation, h.AccountID)
		}
		h.LedgerID = account.LedgerID
		// The movement, when named, comes first (see createTransactionTx).
		if h.Movement != nil {
			if _, err := enterMovementTx(ctx, tx, h.Movement, h.LedgerID, h.CreatedAt); err != nil {
				return err
			}
		}
		// Lock the ledger, then re-read the account so Postable reflects every
		// child committed before the lock (see lockLedger). The re-read is FOR
		// SHARE, like a posting's: a concurrent freeze or close waits for this
		// hold, and a hold cannot slip onto an account being frozen or closed.
		policy, err := lockLedgerPolicy(ctx, tx, h.LedgerID, "KEY SHARE")
		if err != nil {
			return err
		}
		if err := domain.CheckAllowedKeys(h.Metadata, policy.TransactionKeys); err != nil {
			return err
		}
		if account, err = getAccountLockedTx(ctx, tx, h.AccountID, "FOR SHARE"); err != nil {
			return err
		}
		if err := account.CheckActive(account.ReservingDirection()); err != nil {
			return err
		}
		if err := account.CheckPostable(); err != nil {
			return err
		}

		// Lock the balance row and check availability.
		var b domain.Balance
		b.Asset = h.Amount.Asset
		err = tx.QueryRow(ctx, `
			SELECT posted_debits, posted_credits, held
			FROM account_balances
			WHERE account_id = $1 AND asset = $2
			FOR UPDATE`, h.AccountID, h.Amount.Asset).
			Scan(&b.PostedDebits, &b.PostedCredits, &b.Held)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		available := b.Available(account.NormalBalance)
		if available < h.Amount.Units {
			return fmt.Errorf("%w: available balance %d %s is less than hold amount %d %s",
				app.ErrInsufficientFunds, available, h.Amount.Asset, h.Amount.Units, h.Amount.Asset)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO holds (id, tenant_id, ledger_id, account_id, idempotency_key, asset, amount,
				status, expires_at, metadata, created_at, updated_at, request_hash, movement_id, movement_stage)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11, $12, $13, $14)`,
			h.ID, h.TenantID, h.LedgerID, h.AccountID, h.IdempotencyKey, h.Amount.Asset, h.Amount.Units,
			string(h.Status), h.ExpiresAt, meta(h.Metadata), h.CreatedAt, fingerprint,
			movementIDOf(h.Movement), movementStageOf(h.Movement)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO account_balances (account_id, tenant_id, asset, held, version)
			VALUES ($1, $2, $3, $4, 1)
			ON CONFLICT (account_id, asset) DO UPDATE SET
				held       = account_balances.held + EXCLUDED.held,
				version    = account_balances.version + 1,
				updated_at = now()`,
			h.AccountID, h.TenantID, h.Amount.Asset, h.Amount.Units); err != nil {
			return err
		}
		payload := app.HoldCreatedEvent{
			HoldID:         h.ID,
			LedgerID:       h.LedgerID,
			AccountID:      h.AccountID,
			IdempotencyKey: h.IdempotencyKey,
			Amount:         app.NewEventMoney(h.Amount),
			ExpiresAt:      h.ExpiresAt,
			CreatedAt:      h.CreatedAt,
		}
		if err := insertOutbox(ctx, tx, events.TopicHoldCreated, h.TenantID, payload); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Event{
			TenantID: h.TenantID, Action: "hold.create", ResourceType: "hold", ResourceID: h.ID.String(),
			After: map[string]any{"status": h.Status, "account_id": h.AccountID,
				"amount": payload.Amount, "expires_at": h.ExpiresAt},
		}); err != nil {
			return err
		}
		out = h
		return nil
	})
	if err != nil {
		if isUniqueViolation(err) {
			// Concurrent duplicate: serve the winner's hold, unless its payload
			// differs (conflict).
			var existing domain.Hold
			var storedHash []byte
			lerr := pgxutil.WithTenantTx(ctx, s.pool, h.TenantID, func(tx pgx.Tx) error {
				var innerErr error
				existing, storedHash, innerErr = lookupHoldTx(ctx, tx, h.IdempotencyKey)
				return innerErr
			})
			if lerr == nil {
				if len(storedHash) > 0 && !bytes.Equal(storedHash, fingerprint) {
					return domain.Hold{}, false, fmt.Errorf("%w: idempotency key reused with a different payload", app.ErrIdempotencyConflict)
				}
				return existing, true, nil
			}
		}
		return domain.Hold{}, false, mapErr(err)
	}
	return out, replayed, nil
}

// releaseHeld subtracts the hold amount from account_balances.held.
func releaseHeld(ctx context.Context, tx pgx.Tx, h domain.Hold) error {
	tag, err := tx.Exec(ctx, `
		UPDATE account_balances SET
			held = held - $1,
			version = version + 1,
			updated_at = now()
		WHERE account_id = $2 AND asset = $3`,
		h.Amount.Units, h.AccountID, h.Amount.Asset)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("balance row missing for account %s asset %s", h.AccountID, h.Amount.Asset)
	}
	return nil
}

// CaptureHold frees the held funds and marks the hold captured, optionally
// linking the posted transaction that moved the money. Partial captures
// release the remainder (reflected in the event payload).
func (s *Store) CaptureHold(ctx context.Context, tenantID, id uuid.UUID, amount *money.Amount, transactionID *uuid.UUID, movement *domain.MovementRef, now time.Time) (domain.Hold, error) {
	var out domain.Hold
	var expired error
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		mv, err := lockHoldMovement(ctx, tx, movement)
		if err != nil {
			return err
		}
		h, err := getHoldTx(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if h.Due(now) {
			expired = h.CheckNotExpired(now)
			return expireHoldTx(ctx, tx, h, now)
		}
		if err := checkHoldSettleable(h, now); err != nil {
			return err
		}
		if err := admitHoldMovement(ctx, tx, h, mv, movement, now); err != nil {
			return err
		}
		captured := h.Amount
		if amount != nil {
			if amount.Asset != h.Amount.Asset {
				return fmt.Errorf("%w: capture asset %s does not match hold asset %s",
					app.ErrValidation, amount.Asset, h.Amount.Asset)
			}
			if amount.Units > h.Amount.Units {
				return fmt.Errorf("%w: capture amount %d exceeds hold amount %d",
					app.ErrValidation, amount.Units, h.Amount.Units)
			}
			captured = *amount
		}
		if transactionID != nil {
			var one int
			err := tx.QueryRow(ctx, `SELECT 1 FROM transactions WHERE id = $1`, *transactionID).Scan(&one)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("transaction %s: %w", *transactionID, app.ErrNotFound)
			}
			if err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE holds SET status = 'captured', captured_transaction_id = $2, updated_at = $3
			WHERE id = $1`, id, transactionID, now); err != nil {
			return err
		}
		if err := releaseHeld(ctx, tx, h); err != nil {
			return err
		}
		payload := app.HoldCapturedEvent{
			HoldID:         h.ID,
			LedgerID:       h.LedgerID,
			AccountID:      h.AccountID,
			CapturedAmount: app.NewEventMoney(captured),
			TransactionID:  transactionID,
			CapturedAt:     now,
		}
		if captured.Units < h.Amount.Units {
			remainder := app.NewEventMoney(money.Amount{Asset: h.Amount.Asset, Units: h.Amount.Units - captured.Units})
			payload.ReleasedAmount = &remainder
		}
		if err := insertOutbox(ctx, tx, events.TopicHoldCaptured, h.TenantID, payload); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Event{
			TenantID: h.TenantID, Action: "hold.capture", ResourceType: "hold", ResourceID: h.ID.String(),
			Before: map[string]any{"status": h.Status},
			After: map[string]any{"status": domain.HoldCaptured,
				"captured_amount": payload.CapturedAmount, "transaction_id": transactionID},
		}); err != nil {
			return err
		}
		h.Status = domain.HoldCaptured
		h.CapturedTransactionID = transactionID
		out = h
		return nil
	})
	if err == nil && expired != nil {
		return domain.Hold{}, expired
	}
	return out, mapErr(err)
}

// ReleaseHold frees the reserved funds without moving money.
func (s *Store) ReleaseHold(ctx context.Context, tenantID, id uuid.UUID, movement *domain.MovementRef, now time.Time) (domain.Hold, error) {
	var out domain.Hold
	var expired error
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		mv, err := lockHoldMovement(ctx, tx, movement)
		if err != nil {
			return err
		}
		h, err := getHoldTx(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if h.Due(now) {
			expired = h.CheckNotExpired(now)
			return expireHoldTx(ctx, tx, h, now)
		}
		if err := checkHoldSettleable(h, now); err != nil {
			return err
		}
		if err := admitHoldMovement(ctx, tx, h, mv, movement, now); err != nil {
			return err
		}
		if err := releaseHoldTx(ctx, tx, h, "released", now); err != nil {
			return err
		}
		h.Status = domain.HoldReleased
		out = h
		return nil
	})
	if err == nil && expired != nil {
		return domain.Hold{}, expired
	}
	return out, mapErr(err)
}

// releaseHoldTx releases an active hold the caller has locked: an explicit
// release (reason released) or the close of its movement (movement_closed).
func releaseHoldTx(ctx context.Context, tx pgx.Tx, h domain.Hold, reason string, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		UPDATE holds SET status = 'released', updated_at = $2 WHERE id = $1`, h.ID, now); err != nil {
		return err
	}
	if err := releaseHeld(ctx, tx, h); err != nil {
		return err
	}
	payload := app.HoldReleasedEvent{
		HoldID:     h.ID,
		LedgerID:   h.LedgerID,
		AccountID:  h.AccountID,
		Amount:     app.NewEventMoney(h.Amount),
		Reason:     reason,
		ReleasedAt: now,
	}
	if err := insertOutbox(ctx, tx, events.TopicHoldReleased, h.TenantID, payload); err != nil {
		return err
	}
	after := map[string]any{"status": domain.HoldReleased}
	if reason != "released" {
		after["reason"] = reason
	}
	return audit.Record(ctx, tx, audit.Event{
		TenantID: h.TenantID, Action: "hold.release", ResourceType: "hold", ResourceID: h.ID.String(),
		Before: map[string]any{"status": h.Status},
		After:  after,
	})
}

// ExtendHold moves expires_at of an active hold forward under the hold's row
// lock (taken after its movement's, the order of every other hold write). The
// balance row is untouched: the reservation is the same. A due hold is expired
// first, like a capture, so the sweeper and an extend cannot both win.
func (s *Store) ExtendHold(ctx context.Context, tenantID, id uuid.UUID, expiresAt, now time.Time) (domain.Hold, bool, error) {
	var out domain.Hold
	var expired error
	replayed := false
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		h, err := getHoldTx(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if h.Movement != nil {
			if _, err := lockMovementTx(ctx, tx, h.Movement.ID, uuid.Nil); err != nil {
				return err
			}
		}
		if h, err = getHoldTx(ctx, tx, id, true); err != nil {
			return err
		}
		if h.Due(now) {
			expired = h.CheckNotExpired(now)
			return expireHoldTx(ctx, tx, h, now)
		}
		if err := checkHoldSettleable(h, now); err != nil {
			return err
		}
		if expiresAt.Equal(h.ExpiresAt) {
			out, replayed = h, true
			return nil
		}
		if expiresAt.Before(h.ExpiresAt) {
			return fmt.Errorf("%w: expires_at %s is before the current %s; a hold can only be extended",
				app.ErrValidation, expiresAt.Format(time.RFC3339), h.ExpiresAt.UTC().Format(time.RFC3339))
		}
		if _, err := tx.Exec(ctx, `UPDATE holds SET expires_at = $2, updated_at = $3 WHERE id = $1`,
			id, expiresAt, now); err != nil {
			return err
		}
		payload := app.HoldExtendedEvent{
			HoldID: h.ID, LedgerID: h.LedgerID, AccountID: h.AccountID,
			Amount:            app.NewEventMoney(h.Amount),
			PreviousExpiresAt: h.ExpiresAt, ExpiresAt: expiresAt, ExtendedAt: now,
		}
		if err := insertOutbox(ctx, tx, events.TopicHoldExtended, h.TenantID, payload); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Event{
			TenantID: h.TenantID, Action: "hold.extend", ResourceType: "hold", ResourceID: h.ID.String(),
			Before: map[string]any{"expires_at": h.ExpiresAt},
			After:  map[string]any{"expires_at": expiresAt},
		}); err != nil {
			return err
		}
		h.ExpiresAt = expiresAt
		out = h
		return nil
	})
	if err == nil && expired != nil {
		return domain.Hold{}, false, expired
	}
	return out, replayed, mapErr(err)
}

// lockHoldMovement takes the row lock of the movement a capture or release
// names before the hold's own, the order a tagged transaction that settles a
// hold uses too (movement, then hold), so the two never wait on each other. The
// hold's ledger is not known yet; admitHoldMovement checks it.
func lockHoldMovement(ctx context.Context, tx pgx.Tx, ref *domain.MovementRef) (domain.Movement, error) {
	if ref == nil {
		return domain.Movement{}, nil
	}
	return lockMovementTx(ctx, tx, ref.ID, uuid.Nil)
}

// admitHoldMovement judges a capture or release against the locked movement,
// once the hold is known to be settleable (a hold that expired, or is already
// settled, moves nothing). The hold must belong to the movement it names; that
// also puts the movement in the hold's ledger.
func admitHoldMovement(ctx context.Context, tx pgx.Tx, h domain.Hold, mv domain.Movement, ref *domain.MovementRef, at time.Time) error {
	if ref == nil {
		return nil
	}
	if h.Movement == nil || h.Movement.ID != ref.ID {
		return fmt.Errorf("%w: hold %s does not belong to movement %s", app.ErrValidation, h.ID, ref.ID)
	}
	return admitMovementTx(ctx, tx, mv, ref.Stage, at)
}

// checkHoldSettleable is the state check shared by every capture and release:
// an expired hold (swept or past expires_at) is ErrHoldExpired, any other
// non-active state a conflict.
func checkHoldSettleable(h domain.Hold, now time.Time) error {
	if err := h.CheckNotExpired(now); err != nil {
		return err
	}
	if h.Status != domain.HoldActive {
		return fmt.Errorf("%w: hold is already %s", app.ErrInvalidState, h.Status)
	}
	return nil
}

// expireHoldTx moves a due hold to expired and frees its reservation, with
// the same row locks as a release (hold, then balance row): available =
// posted - held stays exact at every commit. A capture or release that finds
// its hold due calls it too and reports ErrHoldExpired only after COMMIT, so
// the funds are freed once even before the sweeper runs. The audit row is written by
// "system": expiry is the clock's decision, not the caller's.
func expireHoldTx(ctx context.Context, tx pgx.Tx, h domain.Hold, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		UPDATE holds SET status = 'expired', updated_at = $2 WHERE id = $1`, h.ID, now); err != nil {
		return err
	}
	if err := releaseHeld(ctx, tx, h); err != nil {
		return err
	}
	payload := app.HoldExpiredEvent{
		HoldID:    h.ID,
		LedgerID:  h.LedgerID,
		AccountID: h.AccountID,
		Amount:    app.NewEventMoney(h.Amount),
		ExpiresAt: h.ExpiresAt,
		ExpiredAt: now,
	}
	if err := insertOutbox(ctx, tx, events.TopicHoldExpired, h.TenantID, payload); err != nil {
		return err
	}
	return audit.Record(audit.WithActor(ctx, audit.ActorSystem), tx, audit.Event{
		TenantID: h.TenantID, Action: "hold.expire", ResourceType: "hold", ResourceID: h.ID.String(),
		Before: map[string]any{"status": h.Status, "expires_at": h.ExpiresAt},
		After:  map[string]any{"status": domain.HoldExpired},
	})
}

// DueHolds lists up to limit active holds past expires_at at now, across
// tenants, through the maint-owned due_holds() (holds are FORCE RLS).
func (s *Store) DueHolds(ctx context.Context, now time.Time, limit int) ([]app.HoldRef, error) {
	rows, err := s.pool.Query(ctx, `SELECT tenant_id, id FROM due_holds($1, $2)`, now, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.HoldRef, error) {
		var r app.HoldRef
		return r, row.Scan(&r.TenantID, &r.ID)
	})
}

// ProviderLedgers lists the ledgers that have an account naming a provider,
// across tenants, through the maint-owned provider_ledgers() (accounts are
// FORCE RLS). It returns ids only.
func (s *Store) ProviderLedgers(ctx context.Context) ([]app.LedgerRef, error) {
	rows, err := s.pool.Query(ctx, `SELECT tenant_id, ledger_id FROM provider_ledgers()`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.LedgerRef, error) {
		var r app.LedgerRef
		return r, row.Scan(&r.TenantID, &r.ID)
	})
}

// PublishBackingBreaks writes one ledger.provider_backing.broken event per
// break to the outbox, in the ledger's tenant, and one
// ledger.provider_backing.checked event for the pass (also when there are no
// breaks), so reconciliation can close the exceptions of breaks that are gone.
func (s *Store) PublishBackingBreaks(ctx context.Context, tenantID, ledgerID uuid.UUID, breaks []domain.BackingBreak, now time.Time) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		for _, b := range breaks {
			if err := insertOutbox(ctx, tx, events.TopicProviderBackingBroken, tenantID,
				app.NewProviderBackingBrokenEvent(ledgerID, b, now)); err != nil {
				return err
			}
		}
		return insertOutbox(ctx, tx, events.TopicProviderBackingChecked, tenantID,
			app.NewProviderBackingCheckedEvent(ledgerID, breaks, now))
	})
	return mapErr(err)
}

// ExpireHold expires one hold in its tenant if it is still due at now. It
// reports false when a capture, release or another sweeper got there first.
func (s *Store) ExpireHold(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (bool, error) {
	expired := false
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		h, err := getHoldTx(ctx, tx, id, true)
		if err != nil || !h.Due(now) {
			return err
		}
		expired = true
		return expireHoldTx(ctx, tx, h, now)
	})
	return expired && err == nil, mapErr(err)
}

// GetHold fetches one hold.
func (s *Store) GetHold(ctx context.Context, tenantID, id uuid.UUID) (domain.Hold, error) {
	var out domain.Hold
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		h, err := getHoldTx(ctx, tx, id, false)
		out = h
		return err
	})
	return out, err
}

// ---- reports ------------------------------------------------------------------

// TrialBalance aggregates account_balances per account/asset for a ledger and
// computes per-asset totals with the debits == credits sanity check. When asOf
// is set, the state is reconstructed by aggregating postings of transactions
// with effective_at <= asOf (posted or later reversed) instead of reading the
// running account_balances. A non-nil from (always with asOf) narrows that
// reconstruction to effective_at in [from, asOf]: a period result.
func (s *Store) TrialBalance(ctx context.Context, tenantID, ledgerID uuid.UUID, from, asOf *time.Time) (domain.TrialBalance, error) {
	out := domain.TrialBalance{LedgerID: ledgerID, From: from, AsOf: time.Now().UTC()}
	if asOf != nil {
		out.AsOf = *asOf
	}
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM ledgers WHERE id = $1`, ledgerID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		var rows pgx.Rows
		if asOf == nil {
			rows, err = tx.Query(ctx, `
				SELECT b.account_id, a.name, a.type, b.asset, b.posted_debits, b.posted_credits
				FROM account_balances b
				JOIN accounts a ON a.id = b.account_id
				WHERE a.ledger_id = $1
				ORDER BY a.path, b.asset`, ledgerID)
		} else {
			// Historical reconstruction from postings. A 'reversed' status
			// means the transaction WAS posted and later compensated: its
			// postings still count at any as_of on or after its effective_at
			// (the reversal carries its own, later, effective_at).
			rows, err = tx.Query(ctx, `
				SELECT p.account_id, a.name, a.type, p.asset,
				       COALESCE(SUM(p.amount) FILTER (WHERE p.direction = 'DEBIT'),  0),
				       COALESCE(SUM(p.amount) FILTER (WHERE p.direction = 'CREDIT'), 0)
				FROM postings p
				JOIN transactions t ON t.id = p.transaction_id
				JOIN accounts a ON a.id = p.account_id
				WHERE a.ledger_id = $1
				  AND t.status IN ('posted', 'reversed')
				  AND t.effective_at <= $2
				  AND ($3::timestamptz IS NULL OR t.effective_at >= $3)
				GROUP BY p.account_id, a.name, a.path, a.type, p.asset
				ORDER BY a.path, p.asset`, ledgerID, *asOf, from)
		}
		defer rows.Close()
		totals := make(map[string]*domain.TrialBalanceTotal)
		order := make([]string, 0, 4)
		for rows.Next() {
			var r domain.TrialBalanceRow
			var typ string
			if err := rows.Scan(&r.AccountID, &r.AccountName, &typ, &r.Asset, &r.Debits, &r.Credits); err != nil {
				return err
			}
			r.AccountType = domain.AccountType(typ)
			out.Rows = append(out.Rows, r)
			t, ok := totals[r.Asset]
			if !ok {
				t = &domain.TrialBalanceTotal{Asset: r.Asset}
				totals[r.Asset] = t
				order = append(order, r.Asset)
			}
			t.Debits += r.Debits
			t.Credits += r.Credits
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, asset := range order {
			t := totals[asset]
			t.Balanced = t.Debits == t.Credits
			out.Totals = append(out.Totals, *t)
		}
		return nil
	})
	return out, err
}

// statementRawSums aggregates the raw (debits - credits) sum per asset over
// the postings of an account within a time filter. SQL does all summing.
func statementRawSums(ctx context.Context, tx pgx.Tx, acc domain.Account, meta *app.MetadataMatch, cond string, args ...any) (map[string]int64, error) {
	// $1-$3 are the account scope; cond uses $4.. for its own arguments.
	args = append([]any{acc.LedgerID, acc.ID, acc.Path}, args...)
	metaCond := ""
	if meta != nil {
		args = append(args, metaContains(meta))
		metaCond = fmt.Sprintf(` AND t.metadata @> $%d::jsonb`, len(args))
	}
	rows, err := tx.Query(ctx, `
		SELECT p.asset,
		       COALESCE(SUM(CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END), 0)
		FROM postings p
		JOIN transactions t ON t.id = p.transaction_id
		WHERE p.account_id IN (`+subtreeIDs(1)+`)
		  AND t.status IN ('posted', 'reversed')
		  AND `+cond+metaCond+`
		GROUP BY p.asset`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var asset string
		var raw int64
		if err := rows.Scan(&asset, &raw); err != nil {
			return nil, err
		}
		out[asset] = raw
	}
	return out, rows.Err()
}

// Statement builds the account statement for [from, to]: the opening balance
// aggregates postings with effective_at < from, entries carry a per-asset
// running balance computed with a SQL window function over the whole period
// (so pagination never breaks the accumulation), and the closing balance is
// opening + the period totals. All sums happen in SQL.
func (s *Store) Statement(ctx context.Context, tenantID, accountID uuid.UUID, from, to time.Time, meta *app.MetadataMatch, page app.Page) (domain.Statement, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var out domain.Statement
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		account, err := getAccountTx(ctx, tx, accountID)
		if err != nil {
			return err
		}
		out = domain.Statement{Account: account, From: from, To: to}
		nb := account.NormalBalance

		// Opening: everything strictly before the period.
		openingRaw, err := statementRawSums(ctx, tx, account, meta, `t.effective_at < $4`, from)
		if err != nil {
			return err
		}
		// Period totals: closing = opening + period, per asset.
		periodRaw, err := statementRawSums(ctx, tx, account, meta,
			`t.effective_at >= $4 AND t.effective_at <= $5`, from, to)
		if err != nil {
			return err
		}

		assets := make(map[string]bool, len(openingRaw)+len(periodRaw))
		for a := range openingRaw {
			assets[a] = true
		}
		for a := range periodRaw {
			assets[a] = true
		}
		names := make([]string, 0, len(assets))
		for a := range assets {
			names = append(names, a)
		}
		sort.Strings(names)
		for _, a := range names {
			out.Opening = append(out.Opening, domain.AssetBalance{
				Asset: a, Units: domain.SignRaw(nb, openingRaw[a])})
			out.Closing = append(out.Closing, domain.AssetBalance{
				Asset: a, Units: domain.RunningBalance(nb, openingRaw[a], periodRaw[a])})
		}

		// Entries: the window runs over the WHOLE period partitioned by
		// asset; the keyset cursor and LIMIT are applied outside, so every
		// page sees the correct cumulative value.
		// A parent account's statement covers its whole subtree; each entry
		// says which account it hit.
		entryArgs := []any{account.LedgerID, account.ID, account.Path, from, to, cAt, cID, normalizeLimit(page.Limit)}
		metaCond := ""
		if meta != nil {
			entryArgs = append(entryArgs, metaContains(meta))
			metaCond = ` AND t.metadata @> $9::jsonb`
		}
		rows, err := tx.Query(ctx, `
			WITH period AS (
				SELECT p.id, p.transaction_id, t.reference, p.direction, p.asset, p.amount,
				       p.account_id, a.path AS account_path,
				       t.effective_at,
				       SUM(CASE WHEN p.direction = 'DEBIT' THEN p.amount ELSE -p.amount END)
				           OVER (PARTITION BY p.asset ORDER BY t.effective_at, p.id) AS running_raw
				FROM postings p
				JOIN transactions t ON t.id = p.transaction_id
				JOIN accounts a ON a.id = p.account_id
				WHERE p.account_id IN (`+subtreeIDs(1)+`)
				  AND t.status IN ('posted', 'reversed')
				  AND t.effective_at >= $4 AND t.effective_at <= $5`+metaCond+`
			)
			SELECT id, transaction_id, reference, direction, asset, amount, effective_at, running_raw,
			       account_id, account_path
			FROM period
			WHERE ($6::timestamptz IS NULL OR (effective_at, id) > ($6, $7::uuid))
			ORDER BY effective_at, id
			LIMIT $8`, entryArgs...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.StatementEntry
			var dir, asset string
			var units, runningRaw int64
			if err := rows.Scan(&e.PostingID, &e.TransactionID, &e.Reference, &dir, &asset,
				&units, &e.EffectiveAt, &runningRaw, &e.AccountID, &e.AccountPath); err != nil {
				return err
			}
			e.Direction = domain.Direction(dir)
			e.Amount = money.Amount{Asset: asset, Units: units}
			e.Running = domain.RunningBalance(nb, openingRaw[asset], runningRaw)
			out.Entries = append(out.Entries, e)
		}
		return rows.Err()
	})
	return out, err
}

// VerifyBalances recomputes posted/pending/held balances from the postings and
// active holds of a ledger and returns the (account, asset) rows where the
// derived account_balances table disagrees (LC integrity verifier). An empty
// result means the derived table is consistent with its source of truth.
func (s *Store) VerifyBalances(ctx context.Context, tenantID, ledgerID uuid.UUID) ([]domain.BalanceDiscrepancy, error) {
	return s.RebuildBalances(ctx, tenantID, ledgerID, nil, false, nil)
}

// ChainOverride is the operator's -force on rebuild-balances: rewrite the
// drifted rows although the journal chain does not verify. Reason is required
// and goes to the audit row.
type ChainOverride struct {
	Reason string
}

// ChainBrokenError refuses a rebuild with apply whose ledger's journal chain
// does not verify. The drifted rows may be the only trace of an edit made
// around the guards; rewriting them would erase it.
type ChainBrokenError struct {
	Breaks []domain.ChainBreak
}

func (e *ChainBrokenError) Error() string {
	return fmt.Sprintf("journal hash chain is broken (%d breaks): rebuild refused", len(e.Breaks))
}

// RebuildBalances reports the drift of a ledger's account_balances (or of one
// account's, when accountID is set) and, with apply, rewrites the drifted rows
// from postings and active holds in the same transaction, under the posting
// path's locks (see migration 0013). It returns the drift found before the fix;
// a second run on a consistent ledger returns nothing and changes nothing.
//
// With apply, the ledger's chain is verified in that same transaction first: a
// broken chain returns a ChainBrokenError and writes nothing, unless override
// is set. The audit row records the chain's breaks and the override's reason.
func (s *Store) RebuildBalances(ctx context.Context, tenantID, ledgerID uuid.UUID, accountID *uuid.UUID, apply bool, override *ChainOverride) ([]domain.BalanceDiscrepancy, error) {
	if apply && override != nil && strings.TrimSpace(override.Reason) == "" {
		return nil, errors.New("a forced rebuild needs a reason")
	}
	var out []domain.BalanceDiscrepancy
	var chainBreaks int
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM ledgers WHERE id = $1`, ledgerID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if accountID != nil {
			err := tx.QueryRow(ctx, `SELECT 1 FROM accounts WHERE id = $1 AND ledger_id = $2`, *accountID, ledgerID).Scan(&one)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("account %s in ledger %s: %w", *accountID, ledgerID, app.ErrNotFound)
			}
			if err != nil {
				return err
			}
		}
		if apply {
			breaks, err := verifyChainTx(ctx, tx, ledgerID)
			if err != nil {
				return err
			}
			if len(breaks) > 0 && override == nil {
				return &ChainBrokenError{Breaks: breaks}
			}
			chainBreaks = len(breaks)
		}
		rows, err := tx.Query(ctx, `SELECT * FROM rebuild_account_balances($1, $2, $3)`, ledgerID, accountID, apply)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d domain.BalanceDiscrepancy
			if err := rows.Scan(&d.AccountID, &d.Asset,
				&d.ComputedPostedDebits, &d.StoredPostedDebits,
				&d.ComputedPostedCredits, &d.StoredPostedCredits,
				&d.ComputedPendingDebits, &d.StoredPendingDebits,
				&d.ComputedPendingCredits, &d.StoredPendingCredits,
				&d.ComputedHeld, &d.StoredHeld); err != nil {
				return err
			}
			out = append(out, d)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Every -apply run is recorded, even one that found no drift; the dry
		// run (and the verifier built on it) changes nothing and leaves no row.
		if !apply {
			return nil
		}
		after := map[string]any{
			"account_id": accountID, "drifted_rows": len(out), "chain_breaks": chainBreaks,
			"forced": override != nil, "reason": "",
		}
		if override != nil {
			after["reason"] = override.Reason
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "balances.rebuild", ResourceType: "ledger", ResourceID: ledgerID.String(),
			After: after,
		})
	})
	return out, err
}

// chainHeadsTx reads the last link of the tenant's ledgers (one ledger when
// ledgerID is set), in ledger id order. The head is found through the
// (ledger_id, journal_number) unique index, so it costs one index probe per
// ledger.
func chainHeadsTx(ctx context.Context, tx pgx.Tx, ledgerID *uuid.UUID) ([]domain.ChainHead, error) {
	rows, err := tx.Query(ctx, `
		SELECT l.tenant_id, l.id, COALESCE(h.journal_number, 0),
		       COALESCE(h.entry_hash, decode(repeat('00', 32), 'hex')), h.posted_at
		FROM ledgers l
		LEFT JOIN LATERAL (
			SELECT t.journal_number, t.entry_hash, COALESCE(t.posted_at, t.created_at) AS posted_at
			FROM transactions t
			WHERE t.ledger_id = l.id AND t.journal_number IS NOT NULL
			ORDER BY t.journal_number DESC
			LIMIT 1
		) h ON true
		WHERE ($1::uuid IS NULL OR l.id = $1)
		ORDER BY l.id`, ledgerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ChainHead
	for rows.Next() {
		var h domain.ChainHead
		if err := rows.Scan(&h.TenantID, &h.LedgerID, &h.JournalNumber, &h.EntryHash, &h.PostedAt); err != nil {
			return nil, err
		}
		if h.PostedAt != nil {
			utc := h.PostedAt.UTC()
			h.PostedAt = &utc
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ChainHeads returns the head of every ledger of the tenant: what the daily
// anchor publishes (docs/ledger-hash-chain.md).
func (s *Store) ChainHeads(ctx context.Context, tenantID uuid.UUID) ([]domain.ChainHead, error) {
	var out []domain.ChainHead
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = chainHeadsTx(ctx, tx, nil)
		return err
	})
	return out, err
}

// VerifyChain recomputes a ledger's journal hash chain (migration 0014) and
// returns its head and every broken link, in chain order; no breaks means the
// stored chain is intact. Read-only and lock-free.
func (s *Store) VerifyChain(ctx context.Context, tenantID, ledgerID uuid.UUID) (domain.ChainHead, []domain.ChainBreak, error) {
	var head domain.ChainHead
	var breaks []domain.ChainBreak
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		heads, err := chainHeadsTx(ctx, tx, &ledgerID)
		if err != nil {
			return err
		}
		if len(heads) == 0 {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		head = heads[0]
		breaks, err = verifyChainTx(ctx, tx, ledgerID)
		return err
	})
	return head, breaks, err
}

// verifyChainTx returns every broken link of a ledger's chain, in chain order,
// read within tx (see VerifyChain).
func verifyChainTx(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID) ([]domain.ChainBreak, error) {
	rows, err := tx.Query(ctx, `SELECT * FROM verify_ledger_chain($1)`, ledgerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var breaks []domain.ChainBreak
	for rows.Next() {
		var b domain.ChainBreak
		if err := rows.Scan(&b.JournalNumber, &b.TransactionID, &b.Problem, &b.Stored, &b.Expected); err != nil {
			return nil, err
		}
		breaks = append(breaks, b)
	}
	return breaks, rows.Err()
}

// ChainEntryHash returns the stored entry_hash at a position of a ledger's
// chain, to compare against an anchor. ErrNotFound when the position does not
// exist (an anchor ahead of the chain means entries were removed).
func (s *Store) ChainEntryHash(ctx context.Context, tenantID, ledgerID uuid.UUID, journalNumber int64) ([]byte, error) {
	var hash []byte
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		if journalNumber == 0 {
			// Position 0 is the genesis an empty ledger's anchor carries.
			hash = make([]byte, sha256.Size)
			return nil
		}
		err := tx.QueryRow(ctx, `SELECT entry_hash FROM transactions WHERE ledger_id = $1 AND journal_number = $2`,
			ledgerID, journalNumber).Scan(&hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s journal_number %d: %w", ledgerID, journalNumber, app.ErrNotFound)
		}
		return err
	})
	return hash, err
}

// ProviderAccountBalances returns the per-account/asset posted sums of every
// asset- or liability-type account of the tenant, straight from
// account_balances (never postings). A non-nil ledgerID keeps that ledger's
// accounts only.
func (s *Store) ProviderAccountBalances(ctx context.Context, tenantID, ledgerID uuid.UUID) ([]domain.ProviderAccountBalance, error) {
	var out []domain.ProviderAccountBalance
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT a.id, a.path, a.type, a.metadata, COALESCE(a.provider, ''), b.asset, b.posted_debits, b.posted_credits
			FROM account_balances b
			JOIN accounts a ON a.id = b.account_id
			WHERE a.type IN ('asset', 'liability')
			  AND ($1::uuid = '00000000-0000-0000-0000-000000000000' OR a.ledger_id = $1)
			ORDER BY a.path, b.asset`, ledgerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r domain.ProviderAccountBalance
			var typ string
			if err := rows.Scan(&r.AccountID, &r.Path, &typ, &r.Metadata, &r.Provider,
				&r.Asset, &r.PostedDebits, &r.PostedCredits); err != nil {
				return err
			}
			r.Type = domain.AccountType(typ)
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// FXConversionNets sums the posted debits - credits of the ledger's
// conversion accounts per asset, from account_balances.
func (s *Store) FXConversionNets(ctx context.Context, tenantID, ledgerID uuid.UUID) ([]domain.AssetNet, error) {
	var out []domain.AssetNet
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT b.asset, SUM(b.posted_debits - b.posted_credits)::bigint
			FROM account_balances b
			WHERE b.account_id IN (SELECT fx_account_id FROM posting_groups
			                       WHERE ledger_id = $1 AND fx_account_id IS NOT NULL)
			GROUP BY b.asset ORDER BY b.asset`, ledgerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n domain.AssetNet
			if err := rows.Scan(&n.Asset, &n.Net); err != nil {
				return err
			}
			out = append(out, n)
		}
		return rows.Err()
	})
	return out, err
}

// IntercompanyDueAccounts lists the due accounts, both sides, of the tenant's
// ledger transfers.
func (s *Store) IntercompanyDueAccounts(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT source_due_account_id FROM ledger_transfers
			UNION SELECT target_due_account_id FROM ledger_transfers`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	return out, err
}

// coverageSums folds the per-account posted sums of a ledger (the bal CTE:
// account_id, asset, posted_debits, posted_credits) into one row per asset,
// for the customer-class asset and liability accounts (the accts CTE: id,
// type, fund_class). Each account counts with its own rows, so a parent never
// adds its children twice. A liability account in the red (allow_negative)
// never lowers what is owed to the other customers: it counts as a receivable
// instead. The ::bigint casts make an int64 overflow of a sum an error
// instead of a wrong number.
const coverageSums = `
	SELECT b.asset,
	       COALESCE(SUM(b.posted_debits - b.posted_credits) FILTER (WHERE a.type = 'asset' AND a.liquidity = 'liquid'), 0)::bigint,
	       COALESCE(SUM(b.posted_credits - b.posted_debits) FILTER (WHERE a.type = 'liability'
	                AND b.posted_credits > b.posted_debits), 0)::bigint,
	       COALESCE(SUM(b.posted_debits - b.posted_credits) FILTER (WHERE a.type = 'liability'
	                AND b.posted_debits > b.posted_credits), 0)::bigint,
	       COUNT(*) FILTER (WHERE a.type = 'liability' AND b.posted_debits > b.posted_credits),
	       COALESCE(SUM(b.posted_debits - b.posted_credits) FILTER (WHERE a.type = 'asset' AND a.liquidity = 'claim'), 0)::bigint
	FROM bal b
	JOIN accts a ON a.id = b.account_id
	WHERE a.fund_class = 'customer' AND a.type IN ('asset', 'liability')
	GROUP BY b.asset
	ORDER BY b.asset`

// coverageNow reads the running account_balances and today's fund_class.
const coverageNowCTE = `
	WITH accts AS (SELECT id, type, fund_class, liquidity, path, metadata, provider FROM accounts WHERE ledger_id = $1),
	     bal AS (SELECT account_id, asset, posted_debits, posted_credits FROM account_balances)`

const coverageNow = coverageNowCTE + coverageSums

// coverageAsOf rebuilds the report at $2 the way TrialBalance does (postings of
// posted or later reversed transactions with effective_at <= $2) and with the
// fund_class each account had at $2. That class comes from audit_log: every
// change is an account.update row whose `before` holds the class it replaced,
// so the class at T is the `before` of the first change after T, or the
// current one if there is none. Rows from before 0017 carry no fund_class and
// are skipped.
const coverageAsOfCTE = `
	WITH accts AS (
	         SELECT a.id, a.type, a.path, a.metadata, a.provider, COALESCE((
	                    SELECT l.before->>'fund_class' FROM audit_log l
	                    WHERE l.tenant_id = a.tenant_id AND l.resource_type = 'account'
	                      AND l.resource_id = a.id::text AND l.action = 'account.update'
	                      AND l.before->>'fund_class' IS NOT NULL AND l.occurred_at > $2
	                    ORDER BY l.occurred_at, l.id LIMIT 1), a.fund_class) AS fund_class,
	                COALESCE((
	                    SELECT l.before->>'liquidity' FROM audit_log l
	                    WHERE l.tenant_id = a.tenant_id AND l.resource_type = 'account'
	                      AND l.resource_id = a.id::text AND l.action = 'account.update'
	                      AND l.before->>'liquidity' IS NOT NULL AND l.occurred_at > $2
	                    ORDER BY l.occurred_at, l.id LIMIT 1), a.liquidity) AS liquidity
	         FROM accounts a WHERE a.ledger_id = $1),
	     bal AS (
	         SELECT p.account_id, p.asset,
	                COALESCE(SUM(p.amount) FILTER (WHERE p.direction = 'DEBIT'), 0)  AS posted_debits,
	                COALESCE(SUM(p.amount) FILTER (WHERE p.direction = 'CREDIT'), 0) AS posted_credits
	         FROM postings p
	         JOIN transactions t ON t.id = p.transaction_id
	         WHERE t.ledger_id = $1 AND t.status IN ('posted', 'reversed') AND t.effective_at <= $2
	         GROUP BY p.account_id, p.asset)`

const coverageAsOf = coverageAsOfCTE + coverageSums

// exposureAccounts selects, per account and asset, what coverageSums sums over
// (the bal/accts CTEs, now or as of), with the path and metadata that name the
// provider or the holder. It sees the same fund_class and liquidity /coverage
// does, so the exposure views never disagree with it.
const exposureAccounts = `
	SELECT a.path, a.metadata, COALESCE(a.provider, ''), a.type, a.fund_class, a.liquidity, b.asset, b.posted_debits, b.posted_credits
	FROM bal b JOIN accts a ON a.id = b.account_id
	WHERE a.type IN ('asset', 'liability')
	ORDER BY a.path, b.asset`

// ProviderExposureData reads what the exposure views of a ledger are computed
// from: the ledger (its loss_allocation) and its per-account sums, now or asOf.
// The coverage is folded from those same sums (domain.CoverageOf), so the
// shortfall it reports is the one /coverage reports for the same instant.
func (s *Store) ProviderExposureData(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (domain.Ledger, []domain.ExposureAccount, error) {
	var (
		led  domain.Ledger
		accs []domain.ExposureAccount
	)
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		led, err = scanLedger(tx.QueryRow(ctx, `SELECT `+ledgerColumns+` FROM ledgers WHERE id = $1`, ledgerID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		var rows pgx.Rows
		if asOf == nil {
			rows, err = tx.Query(ctx, coverageNowCTE+exposureAccounts, ledgerID)
		} else {
			rows, err = tx.Query(ctx, coverageAsOfCTE+exposureAccounts, ledgerID, *asOf)
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a domain.ExposureAccount
			var typ, fc, liq string
			if err := rows.Scan(&a.Path, &a.Metadata, &a.Provider, &typ, &fc, &liq, &a.Asset, &a.PostedDebits, &a.PostedCredits); err != nil {
				return err
			}
			a.Type, a.FundClass, a.Liquidity = domain.AccountType(typ), domain.FundClass(fc), domain.Liquidity(liq)
			accs = append(accs, a)
		}
		return rows.Err()
	})
	return led, accs, err
}

// ProviderTrace reads what the by_provider fold walks (domain.TraceExposure):
// every account of the ledger, and the postings of its posted or later
// reversed transactions in commit order (journal_number), with effective_at <=
// asOf when set. Account attributes are today's.
func (s *Store) ProviderTrace(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (map[uuid.UUID]domain.TraceAccount, []domain.TracePosting, error) {
	var (
		accts    map[uuid.UUID]domain.TraceAccount
		postings []domain.TracePosting
	)
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		accts, postings, err = providerTraceTx(ctx, tx, ledgerID, asOf)
		return err
	})
	return accts, postings, err
}

func providerTraceTx(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID, asOf *time.Time) (map[uuid.UUID]domain.TraceAccount, []domain.TracePosting, error) {
	accts := map[uuid.UUID]domain.TraceAccount{}
	var postings []domain.TracePosting
	err := func() error {
		rows, err := tx.Query(ctx, `SELECT id, path, metadata, COALESCE(provider, ''), COALESCE(claim_provider, ''), type, fund_class, transit FROM accounts WHERE ledger_id = $1`, ledgerID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id uuid.UUID
			var a domain.TraceAccount
			var typ, fc string
			if err := rows.Scan(&id, &a.Path, &a.Metadata, &a.Provider, &a.ClaimProvider, &typ, &fc, &a.Transit); err != nil {
				rows.Close()
				return err
			}
			a.Type, a.FundClass = domain.AccountType(typ), domain.FundClass(fc)
			accts[id] = a
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `
			SELECT t.id, COALESCE(t.movement_id, '00000000-0000-0000-0000-000000000000'::uuid),
			       p.account_id, p.asset, p.direction = 'DEBIT', p.amount
			FROM transactions t JOIN postings p ON p.transaction_id = t.id
			WHERE t.ledger_id = $1 AND t.status IN ('posted', 'reversed')
			  AND ($2::timestamptz IS NULL OR t.effective_at <= $2)
			ORDER BY t.journal_number, p.id`, ledgerID, asOf)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p domain.TracePosting
			if err := rows.Scan(&p.Tx, &p.Movement, &p.Account, &p.Asset, &p.Debit, &p.Amount); err != nil {
				return err
			}
			postings = append(postings, p)
		}
		return rows.Err()
	}()
	return accts, postings, err
}

// Coverage reports the ledger's coverage now (from account_balances) or, with
// asOf, as it stood at that instant (see coverageAsOf).
func (s *Store) Coverage(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) ([]domain.CoverageRow, error) {
	var out []domain.CoverageRow
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = coverageTx(ctx, tx, ledgerID, asOf)
		return err
	})
	return out, err
}

func coverageTx(ctx context.Context, tx pgx.Tx, ledgerID uuid.UUID, asOf *time.Time) ([]domain.CoverageRow, error) {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ledgers WHERE id = $1)`, ledgerID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
	}
	var rows pgx.Rows
	var err error
	if asOf == nil {
		rows, err = tx.Query(ctx, coverageNow, ledgerID)
	} else {
		rows, err = tx.Query(ctx, coverageAsOf, ledgerID, *asOf)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.CoverageRow
	for rows.Next() {
		var r domain.CoverageRow
		if err := rows.Scan(&r.Asset, &r.Assets, &r.Liabilities, &r.Receivables, &r.NegativeAccounts, &r.Claims); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
