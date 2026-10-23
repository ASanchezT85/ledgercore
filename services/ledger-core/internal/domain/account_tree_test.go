// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

func TestAncestorPaths(t *testing.T) {
	cases := []struct {
		path string
		want []string
	}{
		{"assets", nil},
		{"assets:cash", []string{"assets"}},
		{"assets:cash:usd", []string{"assets", "assets:cash"}},
		{"assets/cash.usd", nil}, // only ":" separates levels
		{":leading", nil},
		{"a::b", []string{"a", "a:"}},
	}
	for _, c := range cases {
		if got := AncestorPaths(c.path); !reflect.DeepEqual(got, c.want) {
			t.Errorf("AncestorPaths(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

// Every ancestor of a path is a parent of it, and nothing else is: the two
// functions must describe the same tree, since one drives account creation
// and the other (via the SQL range) drives postability.
func TestIsDescendantPathAgreesWithAncestorPaths(t *testing.T) {
	paths := []string{"a", "a:b", "a:b:c", "ab", "ab:c", "a:", "a::b", "b:a"}
	for _, child := range paths {
		anc := map[string]bool{}
		for _, p := range AncestorPaths(child) {
			anc[p] = true
		}
		for _, parent := range paths {
			if got := IsDescendantPath(parent, child); got != anc[parent] {
				t.Errorf("IsDescendantPath(%q, %q) = %v, ancestor = %v", parent, child, got, anc[parent])
			}
		}
	}
	if IsDescendantPath("assets", "assets") {
		t.Error("an account is not its own descendant")
	}
	if IsDescendantPath("assets", "assetsx:cash") {
		t.Error("a shared prefix without the separator is not a parent")
	}
}

func TestCheckPostable(t *testing.T) {
	leaf := Account{ID: uuid.New(), Path: "assets:cash", Postable: true}
	if err := leaf.CheckPostable(); err != nil {
		t.Errorf("leaf: %v", err)
	}
	parent := Account{ID: uuid.New(), Path: "assets"}
	if err := parent.CheckPostable(); !errors.Is(err, ErrNotPostable) {
		t.Errorf("parent: %v, want ErrNotPostable", err)
	}
}

func TestAggregateBalances(t *testing.T) {
	got := AggregateBalances([]Balance{
		{Asset: "USD", PostedDebits: 100, PostedCredits: 10, PendingDebits: 5, Held: 7, Version: 2},
		{Asset: "EUR", PostedCredits: 50, Version: 1},
		{Asset: "USD", PostedDebits: 1, PostedCredits: 2, PendingCredits: 3, Held: 1, Version: 4},
	})
	want := []Balance{
		{Asset: "EUR", PostedCredits: 50, Version: 1},
		{Asset: "USD", PostedDebits: 101, PostedCredits: 12, PendingDebits: 5, PendingCredits: 3, Held: 8, Version: 6},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AggregateBalances = %+v, want %+v", got, want)
	}
	if got := AggregateBalances(nil); len(got) != 0 {
		t.Errorf("AggregateBalances(nil) = %+v, want empty", got)
	}
}
