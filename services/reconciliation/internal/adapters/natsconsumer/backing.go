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

// BackingDurableName identifies the durable consumer of
// ledger.provider_backing.broken.
const BackingDurableName = "recon-backing"

// BackingRecorder is the port that turns a reported break into an exception.
type BackingRecorder interface {
	RecordProviderBackingBreak(ctx context.Context, tenantID uuid.UUID, b app.ProviderBackingBreak) (bool, error)
}

// Payload of ledger.provider_backing.broken
// (contracts/events/ledger.provider_backing.broken.schema.json).
type providerBackingBrokenPayload struct {
	LedgerID   uuid.UUID `json:"ledger_id"`
	Kind       string    `json:"kind"`
	Provider   string    `json:"provider"`
	Asset      string    `json:"asset"`
	Amount     string    `json:"amount"`
	DetectedAt time.Time `json:"detected_at"`
}

// BackingCheckedDurableName identifies the durable consumer of
// ledger.provider_backing.checked.
const BackingCheckedDurableName = "recon-backing-checked"

// BackingCheckedRecorder is the port that closes the exceptions of breaks the
// ledger no longer finds.
type BackingCheckedRecorder interface {
	RecordProviderBackingChecked(ctx context.Context, tenantID uuid.UUID, c app.ProviderBackingChecked) (int, error)
}

// Payload of ledger.provider_backing.checked
// (contracts/events/ledger.provider_backing.checked.schema.json).
type providerBackingCheckedPayload struct {
	LedgerID uuid.UUID `json:"ledger_id"`
	Breaks   []struct {
		Kind     string `json:"kind"`
		Provider string `json:"provider"`
		Asset    string `json:"asset"`
	} `json:"breaks"`
	CheckedAt time.Time `json:"checked_at"`
}

// StartBackingChecked subscribes durably to ledger.provider_backing.checked,
// with the same ack rules as StartBacking.
func StartBackingChecked(ctx context.Context, nc *nats.Conn, rec BackingCheckedRecorder, log *slog.Logger) (*nats.Subscription, error) {
	js, err := nc.JetStream()
	if err != nil {
		return nil, fmt.Errorf("natsconsumer: jetstream context: %w", err)
	}
	sub, err := js.Subscribe(events.TopicProviderBackingChecked, func(msg *nats.Msg) {
		handleBackingChecked(ctx, msg, rec, log)
	},
		nats.Durable(BackingCheckedDurableName),
		nats.ManualAck(),
		nats.AckExplicit(),
		nats.DeliverAll(),
		nats.BindStream(events.StreamName),
	)
	if err != nil {
		return nil, fmt.Errorf("natsconsumer: subscribe %s: %w", events.TopicProviderBackingChecked, err)
	}
	log.Info("backing checked consumer started", "topic", events.TopicProviderBackingChecked, "durable", BackingCheckedDurableName)
	return sub, nil
}

func handleBackingChecked(ctx context.Context, msg *nats.Msg, rec BackingCheckedRecorder, log *slog.Logger) {
	var env events.Envelope
	if err := json.Unmarshal(msg.Data, &env); err != nil || env.TenantID == uuid.Nil || env.Type != events.TopicProviderBackingChecked {
		log.Error("backing checked consumer: malformed envelope, terminating message", "error", err)
		_ = msg.Term()
		return
	}
	var p providerBackingCheckedPayload
	if err := json.Unmarshal(env.Data, &p); err != nil {
		log.Error("backing checked consumer: malformed payload, terminating", "event_id", env.ID, "error", err)
		_ = msg.Term()
		return
	}
	c := app.ProviderBackingChecked{LedgerID: p.LedgerID, CheckedAt: p.CheckedAt}
	for _, b := range p.Breaks {
		c.Breaks = append(c.Breaks, app.ProviderBackingBreak{LedgerID: p.LedgerID, Kind: b.Kind, Provider: b.Provider, Asset: b.Asset})
	}
	if _, err := rec.RecordProviderBackingChecked(ctx, env.TenantID, c); err != nil {
		log.Error("backing checked consumer: persist failed, NAKing for redelivery", "event_id", env.ID, "error", err)
		_ = msg.Nak()
		return
	}
	_ = msg.Ack()
}

// StartBacking subscribes durably to ledger.provider_backing.broken. Like the
// mirror consumer: a malformed event is terminated, a persistence failure is
// NAKed and redelivered.
func StartBacking(ctx context.Context, nc *nats.Conn, rec BackingRecorder, log *slog.Logger) (*nats.Subscription, error) {
	js, err := nc.JetStream()
	if err != nil {
		return nil, fmt.Errorf("natsconsumer: jetstream context: %w", err)
	}
	sub, err := js.Subscribe(events.TopicProviderBackingBroken, func(msg *nats.Msg) {
		handleBacking(ctx, msg, rec, log)
	},
		nats.Durable(BackingDurableName),
		nats.ManualAck(),
		nats.AckExplicit(),
		nats.DeliverAll(),
		nats.BindStream(events.StreamName),
	)
	if err != nil {
		return nil, fmt.Errorf("natsconsumer: subscribe %s: %w", events.TopicProviderBackingBroken, err)
	}
	log.Info("backing consumer started", "topic", events.TopicProviderBackingBroken, "durable", BackingDurableName)
	return sub, nil
}

func handleBacking(ctx context.Context, msg *nats.Msg, rec BackingRecorder, log *slog.Logger) {
	var env events.Envelope
	if err := json.Unmarshal(msg.Data, &env); err != nil || env.TenantID == uuid.Nil || env.Type != events.TopicProviderBackingBroken {
		log.Error("backing consumer: malformed envelope, terminating message", "error", err)
		_ = msg.Term()
		return
	}
	var p providerBackingBrokenPayload
	if err := json.Unmarshal(env.Data, &p); err != nil {
		log.Error("backing consumer: malformed payload, terminating", "event_id", env.ID, "error", err)
		_ = msg.Term()
		return
	}
	_, err := rec.RecordProviderBackingBreak(ctx, env.TenantID, app.ProviderBackingBreak{
		LedgerID: p.LedgerID, Kind: p.Kind, Provider: p.Provider, Asset: p.Asset, Amount: p.Amount, DetectedAt: p.DetectedAt,
	})
	if err != nil {
		log.Error("backing consumer: persist failed, NAKing for redelivery", "event_id", env.ID, "error", err)
		_ = msg.Nak()
		return
	}
	_ = msg.Ack()
}
