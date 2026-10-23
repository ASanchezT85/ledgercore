// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package audit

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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
)

// Every tenant's audit_log is a hash chain (migration "audit_log_hash_chain" of
// each service, roadmap 6.35): chain_seq is a gap-free position, prev_hash the
// previous entry_hash and entry_hash the SHA-256 of the row's canonical form.
// The database assigns the link in a BEFORE INSERT trigger; this file only
// reads and checks it. Format and runbook: docs/audit-log.md.

// AnchorFormat versions the record that pins a tenant's audit head. Its fields
// and their meaning never change under this name; a new layout gets a new one.
const AnchorFormat = "ledgercore.anchor.audit.v1"

// Genesis is the prev_hash of a chain's first entry, and the head of an empty one.
var Genesis = strings.Repeat("00", 32)

// Filter narrows Query. Zero values mean "no restriction".
type Filter struct {
	From, To     time.Time // From <= occurred_at < To
	Action       string
	ResourceType string
	ResourceID   string
	AfterSeq     int64 // keyset: only entries with chain_seq > AfterSeq
	Limit        int   // 0 = all
}

// Query returns the tenant's entries matching f in chain order (oldest first).
// tx must carry the tenant context (RLS).
func Query(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, f Filter) ([]Entry, error) {
	q := `SELECT id, occurred_at, tenant_id, actor, action, resource_type, resource_id, before, after, request_id,
	             chain_seq, prev_hash, entry_hash
	      FROM audit_log WHERE tenant_id = $1 AND chain_seq > $2
	        AND ($3::timestamptz IS NULL OR occurred_at >= $3)
	        AND ($4::timestamptz IS NULL OR occurred_at < $4)
	        AND ($5 = '' OR action = $5)
	        AND ($6 = '' OR resource_type = $6)
	        AND ($7 = '' OR resource_id = $7)
	      ORDER BY chain_seq`
	args := []any{tenantID, f.AfterSeq, nullTime(f.From), nullTime(f.To), f.Action, f.ResourceType, f.ResourceID}
	if f.Limit > 0 {
		q += ` LIMIT $8`
		args = append(args, f.Limit)
	}
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("audit: list: %w", err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var before, after, prev, hash []byte // nil for SQL NULL, so omitempty drops them
		if err := rows.Scan(&e.ID, &e.OccurredAt, &e.TenantID, &e.Actor, &e.Action,
			&e.ResourceType, &e.ResourceID, &before, &after, &e.RequestID,
			&e.ChainSeq, &prev, &hash); err != nil {
			return nil, fmt.Errorf("audit: scan: %w", err)
		}
		e.Before, e.After = before, after
		e.PrevHash, e.EntryHash = hex.EncodeToString(prev), hex.EncodeToString(hash)
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Head is the last link of a tenant's chain. ChainSeq 0 with the genesis hash
// (64 zeros) is an empty chain.
type Head struct {
	ChainSeq   int64      `json:"chain_seq"`
	EntryHash  string     `json:"entry_hash"`
	OccurredAt *time.Time `json:"occurred_at"`
}

// HeadOf returns the last link of the tenant's chain.
func HeadOf(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) (Head, error) {
	head := Head{EntryHash: Genesis}
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT chain_seq, entry_hash, occurred_at FROM audit_log
		WHERE tenant_id = $1 ORDER BY chain_seq DESC LIMIT 1`, tenantID).Scan(&head.ChainSeq, &hash, &head.OccurredAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return head, nil
	case err != nil:
		return head, fmt.Errorf("audit: head: %w", err)
	}
	head.EntryHash = hex.EncodeToString(hash)
	return head, nil
}

// Break is one problem found by Verify: "seq_gap", "prev_hash" or "entry_hash".
type Break struct {
	ChainSeq int64  `json:"chain_seq"`
	Problem  string `json:"problem"`
	Stored   string `json:"stored"`
	Expected string `json:"expected"`
}

// Verify recomputes the tenant's chain (the service's verify_audit_chain) and
// returns its head and every broken link in chain order; no breaks means the
// stored chain is intact. Read-only; it reads the whole tenant trail.
func Verify(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) (Head, []Break, error) {
	head, err := HeadOf(ctx, tx, tenantID)
	if err != nil {
		return head, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT chain_seq, problem, stored, expected FROM verify_audit_chain($1)`, tenantID)
	if err != nil {
		return head, nil, fmt.Errorf("audit: verify: %w", err)
	}
	defer rows.Close()
	var breaks []Break
	for rows.Next() {
		var b Break
		var stored, expected []byte
		if err := rows.Scan(&b.ChainSeq, &b.Problem, &stored, &expected); err != nil {
			return head, nil, err
		}
		if b.Problem == "seq_gap" { // positions as text, not hashes
			b.Stored, b.Expected = string(stored), string(expected)
		} else {
			b.Stored, b.Expected = hex.EncodeToString(stored), hex.EncodeToString(expected)
		}
		breaks = append(breaks, b)
	}
	return head, breaks, rows.Err()
}

// EntryHashAt returns the stored entry_hash at a chain position (the genesis
// for 0) and false when no entry holds it, to compare against an anchor.
func EntryHashAt(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, seq int64) (string, bool, error) {
	if seq == 0 {
		return Genesis, true, nil
	}
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT entry_hash FROM audit_log WHERE tenant_id = $1 AND chain_seq = $2`, tenantID, seq).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return hex.EncodeToString(hash), err == nil, err
}

// AnchorRecord is one line of an anchor file: the head of one tenant's audit
// chain in one service at the instant the anchor was taken.
type AnchorRecord struct {
	Format     string     `json:"format"`
	Service    string     `json:"service"`
	TenantID   uuid.UUID  `json:"tenant_id"`
	ChainSeq   int64      `json:"chain_seq"`
	EntryHash  string     `json:"entry_hash"`
	HeadAt     *time.Time `json:"head_occurred_at"`
	AnchoredAt time.Time  `json:"anchored_at"`
}

// Heads returns the anchor record of each tenant, in the order given.
func Heads(ctx context.Context, pool *pgxpool.Pool, service string, tenants []uuid.UUID, at time.Time) ([]AnchorRecord, error) {
	var out []AnchorRecord
	for _, id := range tenants {
		var head Head
		if err := pgxutil.WithTenantTx(ctx, pool, id, func(tx pgx.Tx) (err error) {
			head, err = HeadOf(ctx, tx, id)
			return err
		}); err != nil {
			return nil, err
		}
		out = append(out, AnchorRecord{Format: AnchorFormat, Service: service, TenantID: id,
			ChainSeq: head.ChainSeq, EntryHash: head.EntryHash, HeadAt: head.OccurredAt, AnchoredAt: at})
	}
	return out, nil
}

// ParseTenants splits a comma-separated list of tenant ids.
func ParseTenants(list string) ([]uuid.UUID, error) {
	var out []uuid.UUID
	for _, raw := range strings.Split(list, ",") {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("-tenant: %w", err)
		}
		out = append(out, id)
	}
	return out, nil
}

// ReadAnchor returns the tenant's audit record for service in an anchor file
// ("-" reads stdin), skipping lines of other formats such as the journal's.
func ReadAnchor(path, service string, tenantID uuid.UUID) (*AnchorRecord, error) {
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
		var r AnchorRecord
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("anchor %s: %w", path, err)
		}
		if r.Format == AnchorFormat && r.Service == service && r.TenantID == tenantID {
			return &r, nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("anchor %s has no audit record for %s tenant %s", path, service, tenantID)
}

func openPool(ctx context.Context, schema string) (*pgxpool.Pool, error) {
	dsn := os.Getenv("LEDGERCORE_DATABASE_URL")
	if dsn == "" {
		return nil, errors.New("LEDGERCORE_DATABASE_URL is required")
	}
	return pgxutil.NewPool(ctx, dsn, schema)
}

// RunHeadsCLI implements the `audit-heads` operator subcommand: it prints, as
// JSON lines, the head of each given tenant's audit chain for the operator to
// publish outside the database, like `anchor-heads` does for the journal.
//
//	audit-heads -tenant <uuid>[,<uuid>...]
func RunHeadsCLI(ctx context.Context, args []string, schema, service string, stdout io.Writer) error {
	fs := flag.NewFlagSet("audit-heads", flag.ContinueOnError)
	tenants := fs.String("tenant", "", "tenant id, or a comma-separated list (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ids, err := ParseTenants(*tenants)
	if err != nil {
		return err
	}
	pool, err := openPool(ctx, schema)
	if err != nil {
		return err
	}
	defer pool.Close()
	recs, err := Heads(ctx, pool, service, ids, time.Now().UTC())
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	for _, r := range recs {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}

// RunVerifyCLI implements the `audit-verify` operator subcommand: it
// recomputes a tenant's audit chain, prints every broken link as a JSON line
// and then a summary, and fails when the chain is broken or, with -anchor, no
// longer holds the hash an anchor file published.
//
//	audit-verify -tenant <uuid> [-anchor <file>|-]
func RunVerifyCLI(ctx context.Context, args []string, schema, service string, stdout io.Writer) error {
	fs := flag.NewFlagSet("audit-verify", flag.ContinueOnError)
	tenant := fs.String("tenant", "", "tenant id (required)")
	anchorPath := fs.String("anchor", "", "anchor file written by audit-heads or anchor-heads (- reads stdin)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	tenantID, err := uuid.Parse(*tenant)
	if err != nil {
		return fmt.Errorf("-tenant: %w", err)
	}
	var anchor *AnchorRecord
	if *anchorPath != "" {
		if anchor, err = ReadAnchor(*anchorPath, service, tenantID); err != nil {
			return err
		}
	}
	pool, err := openPool(ctx, schema)
	if err != nil {
		return err
	}
	defer pool.Close()

	var head Head
	var breaks []Break
	anchorOK := true
	summary := map[string]any{"service": service, "tenant_id": tenantID}
	if err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		var err error
		if head, breaks, err = Verify(ctx, tx, tenantID); err != nil {
			return err
		}
		if anchor != nil {
			stored, found, err := EntryHashAt(ctx, tx, tenantID, anchor.ChainSeq)
			if err != nil {
				return err
			}
			anchorOK = found && stored == anchor.EntryHash
			summary["anchor"] = map[string]any{"chain_seq": anchor.ChainSeq, "entry_hash": anchor.EntryHash,
				"stored_hash": stored, "anchored_at": anchor.AnchoredAt, "ok": anchorOK}
		}
		return nil
	}); err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	for _, b := range breaks {
		if err := enc.Encode(b); err != nil {
			return err
		}
	}
	summary["head"], summary["breaks"], summary["first_break"] = head, len(breaks), nil
	if len(breaks) > 0 {
		summary["first_break"] = breaks[0]
	}
	if err := enc.Encode(summary); err != nil {
		return err
	}
	if len(breaks) > 0 || !anchorOK {
		return errors.New("audit hash chain verification failed")
	}
	return nil
}
