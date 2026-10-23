// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package ident

import (
	"net/http"
	"os"
	"time"
)

// LegacySunset is the date the old single-value API keys ("lk_…", exchanged for
// a bearer JWT at POST /v1/auth/token) stop working (ADR-023). Until then they
// are accepted with a deprecation warning.
var LegacySunset = time.Date(2027, time.February, 1, 0, 0, 0, 0, time.UTC)

// LegacyRetired reports whether tokens minted from old API keys must be
// refused at now: after LegacySunset, or earlier when an operator sets
// LEDGERCORE_LEGACY_API_KEYS=deny.
func LegacyRetired(now time.Time) bool {
	return !now.Before(LegacySunset) || os.Getenv("LEDGERCORE_LEGACY_API_KEYS") == "deny"
}

// MarkLegacy adds the deprecation headers (RFC 9745 Deprecation, RFC 8594
// Sunset) to a response served on behalf of an old API key.
func MarkLegacy(w http.ResponseWriter) {
	w.Header().Set("Deprecation", "true")
	w.Header().Set("Sunset", LegacySunset.Format(http.TimeFormat))
}
