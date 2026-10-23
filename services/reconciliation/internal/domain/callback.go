// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

// CallbackStatus says what the inbox did with a provider callback.
type CallbackStatus string

// Callback statuses.
const (
	// CallbackProcessed: the callback became a statement row of its source.
	CallbackProcessed CallbackStatus = "processed"
	// CallbackIgnored: kept as evidence, no type the inbox acts on.
	CallbackIgnored CallbackStatus = "ignored"
)

// ValidCallbackStatus reports whether s is one of the known statuses.
func ValidCallbackStatus(s CallbackStatus) bool {
	return s == CallbackProcessed || s == CallbackIgnored
}

// CallbackTypeTransaction is the canonical event type the inbox turns into a
// statement row: data = {external_ref, amount (minor units, string), asset,
// direction?}.
const CallbackTypeTransaction = "transaction"

var eventTypePattern = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// Callback is one provider callback in the inbox. EventID is the provider's
// own id for the event; a source sees each EventID once. A redelivery with
// the same canonical payload is a duplicate (counted, not reprocessed); the
// same EventID with a different payload is a conflict.
type Callback struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	SourceID        uuid.UUID
	EventID         string
	EventType       string
	OccurredAt      time.Time
	Data            json.RawMessage
	PayloadHash     string // hex sha256 of the canonical payload
	Status          CallbackStatus
	ExternalID      *uuid.UUID // the statement row it became (processed)
	Duplicates      int
	LastDuplicateAt *time.Time
	ReceivedAt      time.Time
}

// PrepareCallback validates a callback and computes its canonical hash. The
// hash covers event_type, occurred_at and data with object keys sorted and
// numbers kept verbatim, so a provider retry that only reorders keys or
// changes whitespace is still a duplicate.
func PrepareCallback(c *Callback) error {
	switch {
	case c.EventID == "" || len(c.EventID) > 255:
		return fmt.Errorf("event_id is required and must be at most 255 characters")
	case !eventTypePattern.MatchString(c.EventType):
		return fmt.Errorf("event_type must match ^[a-z0-9._-]{1,64}$")
	case c.OccurredAt.IsZero():
		return fmt.Errorf("occurred_at is required")
	}
	if len(bytes.TrimSpace(c.Data)) == 0 {
		c.Data = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(c.Data))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("data must be a JSON object")
	}
	canon, err := json.Marshal(v) // map keys are sorted
	if err != nil {
		return fmt.Errorf("data: %w", err)
	}
	c.Data = canon
	c.OccurredAt = c.OccurredAt.UTC()
	sum := sha256.Sum256([]byte(c.EventType + "\n" + c.OccurredAt.Format(time.RFC3339Nano) + "\n" + string(canon)))
	c.PayloadHash = hex.EncodeToString(sum[:])
	return nil
}

// CallbackRow reads the data of a transaction callback as a statement row,
// with the same rules as a CSV row.
func CallbackRow(c Callback) (StatementRow, error) {
	var d struct {
		ExternalRef string `json:"external_ref"`
		Amount      string `json:"amount"`
		Asset       string `json:"asset"`
		Direction   string `json:"direction"`
	}
	if err := json.Unmarshal(c.Data, &d); err != nil {
		return StatementRow{}, fmt.Errorf("data: external_ref, amount, asset and direction must be strings")
	}
	if d.ExternalRef == "" || len(d.ExternalRef) > 255 {
		return StatementRow{}, fmt.Errorf("data.external_ref is required and must be at most 255 characters")
	}
	if err := money.ValidateAssetCode(d.Asset); err != nil {
		return StatementRow{}, fmt.Errorf("data.asset: %w", err)
	}
	units, err := strconv.ParseInt(d.Amount, 10, 64)
	if err != nil {
		return StatementRow{}, fmt.Errorf("data.amount must be an integer in minor units, string-encoded")
	}
	dir := strings.ToUpper(d.Direction)
	if dir != "" && dir != DirectionDebit && dir != DirectionCredit {
		return StatementRow{}, fmt.Errorf("data.direction must be DEBIT or CREDIT")
	}
	raw := map[string]string{
		"external_ref": d.ExternalRef, "amount": d.Amount, "asset": d.Asset,
		"occurred_at": c.OccurredAt.Format(time.RFC3339Nano), "callback_event_id": c.EventID,
	}
	if dir != "" {
		raw["direction"] = dir
	}
	return StatementRow{
		ExternalRef: d.ExternalRef, AmountUnits: units, Asset: d.Asset, Direction: dir,
		OccurredAt: c.OccurredAt, Raw: raw,
	}, nil
}
