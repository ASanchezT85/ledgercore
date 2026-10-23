// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package audit

import (
	"context"
	"testing"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
)

func TestActorFromContext(t *testing.T) {
	bg := context.Background()
	withKey := ident.ContextWithClaims(bg, ident.Claims{Subject: "api_key:k1"})
	for _, c := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"nothing", bg, ActorSystem},
		{"jwt subject", withKey, "api_key:k1"},
		{"pinned beats jwt", WithActor(withKey, ActorOperator), ActorOperator},
		{"admin", WithActor(bg, ActorAdmin), ActorAdmin},
	} {
		if got := ActorFromContext(c.ctx); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
