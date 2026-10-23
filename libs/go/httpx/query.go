// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpx

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// WithPage appends the uniform pagination parameters (?limit=, ?cursor=) to a
// route's declared query parameters.
func WithPage(names ...string) []string {
	return append(names[:len(names):len(names)], "limit", "cursor")
}

// StrictQuery makes query strings as strict as request bodies: a parameter the
// matched route does not declare is a 400 validation_failed that names it,
// instead of being silently ignored (an ignored filter makes a wrong answer
// look valid). allowed maps a ServeMux pattern ("GET /v1/accounts/{id}") to the
// parameters that route accepts; a route absent from the map accepts none.
// Requests the mux cannot route pass through so it answers 404/405 itself.
//
// It hands mux the very same *http.Request, so wrapping it with obs.Route
// keeps working (the mux sets r.Pattern on that request).
func StrictQuery(mux *http.ServeMux, allowed map[string][]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			if msg := unknownQueryMessage(r, allowed[pattern]); msg != "" {
				WriteError(w, r, http.StatusBadRequest, CodeValidationFailed, msg)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// unknownQueryMessage returns the 400 message for the first (sorted, so the
// answer is stable) query parameter not in accepted, or "" when all are.
func unknownQueryMessage(r *http.Request, accepted []string) string {
	var unknown []string
	for name := range r.URL.Query() {
		known := false
		for _, a := range accepted {
			if a == name {
				known = true
				break
			}
		}
		if !known {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) == 0 {
		return ""
	}
	sort.Strings(unknown)
	list := "none"
	if len(accepted) > 0 {
		sorted := append([]string(nil), accepted...)
		sort.Strings(sorted)
		list = strings.Join(sorted, ", ")
	}
	return fmt.Sprintf("unknown query parameter %q (accepted: %s)", unknown[0], list)
}
