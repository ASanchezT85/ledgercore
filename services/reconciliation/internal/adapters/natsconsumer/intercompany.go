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

// IntercompanyDurableName identifies the durable consumer of
// ledger.intercompany.checked.
const IntercompanyDurableName = "recon-intercompany"

// IntercompanyRecorder is the port that opens the exceptions of new breaks and
// closes those of breaks that are gone.
type IntercompanyRecorder interface {
	RecordIntercompanyChecked(ctx context.Context, tenantID uuid.UUID, c app.IntercompanyChecked) (opened, closed int, err error)
}

// Payload of ledger.intercompany.checked
// (contracts/events/ledger.intercompany.checked.schema.json).
type intercompanyCheckedPayload struct {
	Breaks []struct {
		TransferID     uuid.UUID `json:"transfer_id"`
		SourceLedgerID uuid.UUID `json:"source_ledger_id"`
		TargetLedgerID uuid.UUID `json:"target_ledger_id"`
		Asset          string    `json:"asset"`
		Amount         string    `json:"amount"`
	} `json:"breaks"`
	CheckedAt time.Time `json:"checked_at"`
}

// StartIntercompany subscribes durably to ledger.intercompany.checked, with
// the same ack rules as StartBacking.
func StartIntercompany(ctx context.Context, nc *nats.Conn, rec IntercompanyRecorder, log *slog.Logger) (*nats.Subscription, error) {
	js, err := nc.JetStream()
	if err != nil {
		return nil, fmt.Errorf("natsconsumer: jetstream context: %w", err)
	}
	sub, err := js.Subscribe(events.TopicIntercompanyChecked, func(msg *nats.Msg) {
		handleIntercompany(ctx, msg, rec, log)
	},
		nats.Durable(IntercompanyDurableName),
		nats.ManualAck(),
		nats.AckExplicit(),
		nats.DeliverAll(),
		nats.BindStream(events.StreamName),
	)
	if err != nil {
		return nil, fmt.Errorf("natsconsumer: subscribe %s: %w", events.TopicIntercompanyChecked, err)
	}
	log.Info("intercompany consumer started", "topic", events.TopicIntercompanyChecked, "durable", IntercompanyDurableName)
	return sub, nil
}

func handleIntercompany(ctx context.Context, msg *nats.Msg, rec IntercompanyRecorder, log *slog.Logger) {
	var env events.Envelope
	if err := json.Unmarshal(msg.Data, &env); err != nil || env.TenantID == uuid.Nil || env.Type != events.TopicIntercompanyChecked {
		log.Error("intercompany consumer: malformed envelope, terminating message", "error", err)
		_ = msg.Term()
		return
	}
	var p intercompanyCheckedPayload
	if err := json.Unmarshal(env.Data, &p); err != nil {
		log.Error("intercompany consumer: malformed payload, terminating", "event_id", env.ID, "error", err)
		_ = msg.Term()
		return
	}
	c := app.IntercompanyChecked{CheckedAt: p.CheckedAt}
	for _, b := range p.Breaks {
		c.Breaks = append(c.Breaks, app.IntercompanyBreak{TransferID: b.TransferID, SourceLedgerID: b.SourceLedgerID,
			TargetLedgerID: b.TargetLedgerID, Asset: b.Asset, Amount: b.Amount})
	}
	if _, _, err := rec.RecordIntercompanyChecked(ctx, env.TenantID, c); err != nil {
		log.Error("intercompany consumer: persist failed, NAKing for redelivery", "event_id", env.ID, "error", err)
		_ = msg.Nak()
		return
	}
	_ = msg.Ack()
}
