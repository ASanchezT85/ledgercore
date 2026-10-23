// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

// TransferSide is one ledger's half of a transfer between ledgers (ADR-015):
// a posted transaction of that ledger and its inter-ledger (due-to /
// due-from) account.
type TransferSide struct {
	LedgerID     uuid.UUID   `json:"ledger_id"`
	DueAccountID uuid.UUID   `json:"due_account_id"`
	Transaction  Transaction `json:"transaction"`
}

// LedgerTransfer correlates two transactions in two ledgers of a tenant.
type LedgerTransfer struct {
	ID             uuid.UUID `json:"id"`
	TenantID       uuid.UUID `json:"tenant_id"`
	IdempotencyKey string    `json:"idempotency_key"`
	Reference      string    `json:"reference,omitempty"`
	Description    string    `json:"description,omitempty"`
	// EffectiveAtProvided is part of the idempotency fingerprint; both sides
	// share the transfer's effective_at.
	EffectiveAtProvided bool         `json:"-"`
	Source              TransferSide `json:"source"`
	Target              TransferSide `json:"target"`
	// FX is the quote that prices the conversion and the account whose legs
	// it judges (ADR-018); nil for a transfer that converts nothing.
	FX        *GroupFX  `json:"fx,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Transfer violations.
var (
	ErrInvalidTransfer    = errors.New("domain: invalid ledger transfer")
	ErrTransferUnbalanced = errors.New("domain: the due accounts of a ledger transfer do not eliminate")
)

// CheckElimination enforces what the database checks again at COMMIT: the
// two sides are in two different ledgers, and the due accounts eliminate:
// per asset, the source due account's net plus the target due account's net
// is zero, and the source due account moves in at least one asset.
func (t LedgerTransfer) CheckElimination() error {
	if t.Source.LedgerID == t.Target.LedgerID {
		return fmt.Errorf("%w: source and target must be two different ledgers", ErrInvalidTransfer)
	}
	net := func(due uuid.UUID, tx Transaction) map[string]int64 {
		out := map[string]int64{}
		for _, p := range tx.Postings {
			if p.AccountID != due {
				continue
			}
			if p.Direction == DirectionDebit {
				out[p.Amount.Asset] += p.Amount.Units
			} else {
				out[p.Amount.Asset] -= p.Amount.Units
			}
		}
		return out
	}
	src, dst := net(t.Source.DueAccountID, t.Source.Transaction), net(t.Target.DueAccountID, t.Target.Transaction)
	assets := map[string]bool{}
	moved := false
	for a, n := range src {
		assets[a] = true
		moved = moved || n != 0
	}
	for a := range dst {
		assets[a] = true
	}
	sorted := make([]string, 0, len(assets))
	for a := range assets {
		sorted = append(sorted, a)
	}
	sort.Strings(sorted)
	for _, a := range sorted {
		if src[a]+dst[a] != 0 {
			return fmt.Errorf("%w: in %s the source due account nets %d and the target due account %d",
				ErrTransferUnbalanced, a, src[a], dst[a])
		}
	}
	if !moved {
		return fmt.Errorf("%w: the source due account does not move", ErrTransferUnbalanced)
	}
	return nil
}

// LedgerTransferReversal is the pair of reversals of a ledger transfer (6.22):
// one per side, each linked to its side by reverses_id.
type LedgerTransferReversal struct {
	TransferID uuid.UUID   `json:"transfer_id"`
	Source     Transaction `json:"source"`
	Target     Transaction `json:"target"`
}

// IntercompanyBreak is a transfer whose due accounts, reversals included, do
// not eliminate for an asset. Net is debits minus credits of the two due
// accounts together; zero never appears.
type IntercompanyBreak struct {
	TransferID     uuid.UUID
	SourceLedgerID uuid.UUID
	TargetLedgerID uuid.UUID
	Asset          string
	Net            int64
}

// PairReversalScopes splits the amount of a partial pair reversal between the
// two sides: amount is in the source side's asset, and the target side is
// scaled by the same proportion (rounded down). A nil amount reverses both in
// full. The database judges the elimination of the result at COMMIT.
func PairReversalScopes(source, target Transaction, amount *money.Amount) (src, dst ReversalScope, err error) {
	if amount == nil {
		return src, dst, nil
	}
	_, srcTotal, srcSingle := PostingTotal(source)
	_, dstTotal, dstSingle := PostingTotal(target)
	if !srcSingle || !dstSingle || srcTotal <= 0 {
		return src, dst, fmt.Errorf("%w: only a single-asset transfer is reversed in part", ErrReversalAmount)
	}
	if amount.Units <= 0 || amount.Units > srcTotal {
		return src, dst, fmt.Errorf("%w: amount must be between 1 and %d", ErrReversalAmount, srcTotal)
	}
	units, _ := mulDiv(dstTotal, amount.Units, srcTotal)
	if units <= 0 {
		return src, dst, fmt.Errorf("%w: amount is too small for the target side", ErrReversalAmount)
	}
	asset, _, _ := PostingTotal(target)
	return ReversalScope{Amount: amount}, ReversalScope{Amount: &money.Amount{Asset: asset, Units: units}}, nil
}
