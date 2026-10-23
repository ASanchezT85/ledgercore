// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package reqsig is the request-signature scheme of ADR-023: the canonical
// string, the HMAC, and the wire types of the verification call between a
// service and identity. It has no I/O so identity (which verifies), the
// services' middleware (which asks identity) and the tests (which replay the
// shared vectors in contracts/test-vectors) all use the same code.
package reqsig

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Request headers of a signed request.
const (
	HeaderAPIKey    = "X-Api-Key"
	HeaderTimestamp = "X-Timestamp"
	HeaderNonce     = "X-Nonce"
	HeaderSignature = "X-Signature"
	// HeaderIdempotencyKey is signed too: it changes what the request means.
	HeaderIdempotencyKey = "Idempotency-Key"
)

// Version is the first line of every canonical string. A future change of the
// scheme gets a new value, so a signature can never be valid under two.
const Version = "LC1-HMAC-SHA256"

const (
	// MaxSkew is how far X-Timestamp may be from the verifier's clock, either way.
	MaxSkew = 300 * time.Second
	// NonceTTL is how long a nonce is remembered: twice MaxSkew, so a nonce
	// outlives every timestamp that could still be accepted.
	NonceTTL = 600 * time.Second
)

// Request is what the signature covers.
type Request struct {
	Method         string `json:"method"`          // HTTP method
	Host           string `json:"host"`            // Host the client connected to, as sent
	Path           string `json:"path"`            // request path as sent (percent-encoded or not)
	RawQuery       string `json:"query"`           // query string as sent, without the leading "?"
	IdempotencyKey string `json:"idempotency_key"` // Idempotency-Key header, "" if absent
	APIKey         string `json:"api_key"`
	Timestamp      string `json:"timestamp"` // unix seconds, decimal
	Nonce          string `json:"nonce"`
	BodySHA256     string `json:"body_sha256"` // lower-case hex SHA-256 of the exact body bytes
}

// ErrBadEncoding means the path or query holds an invalid percent-escape.
var ErrBadEncoding = errors.New("reqsig: malformed percent-encoding in path or query")

// BodyHash returns the lower-case hex SHA-256 of body (of "" for no body).
func BodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Canonical builds the string that is signed.
func Canonical(r Request) (string, error) {
	path, err := canonicalPath(r.Path)
	if err != nil {
		return "", err
	}
	query, err := CanonicalQuery(r.RawQuery)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{
		Version,
		strings.ToUpper(r.Method),
		strings.ToLower(r.Host),
		path,
		query,
		r.APIKey,
		r.Timestamp,
		r.Nonce,
		r.IdempotencyKey,
		r.BodySHA256,
	}, "\n"), nil
}

// Sign returns hex(HMAC-SHA256(secret, canonical)).
func Sign(secret, canonical string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(canonical))
	return hex.EncodeToString(m.Sum(nil))
}

// Valid reports, in constant time, whether signature is the HMAC of canonical.
func Valid(secret, canonical, signature string) bool {
	got, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(canonical))
	return hmac.Equal(got, m.Sum(nil))
}

// CheckTimestamp parses X-Timestamp and enforces the ±MaxSkew window.
func CheckTimestamp(raw string, now time.Time) error {
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ts <= 0 {
		return errors.New("X-Timestamp must be unix seconds")
	}
	d := now.Sub(time.Unix(ts, 0))
	if d < 0 {
		d = -d
	}
	if d > MaxSkew {
		return ErrSkew
	}
	return nil
}

// ErrSkew is returned by CheckTimestamp for a well-formed but stale/future time.
var ErrSkew = errors.New("X-Timestamp is outside the allowed window")

// ValidNonce reports whether a nonce is 16–64 characters of [A-Za-z0-9_-].
func ValidNonce(n string) bool {
	if len(n) < 16 || len(n) > 64 {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// canonicalPath re-encodes the path segment by segment, so "%2F" inside a
// segment stays "%2F" and never becomes a separator.
func canonicalPath(p string) (string, error) {
	if p == "" {
		return "/", nil
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		dec, err := url.PathUnescape(s)
		if err != nil {
			return "", ErrBadEncoding
		}
		segs[i] = encode(dec)
	}
	return strings.Join(segs, "/"), nil
}

// CanonicalQuery decodes the pairs of a raw query, sorts them by key then
// value and re-encodes them (RFC 3986 unreserved characters only).
func CanonicalQuery(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	type pair struct{ k, v string }
	var pairs []pair
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		dk, err := url.QueryUnescape(k)
		if err != nil {
			return "", ErrBadEncoding
		}
		dv, err := url.QueryUnescape(v)
		if err != nil {
			return "", ErrBadEncoding
		}
		pairs = append(pairs, pair{dk, dv})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = encode(p.k) + "=" + encode(p.v)
	}
	return strings.Join(out, "&"), nil
}

const upperHex = "0123456789ABCDEF"

// encode percent-encodes every byte except RFC 3986 unreserved characters.
func encode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&15])
	}
	return b.String()
}

// ---- Verification call (service → identity) -------------------------------

// InternalTokenHeader authenticates a service to identity's internal routes.
const InternalTokenHeader = "X-Internal-Token"

// VerifyPath is identity's internal verification route.
const VerifyPath = "/internal/v1/signatures/verify"

// VerifyRequest is the body of the verification call. It carries the signature
// material and the hash of the body, never the body or any secret.
type VerifyRequest struct {
	Request
	Signature string `json:"signature"`
	// Environment is what the calling deployment serves ("sandbox" | "live");
	// empty accepts both (local development).
	Environment string `json:"environment,omitempty"`
	// ClientIP is the address the calling service resolved for the request
	// (ident.ClientIP: the peer, or the first untrusted hop of X-Forwarded-For
	// when the peer is a trusted proxy). Identity checks it against the
	// credential's allow-list; empty means the caller could not tell.
	ClientIP string `json:"client_ip,omitempty"`
}

// VerifyResponse is the answer for a valid signature.
type VerifyResponse struct {
	CredentialID string   `json:"credential_id"`
	TenantID     string   `json:"tenant_id"`
	Environment  string   `json:"environment"`
	Scopes       []string `json:"scopes"`
}
