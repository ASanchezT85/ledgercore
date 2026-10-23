// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// SweepHolder closes the holder whose parent account is id (ADR-020 §7).
//
// Under the ledger FOR UPDATE (the dormant leaf may be created) and the
// holder's accounts FOR UPDATE in id order, it moves what every liability leaf
// holds to liabilities:holder:<h>:dormant in ONE posted transaction, freezes
// that leaf, and closes the other leaves with the same emptiness check as
// PATCH. Any refusal rolls the whole call back. A repeat finds the leaves
// closed and the money moved, and changes nothing.
func (s *Store) SweepHolder(ctx context.Context, tenantID, id uuid.UUID, c domain.FreezeChange, now time.Time) (app.DormantSweep, error) {
	var out app.DormantSweep
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		root, err := getAccountTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !domain.IsHolderRoot(root.Path) {
			return fmt.Errorf("account %s (%s) is not a holder's parent account (liabilities:holder:<h>): %w", root.ID, root.Path, app.ErrValidation)
		}
		if err := lockLedger(ctx, tx, root.LedgerID, "UPDATE"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+accountColumns+` FROM accounts
			WHERE ledger_id = $1 AND path COLLATE "C" >= $2::text || ':' AND path COLLATE "C" < $2::text || ';'
			ORDER BY id FOR UPDATE`, root.LedgerID, root.Path)
		if err != nil {
			return err
		}
		var kids []domain.Account
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				rows.Close()
				return err
			}
			kids = append(kids, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		dormantPath := domain.DormantPath(root.Path)
		var dormant *domain.Account
		var live []domain.Account // leaves to close
		var legs []domain.Posting
		moved := map[string]int64{}
		for i, a := range kids {
			switch {
			case a.Path == dormantPath:
				dormant = &kids[i]
				continue
			case !a.Postable || a.Status == domain.AccountClosed:
				continue
			case a.Status != domain.AccountActive:
				return fmt.Errorf("%w: account %s (%s) is frozen; unfreeze the holder before closing it", domain.ErrAccountInactive, a.ID, a.Path)
			}
			live = append(live, a)
			if a.Type != domain.AccountLiability {
				continue // a receivable must be empty: Apply refuses it below
			}
			bals, err := loadOwnBalancesTx(ctx, tx, a.ID)
			if err != nil {
				return err
			}
			for _, b := range bals {
				net := b.PostedNet(a.NormalBalance)
				switch {
				case b.Held != 0 || b.PendingDebits != 0 || b.PendingCredits != 0:
					return fmt.Errorf("%w: account %s has holds or draft transactions pending in %s; settle them first", domain.ErrAccountNotEmpty, a.ID, b.Asset)
				case net < 0:
					return fmt.Errorf("%w: account %s is %d %s in the red; the holder owes it", domain.ErrAccountNotEmpty, a.ID, net, b.Asset)
				case net > 0:
					legs = append(legs, domain.Posting{ID: uuid.New(), AccountID: a.ID, Direction: domain.DirectionDebit, Amount: money.Amount{Asset: b.Asset, Units: net}})
					moved[b.Asset] += net
				}
			}
		}
		if len(live) == 0 && len(legs) == 0 {
			out.Dormant = dormant
			return nil // a retry: already closed
		}

		assets := make([]string, 0, len(moved))
		for asset := range moved {
			assets = append(assets, asset)
		}
		sort.Strings(assets)
		if len(legs) > 0 {
			if dormant == nil {
				d, err := insertAccountTx(ctx, tx, domain.Account{ID: uuid.New(), TenantID: tenantID, LedgerID: root.LedgerID,
					Name: dormantPath, Path: dormantPath, Type: domain.AccountLiability, NormalBalance: domain.NormalCredit,
					Status: domain.AccountActive, FundClass: domain.FundCustomer, Liquidity: domain.LiquidityLiquid, CreatedAt: now})
				if err != nil {
					return err
				}
				dormant = &d
			}
			for _, asset := range assets {
				legs = append(legs, domain.Posting{ID: uuid.New(), AccountID: dormant.ID, Direction: domain.DirectionCredit, Amount: money.Amount{Asset: asset, Units: moved[asset]}})
			}
			t := domain.Transaction{ID: uuid.New(), TenantID: tenantID, LedgerID: root.LedgerID,
				Reference: "dormant_sweep:" + root.ID.String(), Description: "close of holder " + root.Path + ": " + c.Reason,
				Status: domain.TransactionPosted, EffectiveAt: now, PostedAt: &now, CreatedAt: now,
				Postings: legs, FrozenOverrideReason: c.Reason}
			t.IdempotencyKey = "dormant_sweep:" + t.ID.String()
			if _, _, err := createTransactionTx(ctx, tx, t, transactionFingerprint(t), txOpts{noStepUp: true}); err != nil {
				return err
			}
			out.TransactionID = t.ID
			for _, asset := range assets {
				out.Moved = append(out.Moved, money.Amount{Asset: asset, Units: moved[asset]})
			}
		}

		closed := domain.AccountClosed
		for _, before := range live {
			bals, err := loadOwnBalancesTx(ctx, tx, before.ID)
			if err != nil {
				return err
			}
			after, changed, err := before.Apply(domain.AccountUpdate{Status: &closed}, bals)
			if err != nil {
				return err
			}
			if !changed {
				continue
			}
			if err := writeAccountControlsTx(ctx, tx, tenantID, before, after, now); err != nil {
				return err
			}
			out.Closed = append(out.Closed, after)
		}
		sort.Slice(out.Closed, func(i, j int) bool { return out.Closed[i].Path < out.Closed[j].Path })

		if len(legs) > 0 {
			frozen, err := freezeLocked(ctx, tx, tenantID, []domain.Account{*dormant},
				domain.FreezeChange{Mode: domain.FreezeAll, Reason: c.Reason, CaseRef: c.CaseRef}, now,
				map[string]any{"root_account_id": root.ID, "dormant_sweep": true})
			if err != nil {
				return err
			}
			dormant = &frozen[0]
		}
		out.Dormant = dormant
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "holder.sweep", ResourceType: "account", ResourceID: root.ID.String(),
			After: map[string]any{"reason": c.Reason, "case_ref": c.CaseRef, "transaction_id": out.TransactionID,
				"moved": moved, "closed_accounts": len(out.Closed)},
		})
	})
	return out, mapErr(err)
}

