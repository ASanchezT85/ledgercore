// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package ident

import (
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func TestLimiterBurstThenRefill(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	l := newLimiter(2, 3, clk.now) // 2/s, burst 3
	for i := 0; i < 3; i++ {
		if ok, _ := l.take("a"); !ok {
			t.Fatalf("take %d inside the burst was refused", i)
		}
	}
	ok, wait := l.take("a")
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("4th take = %v wait %v, want refused with a wait of up to 1s", ok, wait)
	}
	if ok, _ := l.take("b"); !ok {
		t.Fatal("another key shares the bucket")
	}
	clk.t = clk.t.Add(600 * time.Millisecond) // 1.2 tokens
	if ok, _ := l.take("a"); !ok {
		t.Fatal("no token after the refill")
	}
	if ok, _ := l.take("a"); ok {
		t.Fatal("refill granted more than it earned")
	}
}

func TestFailureBucketOnlyCountsSpentFailures(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	l := newLimiter(10.0/60, 10, clk.now)
	for i := 0; i < 50; i++ { // looking never spends
		if ok, _ := l.open("ip"); !ok {
			t.Fatal("open spent a token")
		}
	}
	for i := 0; i < 10; i++ {
		l.spend("ip")
	}
	ok, wait := l.open("ip")
	if ok || wait <= 0 {
		t.Fatalf("after 10 failures open = %v wait %v, want closed", ok, wait)
	}
	clk.t = clk.t.Add(7 * time.Second) // one token every 6 s
	if ok, _ := l.open("ip"); !ok {
		t.Fatal("still closed after a refill period")
	}
}

func TestLimiterOffAndSweep(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	off := newLimiter(-1, 1, clk.now)
	for i := 0; i < 100; i++ {
		if ok, _ := off.take("a"); !ok {
			t.Fatal("a disabled limiter refused")
		}
	}
	l := newLimiter(1, 1, clk.now)
	l.take("old")
	clk.t = clk.t.Add(2 * time.Minute)
	l.take("new") // the sweep runs on this call
	if _, ok := l.m["old"]; ok {
		t.Fatal("an idle bucket survived the sweep")
	}
}

func TestAddrKey(t *testing.T) {
	cases := map[string]string{
		"203.0.113.9":                 "203.0.113.9",
		"::ffff:203.0.113.9":          "203.0.113.9",
		"2001:db8:1:2:aaaa::1":        "2001:db8:1:2::/64",
		"2001:db8:1:2:bbbb:cccc::dd1": "2001:db8:1:2::/64",
		"":                            "unknown",
		"not an ip":                   "unknown",
	}
	for in, want := range cases {
		if got := addrKey(in); got != want {
			t.Errorf("addrKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRateLimitsFromEnv(t *testing.T) {
	t.Setenv(EnvRateLimitIP, "7/14")
	t.Setenv(EnvRateLimitKey, "off")
	c := rateLimitsFromEnv(RateLimits{}).withDefaults()
	if c.IPRate != 7 || c.IPBurst != 14 || c.KeyRate >= 0 || c.FailBurst != 10 {
		t.Fatalf("unexpected limits %+v", c)
	}
	t.Setenv(EnvRateLimitIP, "garbage")
	if c := rateLimitsFromEnv(RateLimits{}).withDefaults(); c.IPRate != 50 {
		t.Fatalf("an invalid value must keep the default, got %+v", c)
	}
}
