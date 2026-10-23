// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

var _ app.SecurityRepository = (*Store)(nil)

// insertAlert appends one alert; tenant uuid.Nil stores NULL (operator only).
func insertAlert(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, kind, severity string, credential uuid.UUID, ip string, details map[string]any) error {
	raw, err := json.Marshal(details)
	if err != nil {
		return err
	}
	var tid, cid *uuid.UUID
	if tenant != uuid.Nil {
		tid = &tenant
	}
	if credential != uuid.Nil {
		cid = &credential
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO security_alerts (tenant_id, kind, severity, credential_id, client_ip, details)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6)`, tid, kind, severity, cid, ip, raw); err != nil {
		return err
	}
	slog.Warn("security alert", "kind", kind, "severity", severity, "tenant_id", tenant, "credential_id", credential, "ip", ip)
	return nil
}

// bumpRejections counts one rejection for (scope, key) in the current window
// and, when the count reaches the threshold, raises the burst alert once.
func bumpRejections(ctx context.Context, tx pgx.Tx, scope, key string, tenant, credential uuid.UUID, ip string) error {
	var hits int
	if err := tx.QueryRow(ctx, `
		INSERT INTO auth_rejection_counters (window_start, scope, key, hits)
		VALUES (date_bin($3::interval, now(), TIMESTAMPTZ 'epoch'), $1, $2, 1)
		ON CONFLICT (window_start, scope, key) DO UPDATE SET hits = auth_rejection_counters.hits + 1
		RETURNING hits`, scope, key, fmt.Sprintf("%d seconds", int(domain.BurstWindow.Seconds()))).Scan(&hits); err != nil {
		return err
	}
	if hits != domain.BurstThreshold {
		return nil
	}
	return insertAlert(ctx, tx, tenant, domain.AlertRejectionBurst, domain.SeverityHigh, credential, ip, map[string]any{
		"scope": scope, "key": key, "rejections": hits, "window_minutes": int(domain.BurstWindow.Minutes()),
	})
}

func keyDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

// RecordRejection audits a refused signature and counts it toward a burst.
// A refusal that names a credential is the tenant's; one that does not is
// recorded under the nil tenant, as failed logins of unknown accounts are.
func (s *Store) RecordRejection(ctx context.Context, r app.Rejection) error {
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		tenant, credential := uuid.Nil, uuid.Nil
		actor, resource := "anonymous", keyDigest(r.KeyID) // never the raw claimed key of an unknown id
		after := map[string]any{"code": r.Code, "ip": r.ClientIP}
		if r.Credential != nil {
			tenant, credential = r.Credential.TenantID, r.Credential.ID
			actor, resource = "api_credential:"+credential.String(), credential.String()
			after["api_key"] = r.Credential.APIKey
		}
		if err := audit.Record(audit.WithActor(ctx, actor), tx, audit.Event{
			TenantID: tenant, Action: "signature.rejected", ResourceType: "api_credential", ResourceID: resource, After: after,
		}); err != nil {
			return err
		}
		if r.ClientIP != "" {
			if err := bumpRejections(ctx, tx, "ip", r.ClientIP, tenant, credential, r.ClientIP); err != nil {
				return err
			}
		}
		if credential != uuid.Nil {
			return bumpRejections(ctx, tx, "credential", credential.String(), tenant, credential, r.ClientIP)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("postgres: record rejection: %w", err)
	}
	return nil
}

// NoteCredentialIP records an address a credential was used from and raises
// the first-use / new-address alert when it was not known.
// ponytail: unbounded distinct addresses per credential; cap and age them if a
// credential on a rotating egress pool ever floods the table or the alerts.
func (s *Store) NoteCredentialIP(ctx context.Context, c domain.APICredential, ip string) error {
	if ip == "" {
		return nil
	}
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO credential_ips (credential_id, tenant_id, ip) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, c.ID, c.TenantID, ip)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		var known int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM credential_ips WHERE credential_id = $1`, c.ID).Scan(&known); err != nil {
			return err
		}
		kind, severity, action := domain.AlertCredentialNewIP, domain.SeverityWarning, "api_credential.new_ip"
		if known == 1 {
			kind, severity, action = domain.AlertCredentialFirstUse, domain.SeverityInfo, "api_credential.first_use"
		}
		if err := audit.Record(audit.WithActor(ctx, "api_credential:"+c.ID.String()), tx, audit.Event{
			TenantID: c.TenantID, Action: action, ResourceType: "api_credential", ResourceID: c.ID.String(),
			After: map[string]any{"ip": ip, "api_key": c.APIKey},
		}); err != nil {
			return err
		}
		return insertAlert(ctx, tx, c.TenantID, kind, severity, c.ID, ip, map[string]any{
			"api_key": c.APIKey, "name": c.Name, "known_addresses": known,
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: note credential ip: %w", err)
	}
	return nil
}

// ListSecurityAlerts reads under the tenant's RLS.
func (s *Store) ListSecurityAlerts(ctx context.Context, tenantID uuid.UUID, limit int) ([]domain.SecurityAlert, error) {
	var out []domain.SecurityAlert
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, occurred_at, tenant_id, kind, severity, credential_id, COALESCE(client_ip, ''), details
			FROM security_alerts ORDER BY occurred_at DESC, id DESC LIMIT $1`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a domain.SecurityAlert
			var raw []byte
			if err := rows.Scan(&a.ID, &a.OccurredAt, &a.TenantID, &a.Kind, &a.Severity, &a.CredentialID, &a.ClientIP, &raw); err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &a.Details); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list security alerts: %w", err)
	}
	return out, nil
}

// PurgeRejectionCounters deletes the counters of windows that ended before.
func (s *Store) PurgeRejectionCounters(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM auth_rejection_counters WHERE window_start < $1`, before)
		n = tag.RowsAffected()
		return err
	})
	return n, err
}
