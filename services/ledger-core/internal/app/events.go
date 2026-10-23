// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Event payloads matching contracts/events/*.schema.json. They are built by
// the persistence adapter inside the business transaction and written to the
// outbox table; the poller publishes them to NATS later.

// EventMoney is the wire representation of a monetary amount: string-encoded
// int64 minor units, per the platform money contract.
type EventMoney struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

// NewEventMoney converts a money.Amount into its wire shape.
func NewEventMoney(a money.Amount) EventMoney {
	return EventMoney{Asset: a.Asset, Amount: strconv.FormatInt(a.Units, 10)}
}

// EventPosting is one transaction leg inside an event payload.
type EventPosting struct {
	AccountID uuid.UUID  `json:"account_id"`
	Direction string     `json:"direction"`
	Amount    EventMoney `json:"amount"`
}

// TransactionPostedEvent is the payload of ledger.transaction.posted.
type TransactionPostedEvent struct {
	TransactionID  uuid.UUID         `json:"transaction_id"`
	LedgerID       uuid.UUID         `json:"ledger_id"`
	IdempotencyKey string            `json:"idempotency_key"`
	Description    string            `json:"description,omitempty"`
	Postings       []EventPosting    `json:"postings"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	// Reverses is the original transaction when this one is a (partial)
	// reversal, so consumers keep the link (reconciliation, 6.13).
	Reverses *uuid.UUID `json:"reverses,omitempty"`
	PostedAt time.Time  `json:"posted_at"`
}

// NewTransactionPostedEvent builds the posted payload from a domain transaction.
func NewTransactionPostedEvent(t domain.Transaction, postedAt time.Time) TransactionPostedEvent {
	postings := make([]EventPosting, len(t.Postings))
	for i, p := range t.Postings {
		postings[i] = EventPosting{
			AccountID: p.AccountID,
			Direction: string(p.Direction),
			Amount:    NewEventMoney(p.Amount),
		}
	}
	return TransactionPostedEvent{
		TransactionID:  t.ID,
		LedgerID:       t.LedgerID,
		IdempotencyKey: t.IdempotencyKey,
		Description:    t.Description,
		Postings:       postings,
		Metadata:       t.Metadata,
		Reverses:       t.ReversesID,
		PostedAt:       postedAt,
	}
}

// MovementClosedEvent is the payload of ledger.movement.closed (ADR-019 §4).
// TransitResidual lists, per asset, the transit the movement still held at the
// close; empty when it held none (I-14).
type MovementClosedEvent struct {
	MovementID      uuid.UUID    `json:"movement_id"`
	LedgerID        uuid.UUID    `json:"ledger_id"`
	Type            string       `json:"type"`
	Reference       string       `json:"reference"`
	Outcome         string       `json:"outcome"`
	TransitResidual []EventMoney `json:"transit_residual"`
	ClosedAt        time.Time    `json:"closed_at"`
	// StaleAt is set when ledger.movement.stale went out for the movement
	// before it closed, so reconciliation can resolve that exception even
	// when the close overtakes the stale event.
	StaleAt *time.Time `json:"stale_at,omitempty"`
}

// MovementStaleEvent is the payload of ledger.movement.stale: the movement is
// still open after its ledger's stale_movement_after (ADR-019 §8).
type MovementStaleEvent struct {
	MovementID uuid.UUID `json:"movement_id"`
	LedgerID   uuid.UUID `json:"ledger_id"`
	Type       string    `json:"type"`
	Reference  string    `json:"reference"`
	Status     string    `json:"status"`
	OpenedAt   time.Time `json:"opened_at"`
	// StaleAfterSeconds is the ledger's stale_movement_after at the sweep.
	StaleAfterSeconds int64     `json:"stale_after_seconds"`
	StaleAt           time.Time `json:"stale_at"`
}

// MovementTransitClearedEvent is the payload of
// ledger.movement.transit_cleared: a write at stage correct brought the
// residual of a closed movement back to zero.
type MovementTransitClearedEvent struct {
	MovementID    uuid.UUID `json:"movement_id"`
	LedgerID      uuid.UUID `json:"ledger_id"`
	TransactionID uuid.UUID `json:"transaction_id"`
	ClearedAt     time.Time `json:"cleared_at"`
}

// ProviderBackingBrokenEvent is the payload of ledger.provider_backing.broken:
// customer funds are not backed (ADR-020 section 2). Provider is empty for a
// ledger-level shortfall. Amount is what is missing, string-encoded minor units.
type ProviderBackingBrokenEvent struct {
	LedgerID   uuid.UUID `json:"ledger_id"`
	Kind       string    `json:"kind"`
	Provider   string    `json:"provider,omitempty"`
	Asset      string    `json:"asset"`
	Amount     string    `json:"amount"`
	DetectedAt time.Time `json:"detected_at"`
}

// NewProviderBackingBrokenEvent builds the payload from a break.
func NewProviderBackingBrokenEvent(ledgerID uuid.UUID, b domain.BackingBreak, at time.Time) ProviderBackingBrokenEvent {
	return ProviderBackingBrokenEvent{LedgerID: ledgerID, Kind: b.Kind, Provider: b.Provider, Asset: b.Asset,
		Amount: strconv.FormatInt(b.Amount, 10), DetectedAt: at}
}

// ProviderBackingCheckedEvent is the payload of ledger.provider_backing.checked:
// a pass of the backing check over a ledger and the breaks it found. Sent on
// every pass, healthy or not (ADR-020 section 2, roadmap 6.24).
type ProviderBackingCheckedEvent struct {
	LedgerID  uuid.UUID                     `json:"ledger_id"`
	Breaks    []ProviderBackingCheckedBreak `json:"breaks"`
	CheckedAt time.Time                     `json:"checked_at"`
}

// ProviderBackingCheckedBreak identifies one break still present.
type ProviderBackingCheckedBreak struct {
	Kind     string `json:"kind"`
	Provider string `json:"provider,omitempty"`
	Asset    string `json:"asset"`
}

// NewProviderBackingCheckedEvent builds the payload from the pass's breaks.
func NewProviderBackingCheckedEvent(ledgerID uuid.UUID, breaks []domain.BackingBreak, at time.Time) ProviderBackingCheckedEvent {
	out := make([]ProviderBackingCheckedBreak, len(breaks))
	for i, b := range breaks {
		out[i] = ProviderBackingCheckedBreak{Kind: b.Kind, Provider: b.Provider, Asset: b.Asset}
	}
	return ProviderBackingCheckedEvent{LedgerID: ledgerID, Breaks: out, CheckedAt: at}
}

// IntercompanyCheckedEvent is the payload of ledger.intercompany.checked: a
// pass of the intercompany check over a tenant's ledger transfers and the
// breaks it found. Sent on every pass, healthy or not (roadmap 6.22).
type IntercompanyCheckedEvent struct {
	Breaks    []IntercompanyCheckedBreak `json:"breaks"`
	CheckedAt time.Time                  `json:"checked_at"`
}

// IntercompanyCheckedBreak is one transfer that does not eliminate for an
// asset. Amount is the net of its two due accounts (debits minus credits),
// string-encoded minor units, never zero.
type IntercompanyCheckedBreak struct {
	TransferID     uuid.UUID `json:"transfer_id"`
	SourceLedgerID uuid.UUID `json:"source_ledger_id"`
	TargetLedgerID uuid.UUID `json:"target_ledger_id"`
	Asset          string    `json:"asset"`
	Amount         string    `json:"amount"`
}

// NewIntercompanyCheckedEvent builds the payload from the pass's breaks.
func NewIntercompanyCheckedEvent(breaks []domain.IntercompanyBreak, at time.Time) IntercompanyCheckedEvent {
	out := make([]IntercompanyCheckedBreak, len(breaks))
	for i, b := range breaks {
		out[i] = IntercompanyCheckedBreak{TransferID: b.TransferID, SourceLedgerID: b.SourceLedgerID,
			TargetLedgerID: b.TargetLedgerID, Asset: b.Asset, Amount: strconv.FormatInt(b.Net, 10)}
	}
	return IntercompanyCheckedEvent{Breaks: out, CheckedAt: at}
}

// TransactionReversedEvent is the payload of ledger.transaction.reversed.
type TransactionReversedEvent struct {
	TransactionID         uuid.UUID         `json:"transaction_id"`
	ReversalTransactionID uuid.UUID         `json:"reversal_transaction_id"`
	LedgerID              uuid.UUID         `json:"ledger_id"`
	Reason                string            `json:"reason,omitempty"`
	Metadata              map[string]string `json:"metadata,omitempty"`
	ReversedAt            time.Time         `json:"reversed_at"`
	// Partial is set when the reversal undoes only part of the original
	// (6.12), with the amount it undid; the original stays posted until the
	// reversals in force cover all of it.
	Partial bool   `json:"partial,omitempty"`
	Asset   string `json:"asset,omitempty"`
	Amount  string `json:"amount,omitempty"`
}

// TransactionDiscardedEvent is the payload of ledger.transaction.discarded: a
// draft left the books without ever becoming a fact.
type TransactionDiscardedEvent struct {
	TransactionID  uuid.UUID `json:"transaction_id"`
	LedgerID       uuid.UUID `json:"ledger_id"`
	IdempotencyKey string    `json:"idempotency_key"`
	DiscardedAt    time.Time `json:"discarded_at"`
}

// HoldCreatedEvent is the payload of ledger.hold.created.
type HoldCreatedEvent struct {
	HoldID         uuid.UUID  `json:"hold_id"`
	LedgerID       uuid.UUID  `json:"ledger_id"`
	AccountID      uuid.UUID  `json:"account_id"`
	IdempotencyKey string     `json:"idempotency_key,omitempty"`
	Amount         EventMoney `json:"amount"`
	ExpiresAt      time.Time  `json:"expires_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

// HoldCapturedEvent is the payload of ledger.hold.captured.
type HoldCapturedEvent struct {
	HoldID         uuid.UUID   `json:"hold_id"`
	LedgerID       uuid.UUID   `json:"ledger_id"`
	AccountID      uuid.UUID   `json:"account_id"`
	CapturedAmount EventMoney  `json:"captured_amount"`
	ReleasedAmount *EventMoney `json:"released_amount,omitempty"` // remainder on partial capture
	TransactionID  *uuid.UUID  `json:"transaction_id"`            // linked posted transaction, when provided
	CapturedAt     time.Time   `json:"captured_at"`
}

// HoldReleasedEvent is the payload of ledger.hold.released.
type HoldReleasedEvent struct {
	HoldID     uuid.UUID  `json:"hold_id"`
	LedgerID   uuid.UUID  `json:"ledger_id"`
	AccountID  uuid.UUID  `json:"account_id"`
	Amount     EventMoney `json:"amount"`
	Reason     string     `json:"reason"` // always "released"; expiry emits HoldExpiredEvent
	ReleasedAt time.Time  `json:"released_at"`
}

// HoldExpiredEvent is the payload of ledger.hold.expired: the sweeper freed
// the funds of a hold that reached expires_at.
type HoldExpiredEvent struct {
	HoldID    uuid.UUID  `json:"hold_id"`
	LedgerID  uuid.UUID  `json:"ledger_id"`
	AccountID uuid.UUID  `json:"account_id"`
	Amount    EventMoney `json:"amount"`
	ExpiresAt time.Time  `json:"expires_at"`
	ExpiredAt time.Time  `json:"expired_at"`
}

// HoldExtendedEvent is the payload of ledger.hold.extended: an active hold's
// expires_at moved forward in place.
type HoldExtendedEvent struct {
	HoldID            uuid.UUID  `json:"hold_id"`
	LedgerID          uuid.UUID  `json:"ledger_id"`
	AccountID         uuid.UUID  `json:"account_id"`
	Amount            EventMoney `json:"amount"`
	PreviousExpiresAt time.Time  `json:"previous_expires_at"`
	ExpiresAt         time.Time  `json:"expires_at"`
	ExtendedAt        time.Time  `json:"extended_at"`
}

// AccountUpdatedEvent is the payload of ledger.account.updated: an account's
// status, overdraft policy or fund class changed. It carries the full new state and the
// previous one, so a consumer needs no prior event to tell what changed.
type AccountUpdatedEvent struct {
	AccountID             uuid.UUID `json:"account_id"`
	LedgerID              uuid.UUID `json:"ledger_id"`
	Status                string    `json:"status"`
	AllowNegative         bool      `json:"allow_negative"`
	PreviousStatus        string    `json:"previous_status"`
	PreviousAllowNegative bool      `json:"previous_allow_negative"`
	FundClass             string    `json:"fund_class"`
	PreviousFundClass     string    `json:"previous_fund_class"`
	Liquidity             string    `json:"liquidity"`
	PreviousLiquidity     string    `json:"previous_liquidity"`
	// FreezeMode and PreviousFreezeMode are set while the account is frozen
	// (6.17); Reason and CaseRef only on a change made by freeze/unfreeze.
	FreezeMode         string    `json:"freeze_mode,omitempty"`
	PreviousFreezeMode string    `json:"previous_freeze_mode,omitempty"`
	Reason             string    `json:"reason,omitempty"`
	CaseRef            string    `json:"case_ref,omitempty"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// NewAccountUpdatedEvent builds the payload from the account before and after
// the change.
func NewAccountUpdatedEvent(before, after domain.Account, updatedAt time.Time) AccountUpdatedEvent {
	return AccountUpdatedEvent{
		AccountID:             after.ID,
		LedgerID:              after.LedgerID,
		Status:                after.Status,
		AllowNegative:         after.AllowNegative,
		PreviousStatus:        before.Status,
		PreviousAllowNegative: before.AllowNegative,
		FundClass:             string(after.FundClass),
		PreviousFundClass:     string(before.FundClass),
		Liquidity:             string(after.Liquidity),
		PreviousLiquidity:     string(before.Liquidity),
		FreezeMode:            string(after.FreezeMode),
		PreviousFreezeMode:    string(before.FreezeMode),
		UpdatedAt:             updatedAt,
	}
}
