// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package ident

import (
	"context"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
)

// Rate limits of the shared middleware (roadmap 7.10). Three independent
// token buckets, all in memory and per process:
//
//   - per client address, on every request, before any authentication work
//     (it protects identity's verify hop as much as the service itself);
//   - per client address, on authentication failures only: ten free failures,
//     then one more every six seconds. While the bucket is empty the address
//     gets 429 without the credential being looked at, so key guessing and a
//     flood of bad signatures cost identity nothing;
//   - per authenticated principal (credential id or console user), after the
//     request has authenticated.
//
// The gateway keeps its own per-IP limit in front of this; these exist for what
// the gateway cannot see (the principal, the failure outcome) and for a service
// reached without it. In memory means each replica counts alone, so the real
// ceiling is replicas x limit; a shared store would be the upgrade if a hard
// global ceiling is ever needed.

// Environment variables overriding the defaults. Each is "rate/burst" (requests
// per second and bucket size) or "off".
const (
	EnvRateLimitIP  = "LEDGERCORE_RATE_LIMIT_IP"
	EnvRateLimitKey = "LEDGERCORE_RATE_LIMIT_KEY"
)

// RateLimits configures the middleware's buckets. A zero field takes its
// default; a negative Rate turns that bucket off.
type RateLimits struct {
	IPRate, IPBurst   float64 // all requests per client address
	KeyRate, KeyBurst float64 // all requests per authenticated principal
	// FailBurst free authentication failures per address, refilled at
	// FailPerMinute.
	FailBurst, FailPerMinute float64
}

func (c RateLimits) withDefaults() RateLimits {
	def := func(v *float64, d float64) {
		if *v == 0 {
			*v = d
		}
	}
	def(&c.IPRate, 50)
	def(&c.IPBurst, 100)
	def(&c.KeyRate, 100)
	def(&c.KeyBurst, 200)
	def(&c.FailBurst, 10)
	def(&c.FailPerMinute, 10)
	return c
}

// rateLimitsFromEnv overlays the environment on cfg.
func rateLimitsFromEnv(cfg RateLimits) RateLimits {
	apply := func(name string, rate, burst *float64) {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			return
		}
		if raw == "off" {
			*rate = -1
			return
		}
		r, b, ok := strings.Cut(raw, "/")
		rv, err1 := strconv.ParseFloat(r, 64)
		bv, err2 := strconv.ParseFloat(b, 64)
		if !ok || err1 != nil || err2 != nil || rv <= 0 || bv < 1 {
			slog.Error("invalid "+name+": keeping the default", "value", raw)
			return
		}
		*rate, *burst = rv, bv
	}
	apply(EnvRateLimitIP, &cfg.IPRate, &cfg.IPBurst)
	apply(EnvRateLimitKey, &cfg.KeyRate, &cfg.KeyBurst)
	return cfg
}

// maxTrackedKeys bounds each limiter's memory. Past it, idle buckets are swept;
// if the table is still full a new key passes untracked: a limit that costs
// availability would be worse than the abuse it stops.
const maxTrackedKeys = 100_000

type bucket struct {
	tokens float64
	last   time.Time
}

// limiter is a keyed token bucket: refills at rate per second up to burst.
type limiter struct {
	mu        sync.Mutex
	m         map[string]*bucket
	rate      float64
	burst     float64
	now       func() time.Time
	lastSweep time.Time
	off       bool
}

func newLimiter(ratePerSec, burst float64, now func() time.Time) *limiter {
	return &limiter{
		m: map[string]*bucket{}, rate: ratePerSec, burst: burst, now: now,
		off: ratePerSec < 0,
	}
}

// refill returns key's bucket brought up to date, creating it full. nil means
// the table is full and the key is not tracked. The caller holds l.mu.
func (l *limiter) refill(key string, now time.Time) *bucket {
	b, ok := l.m[key]
	if !ok {
		if len(l.m) >= maxTrackedKeys {
			l.sweep(now)
			if len(l.m) >= maxTrackedKeys {
				return nil
			}
		}
		b = &bucket{tokens: l.burst, last: now}
		l.m[key] = b
		return b
	}
	b.tokens += now.Sub(b.last).Seconds() * l.rate
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	return b
}

// sweep drops buckets that have been idle long enough to be full again, which
// is indistinguishable from a bucket that never existed.
func (l *limiter) sweep(now time.Time) {
	idle := time.Duration(l.burst / l.rate * float64(time.Second))
	for k, b := range l.m {
		if now.Sub(b.last) >= idle {
			delete(l.m, k)
		}
	}
	l.lastSweep = now
}

// retryAfter is how long until one token is available.
func (l *limiter) retryAfter(b *bucket) time.Duration {
	return time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// take spends one token of key. When the bucket is empty it reports how long
// to wait.
func (l *limiter) take(key string) (bool, time.Duration) {
	if l.off {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastSweep) > time.Minute {
		l.sweep(now)
	}
	b := l.refill(key, now)
	if b == nil {
		return true, 0
	}
	if b.tokens < 1 {
		return false, l.retryAfter(b)
	}
	b.tokens--
	return true, 0
}

// open reports whether key still has a token, without spending it.
func (l *limiter) open(key string) (bool, time.Duration) {
	if l.off {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.refill(key, l.now())
	if b == nil || b.tokens >= 1 {
		return true, 0
	}
	return false, l.retryAfter(b)
}

// spend takes one token of key (a recorded failure), never below zero.
func (l *limiter) spend(key string) {
	if l.off {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if b := l.refill(key, l.now()); b != nil && b.tokens >= 1 {
		b.tokens--
	}
}

// limits is the middleware's set of buckets.
type limits struct {
	ip, key, fail *limiter
}

func newLimits(cfg RateLimits, now func() time.Time) *limits {
	cfg = rateLimitsFromEnv(cfg).withDefaults()
	return &limits{
		ip:   newLimiter(cfg.IPRate, cfg.IPBurst, now),
		key:  newLimiter(cfg.KeyRate, cfg.KeyBurst, now),
		fail: newLimiter(cfg.FailPerMinute/60, cfg.FailBurst, now),
	}
}

// addrKey normalises a client address into a bucket key: IPv4 and IPv4-mapped
// as is, IPv6 by its /64 (a single host owns a whole /64, so keying on the full
// address would let it rotate for free). An unparsable or empty address shares
// one bucket, which is what an unknown client deserves.
func addrKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return "unknown"
	}
	a = a.Unmap().WithZone("")
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.String()
	}
	return a.String()
}

// authOutcome lets the inner layers tell the rate limiter how a request fared:
// writeAuthError marks a refused credential, the success path marks a pass.
type authOutcome struct{ passed, failed bool }

type outcomeKey struct{}

func outcomeFrom(ctx context.Context) *authOutcome {
	st, _ := ctx.Value(outcomeKey{}).(*authOutcome)
	return st
}

// limitClientAddr is the address the limits key on: the TCP peer.
// ponytail: the 7.7 resolver (ClientIP, trusted proxies) replaces this once it is on main.
func limitClientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// writeRateLimited answers 429 with the platform error shape and Retry-After.
func writeRateLimited(w http.ResponseWriter, r *http.Request, wait time.Duration) {
	secs := int(math.Ceil(wait.Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	httpx.WriteError(w, r, http.StatusTooManyRequests, httpx.CodeRateLimited,
		"too many requests; retry after "+strconv.Itoa(secs)+" s")
}
