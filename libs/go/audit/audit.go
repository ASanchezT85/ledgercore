// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package audit records privileged actions in the append-only audit_log table
// every service keeps in its own schema (who, what, when), and reads them back
// for the operator `audit-log` subcommand.
//
// Record must be called with the transaction that performs the action, so the
// audit row and the change commit or roll back together. The table itself is
// immutable at the database level (a trigger rejects UPDATE, DELETE and
// TRUNCATE; see each service's audit_log migration).
//
// Before and After carry the minimum state needed to understand the change.
// They must never contain secrets (API key material, webhook secrets) or PII.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
)

// Actors that are not an API key. An API-key caller is recorded as the JWT
// subject ("api_key:<id>"), so the column reads the same everywhere.
const (
	ActorAdmin    = "admin"    // identity admin API (X-Admin-Token)
	ActorOperator = "operator" // an operator subcommand run inside the container
	ActorSystem   = "system"   // background work: sweepers, purge consumers
)

type actorKey struct{}

// WithActor pins the actor recorded for actions taken under ctx.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// ActorFromContext returns the pinned actor, else the authenticated JWT
// subject, else ActorSystem.
func ActorFromContext(ctx context.Context) string {
	if a, ok := ctx.Value(actorKey{}).(string); ok && a != "" {
		return a
	}
	if c, ok := ident.ClaimsFromContext(ctx); ok && c.Subject != "" {
		return c.Subject
	}
	return ActorSystem
}

// Event is one privileged action.
type Event struct {
	TenantID     uuid.UUID
	Action       string // e.g. "account.update", "api_key.revoke"
	ResourceType string
	ResourceID   string
	Before       any // nil when there is no prior state
	After        any // nil when the resource is gone
}

// Record appends e to audit_log inside tx. The actor and request id come from
// ctx. The table resolves through the caller's search_path (the service
// schema).
func Record(ctx context.Context, tx pgx.Tx, e Event) error {
	before, err := jsonOrNil(e.Before)
	if err != nil {
		return err
	}
	after, err := jsonOrNil(e.After)
	if err != nil {
		return err
	}
	var requestID *string
	if id := httpx.RequestIDFromContext(ctx); id != "" {
		requestID = &id
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO audit_log (tenant_id, actor, action, resource_type, resource_id, before, after, request_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		e.TenantID, ActorFromContext(ctx), e.Action, e.ResourceType, e.ResourceID, before, after, requestID)
	if err != nil {
		return fmt.Errorf("audit: record %s: %w", e.Action, err)
	}
	return nil
}

func jsonOrNil(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("audit: marshal state: %w", err)
	}
	return b, nil
}

// Entry is one audit_log row as the subcommand and the API print it. The last
// three fields are its place in the tenant's hash chain (see chain.go).
type Entry struct {
	ID           int64           `json:"id"`
	OccurredAt   time.Time       `json:"occurred_at"`
	TenantID     uuid.UUID       `json:"tenant_id"`
	Actor        string          `json:"actor"`
	Action       string          `json:"action"`
	ResourceType string          `json:"resource_type"`
	ResourceID   string          `json:"resource_id"`
	Before       json.RawMessage `json:"before,omitempty"`
	After        json.RawMessage `json:"after,omitempty"`
	RequestID    *string         `json:"request_id,omitempty"`
	ChainSeq     int64           `json:"chain_seq"`
	PrevHash     string          `json:"prev_hash"`
	EntryHash    string          `json:"entry_hash"`
}

// List returns the tenant's entries with from <= occurred_at < to, oldest
// first. tx must carry the tenant context (RLS).
func List(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, from, to time.Time) ([]Entry, error) {
	return Query(ctx, tx, tenantID, Filter{From: from, To: to})
}

// RunCLI implements the `audit-log` operator subcommand shared by every
// service: it prints the tenant's entries in [-from, -to) as JSON lines,
// connecting with the service's own runtime role and schema.
//
//	audit-log -tenant <uuid> [-from 2026-10-01T00:00:00Z] [-to 2026-10-20T00:00:00Z]
//
// -from defaults to 30 days ago and -to to now.
func RunCLI(ctx context.Context, args []string, schema string, stdout io.Writer) error {
	fs := flag.NewFlagSet("audit-log", flag.ContinueOnError)
	tenant := fs.String("tenant", "", "tenant id (required)")
	fromS := fs.String("from", "", "RFC 3339 lower bound, inclusive (default: 30 days ago)")
	toS := fs.String("to", "", "RFC 3339 upper bound, exclusive (default: now)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	tenantID, err := uuid.Parse(*tenant)
	if err != nil {
		return fmt.Errorf("-tenant: %w", err)
	}
	to := time.Now().UTC()
	if *toS != "" {
		if to, err = time.Parse(time.RFC3339, *toS); err != nil {
			return fmt.Errorf("-to: %w", err)
		}
	}
	from := to.AddDate(0, 0, -30)
	if *fromS != "" {
		if from, err = time.Parse(time.RFC3339, *fromS); err != nil {
			return fmt.Errorf("-from: %w", err)
		}
	}
	dsn := os.Getenv("LEDGERCORE_DATABASE_URL")
	if dsn == "" {
		return errors.New("LEDGERCORE_DATABASE_URL is required")
	}
	pool, err := pgxutil.NewPool(ctx, dsn, schema)
	if err != nil {
		return err
	}
	defer pool.Close()

	var entries []Entry
	if err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		entries, err = List(ctx, tx, tenantID, from, to)
		return err
	}); err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	return nil
}

// RunCommand runs the audit operator subcommand called name (audit-log,
// audit-verify or audit-heads) with the service's own role and schema; service
// names the service inside anchor files. IsCommand says whether name is one.
func RunCommand(ctx context.Context, name string, args []string, schema, service string, stdout io.Writer) error {
	switch name {
	case "audit-verify":
		return RunVerifyCLI(ctx, args, schema, service, stdout)
	case "audit-heads":
		return RunHeadsCLI(ctx, args, schema, service, stdout)
	}
	return RunCLI(ctx, args, schema, stdout)
}

// IsCommand reports whether name is an audit operator subcommand.
func IsCommand(name string) bool {
	return name == "audit-log" || name == "audit-verify" || name == "audit-heads"
}