// InactiveHolders lists the holders of the ledger whose liability leaves hold
// money and whose balances last changed before the cutoff, oldest first. A
// holder is liabilities:holder:<h> with leaves one level down; closed leaves,
// the dormant leaf and provider_claim accounts do not count, so a swept holder
// drops off the list.
//
// ponytail: aggregates in Go over every holder leaf of the ledger. Fine for tens
// of thousands of holders; push the grouping into SQL if a ledger has millions.
func (s *Store) InactiveHolders(ctx context.Context, tenantID, ledgerID uuid.UUID, before time.Time, limit int) ([]app.InactiveHolder, error) {
	type agg struct {
		last time.Time
		net  map[string]int64
	}
	byHolder := map[string]*agg{}
	roots := map[string]uuid.UUID{}
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT a.path, b.asset, b.posted_credits - b.posted_debits, b.updated_at
			FROM accounts a JOIN account_balances b ON b.account_id = a.id
			WHERE a.ledger_id = $1 AND a.type = 'liability' AND a.status <> 'closed'
			  AND a.path ~ '^liabilities:holder:[^:]+:[^:]+$' AND a.path !~ ':dormant$'`, ledgerID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var path, asset string
			var net int64
			var at time.Time
			if err := rows.Scan(&path, &asset, &net, &at); err != nil {
				rows.Close()
				return err
			}
			h := strings.Split(path, ":")[2]
			g := byHolder[h]
			if g == nil {
				g = &agg{net: map[string]int64{}}
				byHolder[h] = g
			}
			if at.After(g.last) {
				g.last = at
			}
			g.net[asset] += net
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT id, path FROM accounts WHERE ledger_id = $1 AND path ~ '^liabilities:holder:[^:]+$'`, ledgerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var path string
			if err := rows.Scan(&id, &path); err != nil {
				return err
			}
			roots[strings.Split(path, ":")[2]] = id
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapErr(err)
	}
	var out []app.InactiveHolder
	for h, g := range byHolder {
		var bals []money.Amount
		for asset, net := range g.net {
			if net != 0 {
				bals = append(bals, money.Amount{Asset: asset, Units: net})
			}
		}
		if len(bals) == 0 || !g.last.Before(before) {
			continue
		}
		sort.Slice(bals, func(i, j int) bool { return bals[i].Asset < bals[j].Asset })
		out = append(out, app.InactiveHolder{Holder: h, AccountID: roots[h], LastActivity: g.last, Balances: bals})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastActivity.Equal(out[j].LastActivity) {
			return out[i].LastActivity.Before(out[j].LastActivity)
		}
		return out[i].Holder < out[j].Holder
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
