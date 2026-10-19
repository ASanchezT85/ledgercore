// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/adapters/postgres"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// anchorFormat versions the anchor record. Its fields and their meaning never
// change under this name; a new layout gets a new one.
const anchorFormat = "ledgercore.anchor.v1"

// anchorRecord is one line of an anchor file: the head of one ledger at the
// instant the anchor was taken. See docs/ledger-hash-chain.md.
type anchorRecord struct {
	Format        string     `json:"format"`
	TenantID      uuid.UUID  `json:"tenant_id"`
	LedgerID      uuid.UUID  `json:"ledger_id"`
	JournalNumber int64      `json:"journal_number"`
	EntryHash     string     `json:"entry_hash"`
	HeadPostedAt  *time.Time `json:"head_posted_at"`
	AnchoredAt    time.Time  `json:"anchored_at"`
}

// anchorHeads is the `anchor-heads` subcommand: it prints, as JSON lines, the
// head (journal_number, entry_hash) of every ledger of the given tenants, for
// the operator to publish outside the database (a file kept elsewhere, a
// signed commit). Read-only. Like rebuild-balances it runs inside the
// container with the service's own role, so it sees one tenant at a time.
func anchorHeads(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("anchor-heads", flag.ContinueOnError)
	tenants := fs.String("tenant", "", "tenant id, or a comma-separated list (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var tenantIDs []uuid.UUID
	for _, raw := range strings.Split(*tenants, ",") {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("-tenant: %w", err)
		}
		tenantIDs = append(tenantIDs, id)
	}
	store, closePool, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer closePool()

	anchoredAt := time.Now().UTC()
	enc := json.NewEncoder(stdout)
	for _, tenantID := range tenantIDs {
		heads, err := store.ChainHeads(ctx, tenantID)
		if err != nil {
			return err
		}
		for _, h := range heads {
			if err := enc.Encode(anchorRecord{
				Format:        anchorFormat,
				TenantID:      h.TenantID,
				LedgerID:      h.LedgerID,
				JournalNumber: h.JournalNumber,
				EntryHash:     hex.EncodeToString(h.EntryHash),
				HeadPostedAt:  h.PostedAt,
				AnchoredAt:    anchoredAt,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// verifyChain is the `verify-chain` subcommand: it recomputes a ledger's
// journal hash chain and prints every broken link as a JSON line, then a
// summary with the head and the first break. With -anchor it also checks that
// the chain still holds the entry_hash the anchor file published for this
// ledger, which catches a suffix rewritten consistently. Read-only; it exits
// non-zero when the chain is broken or does not match the anchor, so it can
// gate a scheduled job.
func verifyChain(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-chain", flag.ContinueOnError)
	tenant := fs.String("tenant", "", "tenant id (required)")
	ledger := fs.String("ledger", "", "ledger id (required)")
	anchorPath := fs.String("anchor", "", "anchor file written by anchor-heads to check the chain against (- reads stdin)")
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
	var anchor *anchorRecord
	if *anchorPath != "" {
		if anchor, err = readAnchor(*anchorPath, ledgerID); err != nil {
			return err
		}
	}
	store, closePool, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer closePool()

	head, breaks, err := store.VerifyChain(ctx, tenantID, ledgerID)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	for _, b := range breaks {
		if err := enc.Encode(breakView(b)); err != nil {
			return err
		}
	}
	summary := map[string]any{
		"ledger_id": ledgerID,
		"head": map[string]any{
			"journal_number": head.JournalNumber,
			"entry_hash":     hex.EncodeToString(head.EntryHash),
			"posted_at":      head.PostedAt,
		},
		"breaks":      len(breaks),
		"first_break": nil,
	}
	if len(breaks) > 0 {
		summary["first_break"] = breakView(breaks[0])
	}
	anchorOK := true
	if anchor != nil {
		stored, err := store.ChainEntryHash(ctx, tenantID, ledgerID, anchor.JournalNumber)
		if err != nil && !errors.Is(err, app.ErrNotFound) {
			return err
		}
		anchorOK = err == nil && hex.EncodeToString(stored) == anchor.EntryHash
		summary["anchor"] = map[string]any{
			"journal_number": anchor.JournalNumber,
			"entry_hash":     anchor.EntryHash,
			"stored_hash":    hex.EncodeToString(stored),
			"anchored_at":    anchor.AnchoredAt,
			"ok":             anchorOK,
		}
	}
	if err := enc.Encode(summary); err != nil {
		return err
	}
	if len(breaks) > 0 || !anchorOK {
		return errors.New("journal hash chain verification failed")
	}
	return nil
}

func breakView(b domain.ChainBreak) map[string]any {
	return map[string]any{
		"journal_number": b.JournalNumber,
		"transaction_id": b.TransactionID,
		"problem":        b.Problem,
		"stored":         hex.EncodeToString(b.Stored),
		"expected":       hex.EncodeToString(b.Expected),
	}
}

// readAnchor returns the anchor file's record for a ledger. "-" reads stdin:
// the image has no shell, so `docker compose exec -T ... -anchor - < file` is
// how an anchor kept on the host reaches the command.
func readAnchor(path string, ledgerID uuid.UUID) (*anchorRecord, error) {
	var in io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path) //nolint:gosec // operator-supplied path, read-only
		if err != nil {
			return nil, err
		}
		defer f.Close() //nolint:errcheck // read-only
		in = f
	}
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var r anchorRecord
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("anchor %s: %w", path, err)
		}
		if r.Format != anchorFormat {
			return nil, fmt.Errorf("anchor %s: unknown format %q", path, r.Format)
		}
		if r.LedgerID == ledgerID {
			return &r, nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("anchor %s has no record for ledger %s", path, ledgerID)
}

// openStore opens the operator subcommands' pool on LEDGERCORE_DATABASE_URL.
func openStore(ctx context.Context) (*postgres.Store, func(), error) {
	dsn := os.Getenv("LEDGERCORE_DATABASE_URL")
	if dsn == "" {
		return nil, nil, errors.New("LEDGERCORE_DATABASE_URL is required")
	}
	pool, err := pgxutil.NewPool(ctx, dsn, serviceSchema)
	if err != nil {
		return nil, nil, err
	}
	return postgres.NewStore(pool), pool.Close, nil
}
