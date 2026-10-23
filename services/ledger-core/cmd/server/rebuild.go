// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/adapters/postgres"
)

// rebuildBalances is the `rebuild-balances` subcommand: an operator tool run
// inside the container (docker compose exec ledger-core /ledger-core
// rebuild-balances ...), with the service's own database role. It is a command
// rather than an endpoint so it adds no network surface and no credential, and
// rather than a bare SQL call so the tenant context is set for the operator.
// Without -apply it is a dry run that only reports the drift and the chain.
// With -apply it refuses to run on a broken journal chain (the drift may be the
// trace of an edit) unless -force -reason says why it is rewritten anyway.
func rebuildBalances(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("rebuild-balances", flag.ContinueOnError)
	tenant := fs.String("tenant", "", "tenant id (required)")
	ledger := fs.String("ledger", "", "ledger id (required)")
	account := fs.String("account", "", "rebuild only this account of the ledger")
	apply := fs.Bool("apply", false, "rewrite the drifted rows (default: dry run)")
	force := fs.Bool("force", false, "with -apply, rewrite the rows although the journal chain is broken (needs -reason; audited)")
	reason := fs.String("reason", "", "why the chain is broken and the rows are rewritten anyway (required with -force)")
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
	store, closePool, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer closePool()

	ctx = audit.WithActor(ctx, audit.ActorOperator)
	var override *postgres.ChainOverride
	if *force {
		override = &postgres.ChainOverride{Reason: *reason}
	}
	enc := json.NewEncoder(stdout)
	drift, err := store.RebuildBalances(ctx, tenantID, ledgerID, accountID, *apply, override)
	var broken *postgres.ChainBrokenError
	if errors.As(err, &broken) {
		if err := enc.Encode(map[string]any{
			"mode": "refused", "ledger_id": ledgerID,
			"chain_breaks": len(broken.Breaks), "first_break": breakView(broken.Breaks[0]),
		}); err != nil {
			return err
		}
		return errors.New("refused to apply: the journal hash chain is broken (see first_break); -force -reason rewrites the rows anyway")
	}
	if err != nil {
		return err
	}
	for _, d := range drift {
		if err := enc.Encode(d); err != nil {
			return err
		}
	}
	mode := "dry-run"
	if *apply {
		mode = "applied"
	}
	summary := map[string]any{"mode": mode, "drifted_rows": len(drift)}
	if *apply && *force {
		summary["forced"] = true
		summary["reason"] = *reason
	}
	if !*apply {
		_, breaks, err := store.VerifyChain(ctx, tenantID, ledgerID)
		if err != nil {
			return err
		}
		summary["chain_breaks"] = len(breaks)
		summary["first_break"] = nil
		if len(breaks) > 0 {
			summary["first_break"] = breakView(breaks[0])
		}
	}
	return enc.Encode(summary)
}
