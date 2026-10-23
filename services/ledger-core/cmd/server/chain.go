// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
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

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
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

// coverageAnchorFormat versions the record that pins a ledger's latest coverage
// snapshot (roadmap 6.33) next to its chain head. Same rule as anchorFormat.
const coverageAnchorFormat = "ledgercore.anchor.coverage.v1"

// coverageAnchorRecord is one line of an anchor file: the latest coverage
// snapshot of one ledger. Only ledgers with a snapshot get one.
type coverageAnchorRecord struct {
	Format       string    `json:"format"`
	TenantID     uuid.UUID `json:"tenant_id"`
	LedgerID     uuid.UUID `json:"ledger_id"`
	SnapshotID   uuid.UUID `json:"snapshot_id"`
	AsOf         time.Time `json:"as_of"`
	SnapshotHash string    `json:"snapshot_hash"`
	TakenAt      time.Time `json:"taken_at"`
	AnchoredAt   time.Time `json:"anchored_at"`
}

// anchorHeads is the `anchor-heads` subcommand: it prints, as JSON lines, the
// head (journal_number, entry_hash) of every ledger of the given tenants and
// the id and hash of each ledger's latest coverage snapshot, for the operator
// to publish outside the database (a file kept elsewhere, a signed commit).
// Read-only. Like rebuild-balances it runs inside the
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
		auditHeads, err := store.AuditHeads(ctx, tenantID, anchoredAt)
		if err != nil {
			return err
		}
		for _, r := range auditHeads {
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		snaps, err := store.LatestCoverageSnapshots(ctx, tenantID)
		if err != nil {
			return err
		}
		for _, s := range snaps {
			if err := enc.Encode(coverageAnchorRecord{
				Format:       coverageAnchorFormat,
				TenantID:     s.TenantID,
				LedgerID:     s.LedgerID,
				SnapshotID:   s.ID,
				AsOf:         s.AsOf,
				SnapshotHash: hex.EncodeToString(s.Hash),
				TakenAt:      s.TakenAt,
				AnchoredAt:   anchoredAt,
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
	var covAnchor *coverageAnchorRecord
	if *anchorPath != "" {
		if anchor, covAnchor, err = readAnchor(*anchorPath, ledgerID); err != nil {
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
	// The pinned coverage snapshot must still exist and hold the anchored hash,
	// both as stored and as recomputed from its report.
	if covAnchor != nil {
		var stored, recomputed string
		snap, err := store.GetCoverageSnapshot(ctx, tenantID, covAnchor.SnapshotID)
		if err != nil && !errors.Is(err, app.ErrNotFound) {
			return err
		}
		if err == nil {
			sum := sha256.Sum256([]byte(snap.Report))
			stored, recomputed = hex.EncodeToString(snap.Hash), hex.EncodeToString(sum[:])
		}
		covOK := stored == covAnchor.SnapshotHash && recomputed == covAnchor.SnapshotHash
		anchorOK = anchorOK && covOK
		summary["coverage_anchor"] = map[string]any{
			"snapshot_id":   covAnchor.SnapshotID,
			"snapshot_hash": covAnchor.SnapshotHash,
			"stored_hash":   stored,
			"report_hash":   recomputed,
			"anchored_at":   covAnchor.AnchoredAt,
			"ok":            covOK,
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

// readAnchor returns the anchor file's chain record for a ledger and, when the
// file has one, the record of its coverage snapshot. "-" reads stdin: the image
// has no shell, so `docker compose exec -T ... -anchor - < file` is how an
// anchor kept on the host reaches the command.
func readAnchor(path string, ledgerID uuid.UUID) (*anchorRecord, *coverageAnchorRecord, error) {
	var in io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path) //nolint:gosec // operator-supplied path, read-only
		if err != nil {
			return nil, nil, err
		}
		defer f.Close() //nolint:errcheck // read-only
		in = f
	}
	var chain *anchorRecord
	var cov *coverageAnchorRecord
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var head struct {
			Format string `json:"format"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			return nil, nil, fmt.Errorf("anchor %s: %w", path, err)
		}
		switch head.Format {
		case anchorFormat:
			var r anchorRecord
			if err := json.Unmarshal(line, &r); err != nil {
				return nil, nil, fmt.Errorf("anchor %s: %w", path, err)
			}
			if r.LedgerID == ledgerID && chain == nil {
				chain = &r
			}
		case coverageAnchorFormat:
			var r coverageAnchorRecord
			if err := json.Unmarshal(line, &r); err != nil {
				return nil, nil, fmt.Errorf("anchor %s: %w", path, err)
			}
			if r.LedgerID == ledgerID && cov == nil {
				cov = &r
			}
		case audit.AnchorFormat:
			// the audit chain's head: checked by audit-verify, not here
		default:
			return nil, nil, fmt.Errorf("anchor %s: unknown format %q", path, head.Format)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	if chain == nil {
		return nil, nil, fmt.Errorf("anchor %s has no record for ledger %s", path, ledgerID)
	}
	return chain, cov, nil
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
