// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package natsconsumer

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"

	"github.com/ASanchezT85/ledgercore/libs/go/events"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
)

// MovementsDurableName identifies the durable consumer of ledger.movement.*.
const MovementsDurableName = "recon-movements"

// movementsSubject covers every staged-movement event; the ones this consumer
// does not handle are acknowledged and skipped.
const movementsSubject = "ledger.movement.>"

// MovementsRecorder is the port that turns movement events into exceptions.
type MovementsRecorder interface {
	RecordMovementClosed(ctx context.Context, tenantID uuid.UUID, m app.MovementClosed) (bool, error)
	RecordMovementTransitCleared(ctx context.Context, tenantID uuid.UUID, c app.MovementTransitCleared) (bool, error)
	RecordMovementStale(ctx context.Context, tenantID uuid.UUID, m app.MovementStale) (bool, error)
}

// Payload of ledger.movement.closed
// (contracts/events/ledger.movement.closed.schema.json).
type movementClosedPayload struct {
	MovementID      uuid.UUID         `json:"movement_id"`
	LedgerID        uuid.UUID         `json:"ledger_id"`
	Type            string            `json:"type"`
	Reference       string            `json:"reference"`
	Outcome         string            `json:"outcome"`
	TransitResidual []app.MoneyAmount `json:"transit_residual"`
	ClosedAt        time.Time         `json:"closed_at"`
	StaleAt         *time.Time        `json:"stale_at"`
}

// Payload of ledger.movement.stale
// (contracts/events/ledger.movement.stale.schema.json).
type movementStalePayload struct {
	MovementID        uuid.UUID `json:"movement_id"`
	LedgerID          uuid.UUID `json:"ledger_id"`
	Type              string    `json:"type"`
	Reference         string    `json:"reference"`
	Status            string    `json:"status"`
	OpenedAt          time.Time `json:"opened_at"`
	StaleAfterSeconds int64     `json:"stale_after_seconds"`
	StaleAt           time.Time `json:"stale_at"`
}

// Payload of ledger.movement.transit_cleared
// (contracts/events/ledger.movement.transit_cleared.schema.json).
type movementTransitClearedPayload struct {
	MovementID    uuid.UUID `json:"movement_id"`
	LedgerID      uuid.UUID `json:"ledger_id"`
	TransactionID uuid.UUID `json:"transaction_id"`
	ClearedAt     time.Time `json:"cleared_at"`
}

// StartMovements subscribes durably to the staged-movement events. Like the
// backing consumer: a malformed event is terminated, a persistence failure is
// NAKed and redelivered.
func StartMovements(ctx context.Context, nc *nats.Conn, rec MovementsRecorder, log *slog.Logger) (*nats.Subscription, error) {
	js, err := nc.JetStream()
	if err != nil {
		return nil, fmt.Errorf("natsconsumer: jetstream context: %w", err)
	}
	sub, err := js.Subscribe(movementsSubject, func(msg *nats.Msg) {
		handleMovement(ctx, msg, rec, log)
	},
		nats.Durable(MovementsDurableName),
		nats.ManualAck(),
		nats.AckExplicit(),
		nats.DeliverAll(),
		nats.BindStream(events.StreamName),
	)
	if err != nil {
		return nil, fmt.Errorf("natsconsumer: subscribe %s: %w", movementsSubject, err)
	}
	log.Info("movements consumer started", "topic", movementsSubject, "durable", MovementsDurableName)
	return sub, nil
}

func handleMovement(ctx context.Context, msg *nats.Msg, rec MovementsRecorder, log *slog.Logger) {
	var env events.Envelope
	if err := json.Unmarshal(msg.Data, &env); err != nil || env.TenantID == uuid.Nil {
		log.Error("movements consumer: malformed envelope, terminating message", "error", err)
		_ = msg.Term()
		return
	}
	var err error
	switch env.Type {
	case events.TopicMovementClosed:
		var p movementClosedPayload
		if !decodePayload(msg, env, &p, log) {
			return
		}
		_, err = rec.RecordMovementClosed(ctx, env.TenantID, app.MovementClosed{
			MovementID: p.MovementID, LedgerID: p.LedgerID, Type: p.Type, Reference: p.Reference,
			Outcome: p.Outcome, TransitResidual: p.TransitResidual, ClosedAt: p.ClosedAt, StaleAt: p.StaleAt,
		})
	case events.TopicMovementStale:
		var p movementStalePayload
		if !decodePayload(msg, env, &p, log) {
			return
		}
		_, err = rec.RecordMovementStale(ctx, env.TenantID, app.MovementStale{
			MovementID: p.MovementID, LedgerID: p.LedgerID, Type: p.Type, Reference: p.Reference, Status: p.Status,
			OpenedAt: p.OpenedAt, StaleAfterSeconds: p.StaleAfterSeconds, StaleAt: p.StaleAt,
		})
	case events.TopicMovementTransitCleared:
		var p movementTransitClearedPayload
		if !decodePayload(msg, env, &p, log) {
			return
		}
		_, err = rec.RecordMovementTransitCleared(ctx, env.TenantID, app.MovementTransitCleared{
			MovementID: p.MovementID, LedgerID: p.LedgerID, TransactionID: p.TransactionID, ClearedAt: p.ClearedAt,
		})
	}
	if err != nil {
		log.Error("movements consumer: persist failed, NAKing for redelivery", "event_id", env.ID, "error", err)
		_ = msg.Nak()
		return
	}
	_ = msg.Ack()
}

// decodePayload unmarshals the envelope's data, terminating the message when it
// is malformed.
func decodePayload(msg *nats.Msg, env events.Envelope, p any, log *slog.Logger) bool {
	if err := json.Unmarshal(env.Data, p); err != nil {
		log.Error("movements consumer: malformed payload, terminating", "event_id", env.ID, "error", err)
		_ = msg.Term()
		return false
	}
	return true
}
