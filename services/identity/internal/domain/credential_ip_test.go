// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"reflect"
	"testing"
)

func TestNormalizeAllowlist(t *testing.T) {
	got, err := NormalizeAllowlist([]string{
		"203.0.113.7", "203.0.113.7/32", " 198.51.100.77/24 ", "2001:db8::1", "2001:db8:ab::5/48",
		"::ffff:10.1.2.3", "::ffff:192.0.2.0/120",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"203.0.113.7/32", "198.51.100.0/24", "2001:db8::1/128", "2001:db8:ab::/48", "10.1.2.3/32", "192.0.2.0/24"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if empty, err := NormalizeAllowlist(nil); err != nil || len(empty) != 0 {
		t.Fatalf("empty list: %v, %v", empty, err)
	}
	for _, bad := range []string{"", "banana", "1.2.3.4/33", "1.2.3/24", "2001:db8::/129", "0.0.0.0/0", "::/0", "::ffff:0:0/64", "fe80::1%eth0", "1.2.3.4/"} {
		if _, err := NormalizeAllowlist([]string{bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	tooMany := make([]string, MaxAllowedCIDRs+1)
	for i := range tooMany {
		tooMany[i] = "10.0.0." + string(rune('0'+i%10)) + "/32"
	}
	if _, err := NormalizeAllowlist(tooMany); err == nil {
		t.Error("accepted more than MaxAllowedCIDRs entries")
	}
}

func TestAllowsIP(t *testing.T) {
	c := APICredential{AllowedCIDRs: []string{"203.0.113.0/24", "198.51.100.9/32", "2001:db8:ab::/48"}}
	for ip, want := range map[string]bool{
		"203.0.113.1":        true,
		"203.0.113.255":      true,
		"203.0.114.1":        false,
		"198.51.100.9":       true,
		"198.51.100.10":      false,
		"2001:db8:ab::1":     true,
		"2001:db8:ab:ffff::": true,
		"2001:db8:ac::1":     false,
		"::ffff:203.0.113.5": true, // an IPv4 client on a dual-stack socket
		"":                   false,
		"not-an-ip":          false,
	} {
		if got := c.AllowsIP(ip); got != want {
			t.Errorf("AllowsIP(%q) = %v, want %v", ip, got, want)
		}
	}
	// An empty list is "any address", even an unparseable one.
	if !(APICredential{}).AllowsIP("") {
		t.Error("an empty list must allow everything")
	}
}
