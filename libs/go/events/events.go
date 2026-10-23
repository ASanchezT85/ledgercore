// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package events defines the event envelope, the canonical topic names and
// the publisher abstraction used by every LedgerCore service.
//
// Services never publish directly from request handlers: they insert the
// serialized envelope into their outbox table inside the business
// transaction, and a poller goroutine drains the outbox through a Publisher.
package events

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Canonical topic names. Topics are also NATS subjects.
const (
	TopicTransactionPosted    = "ledger.transaction.posted"
	TopicTransactionReversed  = "ledger.transaction.reversed"
	TopicTransactionDiscarded = "ledger.transaction.discarded"
	TopicHoldCreated          = "ledger.hold.created"
	TopicHoldCaptured         = "ledger.hold.captured"
	TopicHoldReleased         = "ledger.hold.released"
	TopicHoldExpired          = "ledger.hold.expired"
	TopicHoldExtended         = "ledger.hold.extended"
	TopicAccountUpdated       = "ledger.account.updated"
	// TopicProviderBackingBroken: a provider does not back the customer funds
	// (ADR-020 section 2). Re-sent on every check while the break lasts;
	// reconciliation opens one exception per break.
	TopicProviderBackingBroken = "ledger.provider_backing.broken"
	// TopicProviderBackingChecked: one pass of the backing check over a ledger,
	// with the breaks it found (none when healthy). Sent on every pass so
	// reconciliation can close the exceptions of breaks that are gone.
	TopicProviderBackingChecked = "ledger.provider_backing.checked"
	// TopicIntercompanyChecked: one pass of the intercompany check over a
	// tenant's ledger transfers, with the ones whose due accounts do not
	// eliminate (none when healthy). Sent on every pass so reconciliation can
	// open the exceptions of new breaks and close those that are gone (6.22).
	TopicIntercompanyChecked = "ledger.intercompany.checked"
	// TopicMovementClosed: a staged movement became terminal (ADR-019 §4),
	// carrying the transit it still held, if any.
	TopicMovementClosed = "ledger.movement.closed"
	// TopicMovementTransitCleared: writes at stage correct brought a closed
	// movement's transit residual back to zero.
	TopicMovementTransitCleared = "ledger.movement.transit_cleared"
	// TopicMovementStale: a movement stayed open past its ledger's
	// stale_movement_after (ADR-019 §8). Sent once per movement.
	TopicMovementStale = "ledger.movement.stale"
	TopicDiscrepancyDetected    = "recon.discrepancy.detected"
	// TopicTenantExpired announces that a sandbox tenant passed its TTL.
	// Every service owning tenant data consumes it and purges its schema.
	TopicTenantExpired = "identity.tenant.expired"
)

// EnvelopeVersion is the current envelope schema version.
const EnvelopeVersion = 1

// Envelope wraps every event published by the platform. Data carries the
// topic-specific payload, described by the JSON Schemas in contracts/events.
type Envelope struct {
	ID         uuid.UUID       `json:"id"`
	Type       string          `json:"type"`
	TenantID   uuid.UUID       `json:"tenant_id"`
	OccurredAt time.Time       `json:"occurred_at"`
	Version    int             `json:"version"`
	Data       json.RawMessage `json:"data"`
}

// NewEnvelope builds an envelope for the given topic, marshaling data as the
// payload. The event id is a new UUIDv7 so ids sort by creation time.
func NewEnvelope(topic string, tenantID uuid.UUID, data any) (Envelope, error) {
	payload, err := json.Marshal(data)
	if err != nil {
		return Envelope{}, fmt.Errorf("events: marshal payload for %s: %w", topic, err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Envelope{}, fmt.Errorf("events: generate event id: %w", err)
	}
	return Envelope{
		ID:         id,
		Type:       topic,
		TenantID:   tenantID,
		OccurredAt: time.Now().UTC(),
		Version:    EnvelopeVersion,
		Data:       payload,
	}, nil
}

// Publisher publishes envelopes to their topic. Implementations must be safe
// for concurrent use.
type Publisher interface {
	Publish(env Envelope) error
}
