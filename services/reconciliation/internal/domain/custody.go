// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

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
// Chargebacks and Refunds deducted, Net = Gross − Fees − Chargebacks −
// Refunds paid out to the source's account. It is checked against the ledger
// (captures and linked reversals tagged with the batch on the clearing
// account) and against the source's statement (one payout row whose
// external_ref is BatchRef).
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
	// Chargebacks and Refunds are what the PSP netted out of the payout.
	Chargebacks int64
	Refunds     int64
	Status      BatchStatus
	// Captured and Reversed are the ledger side at the last evaluation:
	// debit legs tagged with the batch, and credit legs of linked reversals
	// (the chargebacks and refunds booked against those captures).
	Captured         *int64
	Reversed         *int64
	PayoutExternalID *uuid.UUID
	DiscrepancyID    *uuid.UUID
	EvaluatedAt      *time.Time
	CreatedAt        time.Time
}

// Net is what the PSP pays out.
func (b SettlementBatch) Net() int64 { return b.Gross - b.Fees - b.Chargebacks - b.Refunds }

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
	case b.Gross < 0 || b.Fees < 0 || b.Chargebacks < 0 || b.Refunds < 0:
		return fmt.Errorf("gross, fees, chargebacks and refunds must be zero or positive")
	case b.Fees > b.Gross || b.Chargebacks > b.Gross-b.Fees || b.Refunds > b.Gross-b.Fees-b.Chargebacks:
		return fmt.Errorf("fees + chargebacks + refunds must not exceed gross")
	}
	return nil
}

// EvaluateBatch decides the state of an open batch. captured is the ledger
// side (debit legs tagged with the batch on the clearing account); payouts
// are the source's statement rows whose external_ref is the batch ref. With
// no payout yet the batch stays open: captures and payouts arrive on their
// own schedule. reversed is the ledger side of chargebacks + refunds (credit
// legs of linked reversals tagged with the batch). why explains a mismatch.
// ponytail: the ledger cannot tell a chargeback from a refund, so they are
// checked together; tag reversals with a kind if the split must be verified.
func EvaluateBatch(b SettlementBatch, captured, reversed int64, payouts []ExternalTransaction) (status BatchStatus, payout *ExternalTransaction, why string) {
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
		return BatchMismatched, p, fmt.Sprintf("payout is %d %s, batch net is %d (gross %d − fees %d − chargebacks %d − refunds %d)",
			p.Amount, b.Asset, b.Net(), b.Gross, b.Fees, b.Chargebacks, b.Refunds)
	case captured != b.Gross:
		return BatchMismatched, p, fmt.Sprintf("ledger captured %d %s, batch gross is %d", captured, b.Asset, b.Gross)
	case reversed != b.Chargebacks+b.Refunds:
		return BatchMismatched, p, fmt.Sprintf("ledger reversed %d %s through linked reversals, batch chargebacks + refunds is %d", reversed, b.Asset, b.Chargebacks+b.Refunds)
	}
	return BatchSettled, p, ""
}
