// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/adapters/httpapi"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/adapters/purge"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/keycrypt"
)

// TestPublicSignedCallbacks covers ADR-017 end to end over the real handler:
// a signed public callback lands in the inbox, a redelivery is a duplicate, a
// bad signature is 401, a rotation keeps the old secret valid within the
// grace window (and not after it), the secret is stored only encrypted and
// audited without its value, and tenant A's secret cannot authenticate a URL
// naming tenant B.
func TestPublicSignedCallbacks(t *testing.T) {
	pool := auditPool(t)
	cipher, err := keycrypt.New(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(pool).WithCipher(cipher)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler := httpapi.NewHandler(svc, pool, "", true)
	ctx := context.Background()
	tenantA, tenantB := uuid.New(), uuid.New()

	srcA, err := svc.CreateSource(ctx, tenantA, "public-"+uuid.NewString(), domain.SourcePSP)
	if err != nil {
		t.Fatalf("source: %v", err)
	}
	secret1, created, prevExp, err := svc.RotateCallbackSecret(ctx, tenantA, srcA.ID)
	if err != nil || !created || prevExp != nil || !strings.HasPrefix(secret1, domain.CallbackSecretPrefix) {
		t.Fatalf("first secret = %q, created %v, prev %v, %v", secret1, created, prevExp, err)
	}

	body := `{"event_id":"evt_pub_1","event_type":"transaction","occurred_at":"2026-10-19T12:00:00Z",` +
		`"data":{"external_ref":"po-77","amount":"1050","asset":"USD"}}`
	post := func(tenantID, sourceID uuid.UUID, secret, body string) (int, string) {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		req := httptest.NewRequest(http.MethodPost,
			"/v1/reconciliation/public/"+tenantID.String()+"/sources/"+sourceID.String()+"/callbacks", strings.NewReader(body))
		req.Header.Set("LedgerCore-Timestamp", ts)
		req.Header.Set("LedgerCore-Signature", "v1="+domain.SignCallback(secret, ts, []byte(body)))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var e struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		return rec.Code, e.Error.Code + "|" + e.Error.Message
	}

	if code, msg := post(tenantA, srcA.ID, secret1, body); code != http.StatusCreated {
		t.Fatalf("signed callback = %d %s; want 201", code, msg)
	}
	if code, _ := post(tenantA, srcA.ID, secret1, body); code != http.StatusOK {
		t.Fatalf("redelivery = %d; want 200 (duplicate)", code)
	}
	code, rejected := post(tenantA, srcA.ID, "lccb_wrong", body)
	if code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d; want 401", code)
	}
	items, err := svc.ListCallbacks(ctx, tenantA, srcA.ID, "processed", 10, httpx.Cursor{})
	if err != nil || len(items) != 1 || items[0].Duplicates != 1 || items[0].ExternalID == nil {
		t.Fatalf("inbox = %+v, %v; want evt_pub_1 once, processed, 1 duplicate", items, err)
	}

	// Rotation: both secrets verify during the grace window.
	secret2, created, prevExp, err := svc.RotateCallbackSecret(ctx, tenantA, srcA.ID)
	if err != nil || created || prevExp == nil || secret2 == secret1 {
		t.Fatalf("rotation = created %v, prev %v, %v", created, prevExp, err)
	}
	other := strings.Replace(body, "evt_pub_1", "evt_pub_2", 1)
	if code, msg := post(tenantA, srcA.ID, secret1, other); code != http.StatusCreated {
		t.Fatalf("previous secret within grace = %d %s; want 201", code, msg)
	}
	if code, _ := post(tenantA, srcA.ID, secret2, strings.Replace(body, "evt_pub_1", "evt_pub_3", 1)); code != http.StatusCreated {
		t.Fatalf("new secret = %d; want 201", code)
	}
	if err := pgxutil.WithTenantTx(ctx, pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE callback_secrets SET previous_expires_at = now() - interval '1 second' WHERE source_id = $1`, srcA.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code, msg := post(tenantA, srcA.ID, secret1, strings.Replace(body, "evt_pub_1", "evt_pub_4", 1)); code != http.StatusUnauthorized || msg != rejected {
		t.Fatalf("previous secret after grace = %d %q; want the same 401 (%q)", code, msg, rejected)
	}

	// Stored only as enc:v1: blobs; the audit trail never carries the value.
	if err := pgxutil.WithTenantTx(ctx, pool, tenantA, func(tx pgx.Tx) error {
		var cur, prev string
		if err := tx.QueryRow(ctx, `SELECT secret, previous_secret FROM callback_secrets WHERE source_id = $1`, srcA.ID).Scan(&cur, &prev); err != nil {
			return err
		}
		if !strings.HasPrefix(cur, "enc:v1:") || !strings.HasPrefix(prev, "enc:v1:") || strings.Contains(cur+prev, "lccb_") {
			t.Errorf("stored secrets are not sealed: %q / %q", cur, prev)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pgxutil.WithTenantTx(ctx, pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE callback_secrets SET secret = 'lccb_plain' WHERE source_id = $1`, srcA.ID)
		return err
	}); err == nil {
		t.Fatal("a plaintext secret was accepted by the table")
	}
	var actions []string
	for _, e := range auditTrail(t, pool, tenantA) {
		raw, _ := json.Marshal(e)
		if strings.Contains(string(raw), secret1) || strings.Contains(string(raw), secret2) {
			t.Fatalf("audit entry leaks the secret: %s", raw)
		}
		if strings.HasPrefix(e.Action, "callback_secret.") {
			actions = append(actions, e.Action)
		}
	}
	if strings.Join(actions, ",") != "callback_secret.create,callback_secret.rotate" &&
		strings.Join(actions, ",") != "callback_secret.rotate,callback_secret.create" {
		t.Fatalf("audit actions = %v; want create and rotate", actions)
	}

	// RLS: tenant A's source and secret are invisible under tenant B's URL,
	// and the answer is the same 401 as an unknown source.
	if code, msg := post(tenantB, srcA.ID, secret2, strings.Replace(body, "evt_pub_1", "evt_pub_5", 1)); code != http.StatusUnauthorized || msg != rejected {
		t.Fatalf("tenant B URL with tenant A's secret = %d %q; want the same 401", code, msg)
	}
	if code, msg := post(tenantA, uuid.New(), secret2, body); code != http.StatusUnauthorized || msg != rejected {
		t.Fatalf("unknown source = %d %q; want the same 401", code, msg)
	}
	if _, _, _, err := svc.RotateCallbackSecret(ctx, tenantB, srcA.ID); err == nil {
		t.Fatal("tenant B rotated tenant A's secret")
	}

	if _, err := purge.Tenant(ctx, pool, tenantA); err != nil {
		t.Fatalf("purge with callback secrets: %v", err)
	}
}
