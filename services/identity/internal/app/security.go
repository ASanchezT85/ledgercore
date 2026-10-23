// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// Rejection is a signed request that identity refused.
type Rejection struct {
	Code     string
	ClientIP string
	// KeyID is the claimed X-Api-Key when it has the shape of one, else "".
	KeyID string
	// Credential is the credential the key id named; nil when none does.
	Credential *domain.APICredential
}

// SecurityRepository records the authentication events of signed requests and
// the alerts they raise (roadmap 7.10). Both writes are best effort for the
// caller: a failure here is logged and never changes the verdict.
type SecurityRepository interface {
	// RecordRejection writes the audit row of the refusal and counts it toward a
	// burst, raising the alert when the count reaches domain.BurstThreshold.
	RecordRejection(ctx context.Context, r Rejection) error
	// NoteCredentialIP records that c was used from ip. A first-ever address
	// raises credential_first_use, a later new one credential_new_ip; both also
	// leave an audit row. Seen addresses are a no-op.
	NoteCredentialIP(ctx context.Context, c domain.APICredential, ip string) error
	// ListSecurityAlerts returns the tenant's alerts, newest first, under its RLS.
	ListSecurityAlerts(ctx context.Context, tenantID uuid.UUID, limit int) ([]domain.SecurityAlert, error)
	// PurgeRejectionCounters drops the counters of windows that ended before.
	PurgeRejectionCounters(ctx context.Context, before time.Time) (int64, error)
}

// WithSecurity turns on the audit of refusals and the new-key / new-IP alerts.
func (s *CredentialService) WithSecurity(r SecurityRepository) *CredentialService {
	s.security = r
	s.seen = &seenSet{m: map[string]struct{}{}}
	return s
}

// ListSecurityAlerts returns the tenant's most recent alerts (at most 100).
func (s *CredentialService) ListSecurityAlerts(ctx context.Context, tenantID uuid.UUID) ([]domain.SecurityAlert, error) {
	if s.security == nil {
		return nil, nil
	}
	return s.security.ListSecurityAlerts(ctx, tenantID, 100)
}

// observe feeds the outcome of one verification to the security repository.
func (s *CredentialService) observe(ctx context.Context, in reqsig.VerifyRequest, cred domain.APICredential, err error) {
	if s.security == nil {
		return
	}
	var se *SignatureError
	switch {
	case err == nil:
		if s.seen.add(cred.ID.String() + "|" + in.ClientIP) {
			if nerr := s.security.NoteCredentialIP(ctx, cred, in.ClientIP); nerr != nil {
				slog.Error("note credential ip failed", "credential_id", cred.ID, "error", nerr)
			}
		}
	case errors.As(err, &se):
		// An outage is not a refusal, and an address outside the allow-list is
		// already audited, with its own counter, by checkIP.
		if se.Status == http.StatusServiceUnavailable || se.Code == httpx.CodeIPNotAllowed {
			return
		}
		rej := Rejection{Code: se.Code, ClientIP: in.ClientIP}
		if domain.ValidAPIKeyID(in.APIKey) {
			rej.KeyID = in.APIKey
		}
		if cred.ID != uuid.Nil {
			rej.Credential = &cred
		}
		if rerr := s.security.RecordRejection(ctx, rej); rerr != nil {
			slog.Error("record signature rejection failed", "code", se.Code, "error", rerr)
		}
	}
}

// seenSet remembers (credential, address) pairs already noted, so the hot path
// of an accepted request does not write. It is bounded: when full it forgets
// everything, which only costs a burst of idempotent no-op inserts.
type seenSet struct {
	mu sync.Mutex
	m  map[string]struct{}
}

const seenSetMax = 50_000

// add reports whether k was new.
func (s *seenSet) add(k string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[k]; ok {
		return false
	}
	if len(s.m) >= seenSetMax {
		s.m = map[string]struct{}{}
	}
	s.m[k] = struct{}{}
	return true
}
