// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/adapters/postgres"
)

// rebuildBalances is the `rebuild-balances` subcommand: an operator tool run
// inside the container (docker compose exec ledger-core /ledger-core
// rebuild-balances ...), with the service's own database role. It is a command
// rather than an endpoint so it adds no network surface and no credential, and
// rather than a bare SQL call so the tenant context is set for the operator.
// Without -apply it is a dry run that only reports the drift.
func rebuildBalances(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("rebuild-balances", flag.ContinueOnError)
	tenant := fs.String("tenant", "", "tenant id (required)")
	ledger := fs.String("ledger", "", "ledger id (required)")
	account := fs.String("account", "", "rebuild only this account of the ledger")
	apply := fs.Bool("apply", false, "rewrite the drifted rows (default: dry run)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	tenantID, err := uuid.Parse(*tenant)
	if err != nil {
		return fmt.Errorf("-tenant: %w", err)
	}
	ledgerID, err := uuid.Parse(*ledger)
	if err != nil {
		return fmt.Errorf("-ledger: %w", err)
	}
	var accountID *uuid.UUID
	if *account != "" {
		id, err := uuid.Parse(*account)
		if err != nil {
			return fmt.Errorf("-account: %w", err)
		}
		accountID = &id
	}
	dsn := os.Getenv("LEDGERCORE_DATABASE_URL")
	if dsn == "" {
		return errors.New("LEDGERCORE_DATABASE_URL is required")
	}
	pool, err := pgxutil.NewPool(ctx, dsn, serviceSchema)
	if err != nil {
		return err
	}
	defer pool.Close()

	ctx = audit.WithActor(ctx, audit.ActorOperator)
	drift, err := postgres.NewStore(pool).RebuildBalances(ctx, tenantID, ledgerID, accountID, *apply)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	for _, d := range drift {
		if err := enc.Encode(d); err != nil {
			return err
		}
	}
	mode := "dry-run"
	if *apply {
		mode = "applied"
	}
	return enc.Encode(map[string]any{"mode": mode, "drifted_rows": len(drift)})
}
