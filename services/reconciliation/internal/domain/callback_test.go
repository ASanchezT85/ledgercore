// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"encoding/json"
	"testing"
	"time"
)

func TestPrepareCallbackCanonicalHash(t *testing.T) {
	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.FixedZone("x", -4*3600))
	a := Callback{EventID: "evt_1", EventType: "transaction", OccurredAt: at,
		Data: json.RawMessage(`{"external_ref":"po-1","amount":"1050","asset":"USD","meta":{"b":1,"a":12345678901234567890}}`)}
	b := Callback{EventID: "evt_1", EventType: "transaction", OccurredAt: at.UTC(),
		Data: json.RawMessage("{ \"meta\": {\"a\": 12345678901234567890, \"b\": 1},\n \"asset\":\"USD\", \"amount\":\"1050\", \"external_ref\":\"po-1\" }")}
	if err := PrepareCallback(&a); err != nil {
		t.Fatal(err)
	}
	if err := PrepareCallback(&b); err != nil {
		t.Fatal(err)
	}
	if a.PayloadHash != b.PayloadHash {
		t.Fatalf("key order, whitespace and time zone changed the hash:\n%s\n%s", a.Data, b.Data)
	}
	c := b
	c.Data = json.RawMessage(`{"external_ref":"po-1","amount":"1051","asset":"USD","meta":{"a":12345678901234567890,"b":1}}`)
	if err := PrepareCallback(&c); err != nil || c.PayloadHash == a.PayloadHash {
		t.Fatalf("a different amount must change the hash (err %v)", err)
	}

	for name, bad := range map[string]Callback{
		"no event id":     {EventType: "transaction", OccurredAt: at},
		"bad event type":  {EventID: "e", EventType: "Payout Status", OccurredAt: at},
		"no occurred_at":  {EventID: "e", EventType: "transaction"},
		"data not object": {EventID: "e", EventType: "transaction", OccurredAt: at, Data: json.RawMessage(`[1]`)},
	} {
		if PrepareCallback(&bad) == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestCallbackRow(t *testing.T) {
	c := Callback{EventID: "evt_2", EventType: CallbackTypeTransaction, OccurredAt: time.Now().UTC(),
		Data: json.RawMessage(`{"external_ref":"po-2","amount":"-300","asset":"USD","direction":"credit"}`)}
	row, err := CallbackRow(c)
	if err != nil || row.AmountUnits != -300 || row.Direction != DirectionCredit || row.Raw["callback_event_id"] != "evt_2" {
		t.Fatalf("row = %+v, %v", row, err)
	}
	for _, data := range []string{
		`{"amount":"1","asset":"USD"}`,                       // no ref
		`{"external_ref":"x","amount":"10.50","asset":"USD"}`, // not minor units
		`{"external_ref":"x","amount":"1","asset":"usd$"}`,    // bad asset
		`{"external_ref":"x","amount":1,"asset":"USD"}`,       // amount not a string
		`{"external_ref":"x","amount":"1","asset":"USD","direction":"up"}`,
	} {
		c.Data = json.RawMessage(data)
		if _, err := CallbackRow(c); err == nil {
			t.Errorf("CallbackRow(%s): want an error", data)
		}
	}
}
