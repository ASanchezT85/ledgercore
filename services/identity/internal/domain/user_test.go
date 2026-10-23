// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
)

func TestPasswordHashRoundTrip(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Errorf("hash does not carry its parameters: %s", h)
	}
	if !VerifyPassword("correct horse battery", h) {
		t.Error("right password did not verify")
	}
	if VerifyPassword("correct horse batterz", h) {
		t.Error("wrong password verified")
	}
	h2, _ := HashPassword("correct horse battery")
	if h == h2 {
		t.Error("two hashes of the same password are equal: the salt is not random")
	}
	for _, bad := range []string{"", "plaintext", "$argon2id$v=19$m=1,t=1,p=1$AAAA", "$argon2i$v=19$m=19456,t=2,p=1$AAAA$AAAA"} {
		if VerifyPassword("x", bad) {
			t.Errorf("malformed hash %q verified", bad)
		}
	}
}

func TestCheckPassword(t *testing.T) {
	cases := []struct {
		name, pw, email string
		wantErr         bool
	}{
		{"fine", "tangerine-cathedral-42", "ana@example.com", false},
		{"too short", "short1!", "", true},
		{"11 chars", "abcdefghij1", "", true},
		{"12 chars ok", "abcdefghij1k", "", false},
		{"too long", strings.Repeat("a1", 65), "", true},
		{"common", "password1234", "", true},
		{"common, other case", "PassWord1234", "", true},
		{"one character", "aaaaaaaaaaaaaa", "", true},
		{"is the email", "ana.garcia@example.com", "ana.garcia@example.com", true},
		{"is the local part", "anagarciaperez", "anagarciaperez@example.com", true},
		{"unicode counts runes", "contraseña-ñandú", "", false},
	}
	for _, c := range cases {
		err := CheckPassword(c.pw, c.email)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err=%v wantErr=%v", c.name, err, c.wantErr)
		}
		if err != nil && !errors.Is(err, ErrWeakPassword) {
			t.Errorf("%s: error does not wrap ErrWeakPassword: %v", c.name, err)
		}
	}
}

func TestSecretTokens(t *testing.T) {
	a, ha, err := NewSecretToken()
	if err != nil {
		t.Fatal(err)
	}
	b, hb, _ := NewSecretToken()
	if a == b || string(ha) == string(hb) {
		t.Error("tokens repeat")
	}
	if len(a) != 43 { // 32 bytes, base64url without padding
		t.Errorf("token length %d, want 43", len(a))
	}
	if string(HashToken(a)) != string(ha) || string(HashToken(b)) == string(ha) {
		t.Error("HashToken is not the hash returned with the token")
	}
	if strings.Contains(string(ha), a) {
		t.Error("hash contains the plaintext")
	}
}

func TestLockoutFor(t *testing.T) {
	free := FreeAccountAttempts
	for n := 0; n <= free; n++ {
		if d := LockoutFor(n, free); d != 0 {
			t.Errorf("failure %d is within the free attempts but locks %v", n, d)
		}
	}
	want := []time.Duration{BaseLockout, 2 * BaseLockout, 4 * BaseLockout, 8 * BaseLockout, 16 * BaseLockout}
	for i, w := range want {
		if d := LockoutFor(free+1+i, free); d != w {
			t.Errorf("failure %d: lock %v, want %v", free+1+i, d, w)
		}
	}
	if d := LockoutFor(1000, free); d != MaxLockout {
		t.Errorf("lock does not cap: %v, want %v", d, MaxLockout)
	}
	if LockoutFor(free+1, FreeIPAttempts) != 0 {
		t.Error("the IP counter should have a larger free allowance than the account counter")
	}
}

func TestThrottleKeyHidesAndSeparates(t *testing.T) {
	k := ThrottleKey(ThrottleScopeAccount, "ana@example.com")
	if strings.Contains(k, "ana") || len(k) != 64 {
		t.Errorf("key leaks the subject or has the wrong shape: %s", k)
	}
	if k != ThrottleKey(ThrottleScopeAccount, "ana@example.com") {
		t.Error("key is not deterministic")
	}
	if k == ThrottleKey(ThrottleScopeIP, "ana@example.com") {
		t.Error("scopes share keys")
	}
}

