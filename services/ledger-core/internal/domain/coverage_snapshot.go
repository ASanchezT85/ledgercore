// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// CoverageReportFormat versions the canonical report a snapshot hashes. Its
// fields and their meaning never change under this name; a new layout gets a
// new one. v2 splits the customer assets into liquid funds (customer_assets)
// and claims (customer_claims, roadmap 6.27). Stored v1 reports keep their
// bytes and their hash; they predate the split, so their customer_assets are
// all the customer assets there were, and they carry no claims.
const CoverageReportFormat = "ledgercore.coverage.v2"

// coverageReportFormatV1 is the layout before liquidity (roadmap 6.33).
const coverageReportFormatV1 = "ledgercore.coverage.v1"

// CoverageSnapshot is the coverage report of a ledger at AsOf, written once and
// never edited. Report is the canonical JSON, byte for byte, and Hash is its
// SHA-256, so the same facts always hash the same and anyone holding the hash
// can tell whether the stored report is still what was taken.
type CoverageSnapshot struct {
	ID       uuid.UUID
	TenantID uuid.UUID
	LedgerID uuid.UUID
	AsOf     time.Time
	Report   string
	Hash     []byte
	TakenBy  string
	TakenAt  time.Time
}

// canonicalCoverageRow carries amounts as strings, like the API, so no reader
// loses digits to a float. Exponent and the derived covered/shortfall are
// left out: they are not facts of the ledger.
type canonicalCoverageRow struct {
	Asset            string `json:"asset"`
	CustomerAssets   string `json:"customer_assets"`
	CustomerLiab     string `json:"customer_liabilities"`
	CustomerReceiv   string `json:"customer_receivables"`
	NegativeAccounts int64  `json:"negative_accounts"`
	// v2 only: absent from v1 reports, which decode it as "".
	CustomerClaims string `json:"customer_claims"`
}

type canonicalCoverageReport struct {
	Format   string                 `json:"format"`
	LedgerID uuid.UUID              `json:"ledger_id"`
	AsOf     string                 `json:"as_of"`
	Data     []canonicalCoverageRow `json:"data"`
}

// NewCoverageSnapshot builds the snapshot of rows at asOf: the canonical
// report (rows sorted by asset, as_of in UTC with nanoseconds) and its hash.
func NewCoverageSnapshot(id, tenantID, ledgerID uuid.UUID, asOf time.Time, rows []CoverageRow, takenBy string, takenAt time.Time) CoverageSnapshot {
	asOf = asOf.UTC()
	rows = append([]CoverageRow(nil), rows...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Asset < rows[j].Asset })
	rep := canonicalCoverageReport{
		Format:   CoverageReportFormat,
		LedgerID: ledgerID,
		AsOf:     asOf.Format(time.RFC3339Nano),
		Data:     make([]canonicalCoverageRow, len(rows)),
	}
	for i, r := range rows {
		rep.Data[i] = canonicalCoverageRow{
			Asset:            r.Asset,
			CustomerAssets:   strconv.FormatInt(r.Assets, 10),
			CustomerLiab:     strconv.FormatInt(r.Liabilities, 10),
			CustomerReceiv:   strconv.FormatInt(r.Receivables, 10),
			NegativeAccounts: r.NegativeAccounts,
			CustomerClaims:   strconv.FormatInt(r.Claims, 10),
		}
	}
	body, _ := json.Marshal(rep) // plain strings and numbers: cannot fail
	sum := sha256.Sum256(body)
	return CoverageSnapshot{ID: id, TenantID: tenantID, LedgerID: ledgerID, AsOf: asOf,
		Report: string(body), Hash: sum[:], TakenBy: takenBy, TakenAt: takenAt}
}

// Rows decodes the stored report back into coverage rows.
func (s CoverageSnapshot) Rows() ([]CoverageRow, error) {
	var rep canonicalCoverageReport
	if err := json.Unmarshal([]byte(s.Report), &rep); err != nil {
		return nil, fmt.Errorf("coverage snapshot %s: %w", s.ID, err)
	}
	if rep.Format != CoverageReportFormat && rep.Format != coverageReportFormatV1 {
		return nil, fmt.Errorf("coverage snapshot %s: unknown report format %q", s.ID, rep.Format)
	}
	rows := make([]CoverageRow, len(rep.Data))
	for i, r := range rep.Data {
		var err error
		rows[i] = CoverageRow{Asset: r.Asset, NegativeAccounts: r.NegativeAccounts}
		fields := []struct {
			dst *int64
			src string
		}{{&rows[i].Assets, r.CustomerAssets}, {&rows[i].Liabilities, r.CustomerLiab}, {&rows[i].Receivables, r.CustomerReceiv}}
		if rep.Format == CoverageReportFormat {
			fields = append(fields, struct {
				dst *int64
				src string
			}{&rows[i].Claims, r.CustomerClaims})
		}
		for _, f := range fields {
			if *f.dst, err = strconv.ParseInt(f.src, 10, 64); err != nil {
				return nil, fmt.Errorf("coverage snapshot %s: %w", s.ID, err)
			}
		}
	}
	return rows, nil
}
