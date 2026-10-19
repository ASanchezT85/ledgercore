// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"fmt"
	"time"

	"github.com/google/uuid"
)

// CustodyBalance is one snapshot of what a custodian (bank, PSP) reports it
// holds for us on a ledger account, next to the balance the posting mirror
// gives for the same account, asset and cut-off (ADR-011). Snapshots are
// append-only evidence.
type CustodyBalance struct {
	ID        uuid.UUID
	TenantID  uuid.UUID
	SourceID  uuid.UUID
	AccountID uuid.UUID
	Asset     string
	AsOf      time.Time
	// Reported is the custodian's figure; Ledger is Σ debits − Σ credits of
	// the mirrored postings on AccountID up to AsOf. Both in minor units.
	Reported      int64
	Ledger        int64
	DiscrepancyID *uuid.UUID // set exactly when Reported != Ledger
	CreatedAt     time.Time
}

// Difference is what the custodian holds beyond the ledger (negative: less).
func (c CustodyBalance) Difference() int64 { return c.Reported - c.Ledger }

// BatchStatus is the state of a settlement batch. settled and mismatched are
// final.
type BatchStatus string

// Batch statuses.
const (
	BatchOpen       BatchStatus = "open"
	BatchSettled    BatchStatus = "settled"
	BatchMismatched BatchStatus = "mismatched"
)

// ValidBatchStatus reports whether s is one of the known statuses.
func ValidBatchStatus(s BatchStatus) bool {
	return s == BatchOpen || s == BatchSettled || s == BatchMismatched
}

// DefaultBatchMetadataKey is the transaction metadata key that tags a
// capture with its settlement batch when the batch names none.
const DefaultBatchMetadataKey = "settlement_id"

// SettlementBatch is a PSP settlement report: Gross captured, Fees kept,
// Net = Gross − Fees paid out to the source's account. It is checked against
// the ledger (captures tagged with the batch on the clearing account) and
// against the source's statement (one payout row whose external_ref is
// BatchRef).
type SettlementBatch struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	SourceID    uuid.UUID
	BatchRef    string
	AccountID   uuid.UUID // the clearing account the captures land on
	MetadataKey string
	Asset       string
	Gross       int64
	Fees        int64
	Status      BatchStatus
	// Captured is the ledger side at the last evaluation.
	Captured         *int64
	PayoutExternalID *uuid.UUID
	DiscrepancyID    *uuid.UUID
	EvaluatedAt      *time.Time
	CreatedAt        time.Time
}

// Net is what the PSP pays out.
func (b SettlementBatch) Net() int64 { return b.Gross - b.Fees }

// Validate checks a batch before it is stored.
func (b SettlementBatch) Validate() error {
	switch {
	case b.BatchRef == "" || len(b.BatchRef) > 255:
		return fmt.Errorf("batch_ref is required and must be at most 255 characters")
	case b.AccountID == uuid.Nil:
		return fmt.Errorf("account_id (the clearing account of the captures) is required")
	case b.MetadataKey == "" || len(b.MetadataKey) > 64:
		return fmt.Errorf("metadata_key must be 1 to 64 characters")
	case b.Asset == "" || len(b.Asset) > 12:
		return fmt.Errorf("asset is required")
	case b.Gross < 0 || b.Fees < 0 || b.Fees > b.Gross:
		return fmt.Errorf("gross and fees must be zero or positive, with fees <= gross")
	}
	return nil
}

// EvaluateBatch decides the state of an open batch. captured is the ledger
// side (debit legs tagged with the batch on the clearing account); payouts
// are the source's statement rows whose external_ref is the batch ref. With
// no payout yet the batch stays open: captures and payouts arrive on their
// own schedule. why explains a mismatch.
// ponytail: refunds inside a batch are not netted (only debit legs count);
// add a refunds field when a PSP reports them separately.
func EvaluateBatch(b SettlementBatch, captured int64, payouts []ExternalTransaction) (status BatchStatus, payout *ExternalTransaction, why string) {
	switch len(payouts) {
	case 0:
		return BatchOpen, nil, ""
	case 1:
	default:
		return BatchMismatched, &payouts[0], fmt.Sprintf("payout %q appears %d times on the statement", b.BatchRef, len(payouts))
	}
	p := &payouts[0]
	switch {
	case p.Asset != b.Asset:
		return BatchMismatched, p, fmt.Sprintf("payout is in %s, batch is in %s", p.Asset, b.Asset)
	case p.Amount != b.Net():
		return BatchMismatched, p, fmt.Sprintf("payout is %d %s, batch net is %d (gross %d − fees %d)", p.Amount, b.Asset, b.Net(), b.Gross, b.Fees)
	case captured != b.Gross:
		return BatchMismatched, p, fmt.Sprintf("ledger captured %d %s, batch gross is %d", captured, b.Asset, b.Gross)
	}
	return BatchSettled, p, ""
}