func TestRoleScopes(t *testing.T) {
	for _, r := range Roles {
		if !r.Valid() {
			t.Errorf("%s is not valid", r)
		}
		s := r.Scopes()
		if slices.Contains(s, ident.ScopeWildcard) || slices.Contains(s, ident.ScopeLedgerFrozenOverride) {
			t.Errorf("%s carries a scope that must never reach a user: %v", r, s)
		}
		if !slices.Contains(s, ident.ScopeLedgerRead) {
			t.Errorf("%s cannot read the ledger", r)
		}
	}
	writes := func(r Role) bool {
		for _, s := range r.Scopes() {
			if strings.HasSuffix(s, ":write") {
				return true
			}
		}
		return false
	}
	if writes(RoleViewer) || writes(RoleAuditor) {
		t.Error("viewer and auditor must be read-only")
	}
	if !writes(RoleOperator) || !writes(RoleAdmin) || !writes(RoleOwner) {
		t.Error("operator, admin and owner must be able to write")
	}
	if slices.Contains(RoleOperator.Scopes(), ident.ScopeWebhooksWrite) {
		t.Error("operator must not manage webhooks")
	}
	if !slices.Contains(RoleAuditor.Scopes(), ident.ScopeWebhooksRead) || slices.Contains(RoleViewer.Scopes(), ident.ScopeWebhooksRead) {
		t.Error("auditor reads every service, viewer does not read webhooks")
	}
	if Role("root").Valid() || Role("").Valid() {
		t.Error("unknown roles are valid")
	}
	// Scopes returns a copy.
	s := RoleOwner.Scopes()
	s[0] = "tampered"
	if RoleOwner.Scopes()[0] == "tampered" {
		t.Error("Scopes exposes the internal slice")
	}
}

func TestRoleDelegation(t *testing.T) {
	cases := []struct {
		actor, target Role
		want          bool
	}{
		{RoleOwner, RoleOwner, true}, {RoleOwner, RoleAdmin, true}, {RoleOwner, RoleViewer, true},
		{RoleAdmin, RoleOwner, false}, {RoleAdmin, RoleAdmin, false},
		{RoleAdmin, RoleOperator, true}, {RoleAdmin, RoleViewer, true}, {RoleAdmin, RoleAuditor, true},
		{RoleOperator, RoleViewer, false}, {RoleViewer, RoleViewer, false}, {RoleAuditor, RoleAuditor, false},
		{RoleOwner, Role("root"), false},
	}
	for _, c := range cases {
		if got := c.actor.CanAssign(c.target); got != c.want {
			t.Errorf("%s assigning %s: got %v want %v", c.actor, c.target, got, c.want)
		}
	}
	if !RoleOwner.CanManageUsers() || !RoleAdmin.CanManageUsers() || RoleOperator.CanManageUsers() {
		t.Error("only owner and admin manage users")
	}
}

func TestNormalizeEmail(t *testing.T) {
	if e, ok := NormalizeEmail("  Ana@Example.COM "); !ok || e != "ana@example.com" {
		t.Errorf("got %q %v", e, ok)
	}
	for _, bad := range []string{"", "nope", "Ana <ana@example.com>", "a@b@c", strings.Repeat("a", 330) + "@x.com"} {
		if _, ok := NormalizeEmail(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSessionLive(t *testing.T) {
	now := time.Now()
	s := Session{LastSeenAt: now, ExpiresAt: now.Add(SessionMaxAge)}
	if !s.Live(now.Add(SessionIdleTimeout - time.Second)) {
		t.Error("session died before its idle timeout")
	}
	if s.Live(now.Add(SessionIdleTimeout + time.Second)) {
		t.Error("idle session still live")
	}
	busy := Session{LastSeenAt: now.Add(SessionMaxAge - time.Minute), ExpiresAt: now.Add(SessionMaxAge)}
	if busy.Live(now.Add(SessionMaxAge + time.Second)) {
		t.Error("session outlived its absolute lifetime")
	}
}
