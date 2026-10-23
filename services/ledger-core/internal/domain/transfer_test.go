// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestTransferCheckElimination(t *testing.T) {
	ledgerA, ledgerB := uuid.New(), uuid.New()
	cashA, dueFromB := uuid.New(), uuid.New() // ledger A
	cashB, dueToA := uuid.New(), uuid.New()   // ledger B
	// A pays 100 USD to B: A's cash goes down and B now owes A (due from B);
	// B's cash goes up and B owes A (due to A).
	transfer := func(a, b int64) LedgerTransfer {
		return LedgerTransfer{
			Source: TransferSide{LedgerID: ledgerA, DueAccountID: dueFromB, Transaction: Transaction{Postings: []Posting{
				leg(dueFromB, DirectionDebit, "USD", a), leg(cashA, DirectionCredit, "USD", a)}}},
			Target: TransferSide{LedgerID: ledgerB, DueAccountID: dueToA, Transaction: Transaction{Postings: []Posting{
				leg(cashB, DirectionDebit, "USD", b), leg(dueToA, DirectionCredit, "USD", b)}}},
		}
	}
	if err := transfer(10000, 10000).CheckElimination(); err != nil {
		t.Fatalf("eliminating pair = %v", err)
	}
	if err := transfer(10000, 9999).CheckElimination(); !errors.Is(err, ErrTransferUnbalanced) {
		t.Fatalf("unequal sides = %v, want ErrTransferUnbalanced", err)
	}
	// Both due accounts on the same side (both receivables) do not eliminate.
	same := transfer(100, 100)
	same.Target.Transaction.Postings = []Posting{leg(dueToA, DirectionDebit, "USD", 100), leg(cashB, DirectionCredit, "USD", 100)}
	if err := same.CheckElimination(); !errors.Is(err, ErrTransferUnbalanced) {
		t.Fatalf("same-side due accounts = %v, want ErrTransferUnbalanced", err)
	}
	// A due account that does not move is no transfer.
	idle := transfer(100, 100)
	idle.Source.DueAccountID, idle.Target.DueAccountID = uuid.New(), uuid.New()
	if err := idle.CheckElimination(); !errors.Is(err, ErrTransferUnbalanced) {
		t.Fatalf("idle due accounts = %v, want ErrTransferUnbalanced", err)
	}
	// One ledger is not a transfer between ledgers.
	one := transfer(100, 100)
	one.Target.LedgerID = ledgerA
	if err := one.CheckElimination(); !errors.Is(err, ErrInvalidTransfer) {
		t.Fatalf("same ledger = %v, want ErrInvalidTransfer", err)
	}
}
