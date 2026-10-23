// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/ident"
)

// Role is what a console user may do inside their tenant.
type Role string

const (
	RoleOwner    Role = "owner"    // everything, including managing admins and other owners
	RoleAdmin    Role = "admin"    // everything operational, manages operators/viewers/auditors
	RoleOperator Role = "operator" // reads and writes ledger + reconciliation, reads webhooks
	RoleViewer   Role = "viewer"   // reads ledger + reconciliation
	RoleAuditor  Role = "auditor"  // reads every service, writes nothing
	// RolePlatformOperator is LedgerCore's own staff (roadmap 7.5): it lives only
	// in the platform tenant, sees and decides every account's onboarding review,
	// and holds no scope on any tenant's data.
	RolePlatformOperator Role = "platform_operator"
)

// roleScopes maps a role to the JWT scopes its sessions mint. The wildcard
// ledger:frozen_override and ledger:reconciliation_source are never granted
// to a user: they stay explicit, API-key-only capabilities (see ident).
var roleScopes = map[Role][]string{
	RoleOwner: {
		ident.ScopeLedgerRead, ident.ScopeLedgerWrite,
		ident.ScopeReconRead, ident.ScopeReconWrite,
		ident.ScopeWebhooksRead, ident.ScopeWebhooksWrite,
	},
	RoleAdmin: {
		ident.ScopeLedgerRead, ident.ScopeLedgerWrite,
		ident.ScopeReconRead, ident.ScopeReconWrite,
		ident.ScopeWebhooksRead, ident.ScopeWebhooksWrite,
	},
	RoleOperator: {
		ident.ScopeLedgerRead, ident.ScopeLedgerWrite,
		ident.ScopeReconRead, ident.ScopeReconWrite,
		ident.ScopeWebhooksRead,
	},
	RoleViewer: {ident.ScopeLedgerRead, ident.ScopeReconRead},
	RoleAuditor: {
		ident.ScopeLedgerRead, ident.ScopeReconRead, ident.ScopeWebhooksRead,
	},
	RolePlatformOperator: {},
}

// Roles lists every role, most privileged first.
var Roles = []Role{RoleOwner, RoleAdmin, RoleOperator, RoleViewer, RoleAuditor}

// Valid reports whether r is a known role.
func (r Role) Valid() bool { _, ok := roleScopes[r]; return ok }

// Scopes returns a copy of the scopes a session of this role mints.
func (r Role) Scopes() []string { return append([]string{}, roleScopes[r]...) }

// CanManageUsers reports whether the role may invite, re-role and disable
// users (owner and admin).
func (r Role) CanManageUsers() bool { return r == RoleOwner || r == RoleAdmin }

// CanManageCredentials reports whether the role may create, rotate and revoke
// API credentials (owner and admin).
func (r Role) CanManageCredentials() bool { return r == RoleOwner || r == RoleAdmin }

// CanAssign reports whether a user of role r may grant (or take away) the
// target role: owners manage everyone, admins everyone below admin.
func (r Role) CanAssign(target Role) bool {
	// Nobody inside a tenant grants platform staff: it is created only through
	// the admin API (and the database refuses it outside the platform tenant).
	if target == RolePlatformOperator {
		return false
	}
	switch r {
	case RoleOwner:
		return target.Valid()
	case RoleAdmin:
		return target.Valid() && target != RoleOwner && target != RoleAdmin
	}
	return false
}

// User statuses.
const (
	UserStatusInvited  = "invited"
	UserStatusActive   = "active"
	UserStatusDisabled = "disabled"
)

// Errors of the user model.
var (
	ErrUserEmailTaken = errors.New("email already belongs to a user")
	ErrInvalidToken   = errors.New("token is invalid, expired or already used")
	ErrLastOwner      = errors.New("a tenant must keep at least one active owner")
)

// User is a person who signs in to the console of one tenant. Email is
// unique across the whole platform.
type User struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	Email        string
	PasswordHash string // PHC-style argon2id string; empty while invited
	Role         Role
	Status       string
	CreatedAt    time.Time
	ActivatedAt  *time.Time
	LastLoginAt  *time.Time
	// TwoFactorEnabled: the user has a confirmed authenticator (roadmap 7.3).
	TwoFactorEnabled bool
}

// MaxEmailLength is the RFC 5321 address limit.
const MaxEmailLength = 320

// NormalizeEmail lowercases and trims an address and checks it is a plain
// "local@domain" (no display name). ok is false for anything else.
func NormalizeEmail(raw string) (string, bool) {
	e := strings.ToLower(strings.TrimSpace(raw))
	if e == "" || len(e) > MaxEmailLength {
		return "", false
	}
	if a, err := mail.ParseAddress(e); err != nil || a.Address != e {
		return "", false
	}
	return e, true
}
