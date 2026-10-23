// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"log/slog"
	"time"
)

// SweepIntercompany runs one pass of the intercompany check (ADR-015, roadmap
// 6.22): for every tenant with ledger transfers it looks for transfers whose
// due accounts do not eliminate per asset and publishes one
// ledger.intercompany.checked event with them, which reconciliation turns into
// exceptions and closes when the break is gone. A tenant that fails is logged
// and retried on the next pass. Returns the breaks found.
// ponytail: one event per tenant per pass, healthy or not (the same shape as
// the backing check); add a state table if the volume matters.
func (s *Service) SweepIntercompany(ctx context.Context) (int, error) {
	tenants, err := s.store.IntercompanyTenants(ctx)
	if err != nil {
		return 0, err
	}
	found := 0
	for _, tenantID := range tenants {
		breaks, err := s.store.CheckIntercompany(ctx, tenantID, s.now())
		if err != nil {
			if ctx.Err() != nil {
				return found, ctx.Err()
			}
			slog.Error("intercompany check failed", "tenant_id", tenantID, "error", err)
			continue
		}
		found += len(breaks)
	}
	return found, nil
}

// RunIntercompanySweeper checks immediately and then on every tick until ctx
// is done.
func (s *Service) RunIntercompanySweeper(ctx context.Context, interval time.Duration) {
	slog.Info("intercompany sweeper started", "interval", interval.String())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		n, err := s.SweepIntercompany(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("intercompany sweep failed", "error", err)
		} else if n > 0 {
			slog.Warn("ledger transfers do not eliminate", "breaks", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
