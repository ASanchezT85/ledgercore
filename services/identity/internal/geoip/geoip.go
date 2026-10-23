// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package geoip maps a client IP to an ISO 3166-1 country from a local IPinfo
// Lite MMDB file (roadmap 7.8). There is no network call at request time, and
// every doubt (no file, private address, unlisted range, bad input) answers
// "unknown" so callers never block a user on a guess.
package geoip

import (
	"log/slog"
	"net/netip"
	"strings"
	"sync"

	"github.com/oschwald/maxminddb-golang/v2"
)

// Resolver answers the country of an IP. ok is false for "don't know".
type Resolver interface {
	Country(ip string) (code string, ok bool)
}

// Unknown is the Resolver used when no database is configured.
type Unknown struct{}

// Country implements Resolver.
func (Unknown) Country(string) (string, bool) { return "", false }

// maxCached bounds the cache; when full it is dropped wholesale (the lookup is
// microseconds, the cache only spares the decode).
const maxCached = 10000

// MMDB resolves against an IPinfo Lite database file.
type MMDB struct {
	db    *maxminddb.Reader
	mu    sync.Mutex
	cache map[netip.Addr]string
}

// Open loads the database at path. The file is NOT part of the repository
// (its licence requires attribution and it is refreshed weekly); see
// scripts/geoip-refresh.sh.
func Open(path string) (*MMDB, error) {
	db, err := maxminddb.Open(path)
	if err != nil {
		return nil, err
	}
	return &MMDB{db: db, cache: make(map[netip.Addr]string)}, nil
}

// Load returns the MMDB at path, or Unknown when path is empty or the file
// cannot be read: a missing database degrades the feature, never the service.
func Load(path string) Resolver {
	if path == "" {
		slog.Info("LEDGERCORE_GEOIP_DB is empty; country lookup by IP is off")
		return Unknown{}
	}
	m, err := Open(path)
	if err != nil {
		slog.Warn("geoip database not usable; country lookup by IP is off", "path", path, "error", err)
		return Unknown{}
	}
	slog.Info("geoip database loaded", "path", path)
	return m
}

// Close releases the file.
func (m *MMDB) Close() error { return m.db.Close() }

type record struct {
	CountryCode string `maxminddb:"country_code"`
}

// Country implements Resolver.
func (m *MMDB) Country(ip string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return "", false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return "", false
	}
	m.mu.Lock()
	code, hit := m.cache[addr]
	m.mu.Unlock()
	if !hit {
		var r record
		if res := m.db.Lookup(addr); res.Found() {
			if err := res.Decode(&r); err != nil {
				r.CountryCode = ""
			}
		}
		code = strings.ToUpper(r.CountryCode)
		m.mu.Lock()
		if len(m.cache) >= maxCached {
			m.cache = make(map[netip.Addr]string)
		}
		m.cache[addr] = code
		m.mu.Unlock()
	}
	return code, len(code) == 2
}
