// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpx

import "net/http"

// SecurityHeaders sets the browser-facing hardening headers on every API
// response (7.10). The APIs only speak JSON, so the policy is the strictest
// one: no resource of any kind may load from a response, it cannot be framed,
// sniffed or cached. HSTS is sent unconditionally: it is ignored over plain
// HTTP (dev) and only takes effect behind the TLS-terminating gateway. The
// headers are set before the handler runs so a handler that needs another
// value (none today) can override it.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
