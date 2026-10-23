// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Staged movements, step 1 (ADR-019): the object, its idempotent open, the
// listing and the database guards. Nothing here tags a write yet.

func newMovement(f fixture, key string) domain.Movement {
	now := time.Now().UTC()
	return domain.Movement{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, IdempotencyKey: key,
		Type: "remittance", Reference: "order-1", Status: domain.MovementOpen,
		OpenedAt: now, LastStageAt: now, Metadata: map[string]string{"corridor": "US-MX"},
	}
}

func mustOpen(t *testing.T, s *Store, m domain.Movement) domain.Movement {
	t.Helper()
	out, replayed, err := s.OpenMovement(context.Background(), m)
	if err != nil || replayed {
		t.Fatalf("open movement %q: (replayed=%v, err=%v)", m.IdempotencyKey, replayed, err)
	}
	return out
}

// tryTenant runs one statement in the tenant's RLS context as the runtime
// role, the way a bug or a hand-written script would.
func tryTenant(pool *pgxpool.Pool, tenantID uuid.UUID, sql string, args ...any) error {
	ctx := context.Background()
	return pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
}

func TestOpenMovement(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	m := newMovement(f, "open-"+uuid.NewString())
	got := mustOpen(t, s, m)
	if got.ID != m.ID || got.Status != domain.MovementOpen || got.Type != "remittance" || got.Reference != "order-1" ||
		got.Metadata["corridor"] != "US-MX" || got.ClosedAt != nil || got.FXQuoteID != nil {
		t.Fatalf("opened movement = %+v", got)
	}
	if !got.LastStageAt.Equal(got.OpenedAt) {
		t.Errorf("last_stage_at = %v, want opened_at %v", got.LastStageAt, got.OpenedAt)
	}
	read, err := s.GetMovement(ctx, f.tenantID, got.ID)
	if err != nil || read.ID != got.ID || !read.OpenedAt.Equal(got.OpenedAt) || read.Status != got.Status {
		t.Fatalf("get = (%+v, %v), want %+v", read, err, got)
	}
	if _, err := s.GetMovement(ctx, f.tenantID, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("get unknown movement: %v, want ErrNotFound", err)
	}
}

func TestOpenMovementIsIdempotent(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	key := "idem-" + uuid.NewString()

	first := mustOpen(t, s, newMovement(f, key))

	// Same key, same request (a new id and clock, as a retry would carry):
	// the movement already opened comes back.
	again, replayed, err := s.OpenMovement(ctx, newMovement(f, key))
	if err != nil || !replayed || again.ID != first.ID || !again.OpenedAt.Equal(first.OpenedAt) {
		t.Fatalf("replay = (%+v, replayed=%v, %v), want the first movement %s", again, replayed, err, first.ID)
	}

	// Same key, another request: a conflict, whichever field differs.
	for name, mutate := range map[string]func(*domain.Movement){
		"type":        func(m *domain.Movement) { m.Type = "payroll_run" },
		"reference":   func(m *domain.Movement) { m.Reference = "order-2" },
		"metadata":    func(m *domain.Movement) { m.Metadata = map[string]string{"corridor": "US-CO"} },
		"no metadata": func(m *domain.Movement) { m.Metadata = nil },
		"quote":       func(m *domain.Movement) { q := uuid.New(); m.FXQuoteID = &q },
	} {
		other := newMovement(f, key)
		mutate(&other)
		if _, _, err := s.OpenMovement(ctx, other); !errors.Is(err, app.ErrIdempotencyConflict) {
			t.Errorf("%s changed: %v, want ErrIdempotencyConflict", name, err)
		}
	}

	// The key is the tenant's: another tenant opens its own under it.
	g := newFixture(t, s)
	if other := mustOpen(t, s, newMovement(g, key)); other.ID == first.ID {
		t.Error("two tenants share a movement through the same key")
	}

	var n int
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM movements`).Scan(&n)
	}); err != nil || n != 1 {
		t.Errorf("movements of the tenant = %d (%v), want 1", n, err)
	}
}

func TestOpenMovementConcurrentSameKey(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	key := "race-" + uuid.NewString()

	const workers = 8
	var wg sync.WaitGroup
	type result struct {
		m        domain.Movement
		replayed bool
		err      error
	}
	results := make([]result, workers)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, replayed, err := s.OpenMovement(ctx, newMovement(f, key))
			results[i] = result{m, replayed, err}
		}()
	}
	wg.Wait()

	created := 0
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("worker %d: %v", i, r.err)
		}
		if !r.replayed {
			created++
		}
		if r.m.ID != results[0].m.ID {
			t.Errorf("worker %d got movement %s, worker 0 got %s", i, r.m.ID, results[0].m.ID)
		}
	}
	if created != 1 {
		t.Errorf("%d requests created a movement, want exactly 1", created)
	}
	var n int
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM movements WHERE idempotency_key = $1`, key).Scan(&n)
	}); err != nil || n != 1 {
		t.Errorf("rows under the key = %d (%v), want 1", n, err)
	}
}

func TestOpenMovementRefusals(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	other := newFixture(t, s) // another tenant, with its own ledger and quote
	ctx := context.Background()
	svc := app.NewService(s)

	t.Run("a ledger that is not the tenant's", func(t *testing.T) {
		for name, ledgerID := range map[string]uuid.UUID{"unknown": uuid.New(), "another tenant's": other.ledger.ID} {
			m := newMovement(f, "refuse-"+uuid.NewString())
			m.LedgerID = ledgerID
			if _, _, err := s.OpenMovement(ctx, m); !errors.Is(err, app.ErrNotFound) {
				t.Errorf("%s ledger: %v, want ErrNotFound", name, err)
			}
		}
	})

	t.Run("a quote that is not the tenant's", func(t *testing.T) {
		theirs, err := svc.CreateFXQuote(ctx, other.tenantID, app.CreateFXQuoteInput{
			BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213", Source: "test", ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatalf("create quote: %v", err)
		}
		for name, id := range map[string]uuid.UUID{"unknown": uuid.New(), "another tenant's": theirs.ID} {
			m := newMovement(f, "refuse-"+uuid.NewString())
			m.FXQuoteID = &id
			if _, _, err := s.OpenMovement(ctx, m); !errors.Is(err, app.ErrNotFound) {
				t.Errorf("%s quote: %v, want ErrNotFound", name, err)
			}
		}
	})

	t.Run("a quote of the tenant is kept", func(t *testing.T) {
		q, err := svc.CreateFXQuote(ctx, f.tenantID, app.CreateFXQuoteInput{
			BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213", Source: "test", ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatalf("create quote: %v", err)
		}
		m := newMovement(f, "quote-"+uuid.NewString())
		m.FXQuoteID = &q.ID
		got := mustOpen(t, s, m)
		if got.FXQuoteID == nil || *got.FXQuoteID != q.ID {
			t.Errorf("fx_quote_id = %v, want %s", got.FXQuoteID, q.ID)
		}
	})

	t.Run("metadata outside the ledger's allowlist", func(t *testing.T) {
		g := newFixture(t, s)
		if _, err := s.SetMetadataPolicy(ctx, g.tenantID, g.ledger.ID, domain.MetadataPolicy{TransactionKeys: []string{"corridor"}}); err != nil {
			t.Fatalf("set policy: %v", err)
		}
		bad := newMovement(g, "md-"+uuid.NewString())
		bad.Metadata = map[string]string{"corridor": "US-MX", "service": "remittance"}
		if _, _, err := s.OpenMovement(ctx, bad); !errors.Is(err, domain.ErrMetadataKeyNotAllowed) {
			t.Errorf("key outside the allowlist: %v, want ErrMetadataKeyNotAllowed", err)
		}
		ok := newMovement(g, "md-"+uuid.NewString())
		mustOpen(t, s, ok)
	})
}

func TestListMovements(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	sub := newLedgerFixture(t, s, f.tenantID, "movements-sub")
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second).Add(-10 * 24 * time.Hour)

	open := func(fx fixture, key, typ, ref string, ageDays int) domain.Movement {
		m := newMovement(fx, key)
		m.Type, m.Reference = typ, ref
		m.OpenedAt = base.Add(time.Duration(ageDays) * 24 * time.Hour)
		m.LastStageAt = m.OpenedAt
		return mustOpen(t, s, m)
	}
	// Oldest to newest: d0..d5.
	d0 := open(f, "l-0", "remittance", "order-1", 0)
	d1 := open(f, "l-1", "remittance", "order-2", 1)
	d2 := open(f, "l-2", "payroll_run", "run-9", 2)
	d3 := open(sub, "l-3", "remittance", "order-1", 3)
	d4 := open(f, "l-4", "remittance", "order-3", 4)
	d5 := open(f, "l-5", "payroll_run", "run-10", 5)
	// Move some along: d1 captured (still going), d2 completed, d4 failed.
	for id, set := range map[uuid.UUID]string{
		d1.ID: `status = 'captured'`,
		d2.ID: `status = 'completed', closed_at = now()`,
		d4.ID: `status = 'failed', closed_at = now()`,
	} {
		if err := tryTenant(s.pool, f.tenantID, `UPDATE movements SET `+set+`, last_stage_at = now() WHERE id = $1`, id); err != nil {
			t.Fatalf("move %s: %v", id, err)
		}
	}

	ids := func(ms []domain.Movement) []uuid.UUID {
		out := make([]uuid.UUID, len(ms))
		for i, m := range ms {
			out[i] = m.ID
		}
		return out
	}
	same := func(got []domain.Movement, want ...domain.Movement) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i].ID != want[i].ID {
				return false
			}
		}
		return true
	}
	page := app.Page{Limit: 50}
	cases := []struct {
		name   string
		filter app.MovementFilter
		want   []domain.Movement // newest first
	}{
		{"no filter", app.MovementFilter{}, []domain.Movement{d5, d4, d3, d2, d1, d0}},
		{"one ledger", app.MovementFilter{LedgerID: &sub.ledger.ID}, []domain.Movement{d3}},
		{"type", app.MovementFilter{Type: "payroll_run"}, []domain.Movement{d5, d2}},
		{"reference", app.MovementFilter{Reference: "order-1"}, []domain.Movement{d3, d0}},
		{"not terminal", app.MovementFilter{Statuses: domain.NonTerminalMovementStatuses()}, []domain.Movement{d5, d3, d1, d0}},
		{"one status", app.MovementFilter{Statuses: []domain.MovementStatus{domain.MovementCaptured}}, []domain.Movement{d1}},
		{"two statuses", app.MovementFilter{Statuses: []domain.MovementStatus{domain.MovementCompleted, domain.MovementFailed}}, []domain.Movement{d4, d2}},
		{"opened before (exclusive)", app.MovementFilter{OpenedBefore: &d2.OpenedAt}, []domain.Movement{d1, d0}},
		{"opened after (exclusive)", app.MovementFilter{OpenedAfter: &d3.OpenedAt}, []domain.Movement{d5, d4}},
		{"stale and going", app.MovementFilter{Statuses: domain.NonTerminalMovementStatuses(), OpenedBefore: &d3.OpenedAt}, []domain.Movement{d1, d0}},
		{"nothing matches", app.MovementFilter{Type: "remittance", Reference: "run-9"}, nil},
	}
	for _, tc := range cases {
		got, err := s.ListMovements(ctx, f.tenantID, tc.filter, page)
		if err != nil || !same(got, tc.want...) {
			t.Errorf("%s: got %v (%v), want %v", tc.name, ids(got), err, ids(tc.want))
		}
	}

	// Keyset paging walks the whole set once, newest first.
	var walked []domain.Movement
	var cursor app.Page
	for pages := 0; pages < 10; pages++ {
		cursor.Limit = 2
		got, err := s.ListMovements(ctx, f.tenantID, app.MovementFilter{}, cursor)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		if len(got) == 0 {
			break
		}
		walked = append(walked, got...)
		last := got[len(got)-1]
		cursor.Cursor.CreatedAt, cursor.Cursor.ID = last.OpenedAt, last.ID
	}
	if !same(walked, d5, d4, d3, d2, d1, d0) {
		t.Errorf("paging walked %v, want d5..d0", ids(walked))
	}
}

func TestMovementsAreTenantScoped(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	mine := mustOpen(t, s, newMovement(f, "rls-"+uuid.NewString()))

	intruder := uuid.New()
	if _, err := s.GetMovement(ctx, intruder, mine.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("get from another tenant: %v, want ErrNotFound", err)
	}
	if got, err := s.ListMovements(ctx, intruder, app.MovementFilter{LedgerID: &f.ledger.ID}, app.Page{Limit: 50}); err != nil || len(got) != 0 {
		t.Errorf("list from another tenant = %d rows (%v), want none", len(got), err)
	}
	// And a write can not land in a row of another tenant even by SQL: the
	// policy hides it.
	if err := tryTenant(s.pool, intruder, `UPDATE movements SET last_stage_at = now() WHERE id = $1`, mine.ID); err != nil {
		t.Fatalf("update through RLS: %v", err)
	}
	read, err := s.GetMovement(ctx, f.tenantID, mine.ID)
	if err != nil || !read.LastStageAt.Equal(mine.LastStageAt) {
		t.Errorf("another tenant moved last_stage_at: %v (%v)", read.LastStageAt, err)
	}
	if err := tryTenant(s.pool, intruder, `
		INSERT INTO movements (id, tenant_id, ledger_id, idempotency_key, request_hash, type)
		VALUES ($1, $2, $3, 'x', '\x00', 'remittance')`, uuid.New(), f.tenantID, f.ledger.ID); err == nil {
		t.Error("a tenant inserted a movement as another tenant")
	}
}

func TestMovementGuards(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	other := newLedgerFixture(t, s, f.tenantID, "guards-other")
	m := mustOpen(t, s, newMovement(f, "guard-"+uuid.NewString()))

	// A terminal row to try to reopen.
	done := mustOpen(t, s, newMovement(f, "guard-"+uuid.NewString()))
	if err := tryTenant(pool, f.tenantID, `UPDATE movements SET status = 'completed', closed_at = now() WHERE id = $1`, done.ID); err != nil {
		t.Fatalf("complete: %v", err)
	}

	// The lifecycle columns move; nothing else does, and nothing is deleted.
	for _, ok := range []string{
		`UPDATE movements SET status = 'authorized', last_stage_at = now() WHERE id = $1`,
		`UPDATE movements SET status = 'failed', closed_at = now(), transit_residual = '[{"asset": "USD", "amount": "5"}]' WHERE id = $1`,
	} {
		if err := tryTenant(pool, f.tenantID, ok, m.ID); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	// "No residual" is NULL, never an empty list or another shape (0033).
	for _, bad := range []string{`'[]'`, `'{"USD": 5}'`} {
		if err := tryTenant(pool, f.tenantID, `UPDATE movements SET transit_residual = `+bad+` WHERE id = $1`, m.ID); err == nil {
			t.Errorf("transit_residual = %s was accepted", bad)
		}
	}
	m2 := mustOpen(t, s, newMovement(f, "guard-"+uuid.NewString()))
	quote, err := app.NewService(s).CreateFXQuote(context.Background(), f.tenantID, app.CreateFXQuoteInput{
		BaseAsset: "USD", QuoteAsset: "EUR", Rate: "0.9213", Source: "test", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatalf("create quote: %v", err)
	}
	attempts := map[string]string{
		"change type":          `UPDATE movements SET type = 'payroll_run' WHERE id = $1`,
		"change reference":     `UPDATE movements SET reference = 'other' WHERE id = $1`,
		"change metadata":      `UPDATE movements SET metadata = '{}' WHERE id = $1`,
		"change opened_at":     `UPDATE movements SET opened_at = now() - interval '1 day' WHERE id = $1`,
		"change key":           `UPDATE movements SET idempotency_key = 'other' WHERE id = $1`,
		"change ledger":        `UPDATE movements SET ledger_id = '` + other.ledger.ID.String() + `' WHERE id = $1`,
		"change quote":         `UPDATE movements SET fx_quote_id = '` + quote.ID.String() + `' WHERE id = $1`,
		"delete":               `DELETE FROM movements WHERE id = $1`,
		"unknown status":       `UPDATE movements SET status = 'paused' WHERE id = $1`,
		"close, not terminal":  `UPDATE movements SET closed_at = now() WHERE id = $1`,
		"terminal, not closed": `UPDATE movements SET status = 'completed' WHERE id = $1`,
		"residual while open":  `UPDATE movements SET transit_residual = '{}' WHERE id = $1`,
	}
	for name, sql := range attempts {
		if err := tryTenant(pool, f.tenantID, sql, m2.ID); err == nil {
			t.Errorf("%s: the database accepted it", name)
		}
	}
	for name, sql := range map[string]string{
		"reopen":         `UPDATE movements SET status = 'open', closed_at = NULL WHERE id = $1`,
		"change ending":  `UPDATE movements SET status = 'failed' WHERE id = $1`,
		"move closed_at": `UPDATE movements SET closed_at = now() + interval '1 hour' WHERE id = $1`,
	} {
		if err := tryTenant(pool, f.tenantID, sql, done.ID); err == nil {
			t.Errorf("%s: a terminal movement changed", name)
		}
	}
	// The maintenance switch is the purge's, not the runtime role's.
	if err := pgxutil.WithTenantTx(context.Background(), pool, f.tenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(context.Background(), `SET LOCAL ledger.allow_maintenance = '1'`); err != nil {
			return err
		}
		_, err := tx.Exec(context.Background(), `DELETE FROM movements WHERE id = $1`, m2.ID)
		return err
	}); err == nil {
		t.Error("the runtime role deleted a movement through ledger.allow_maintenance")
	}

	// A return belongs to the ledger of the movement it returns.
	insertChild := func(ledgerID uuid.UUID) error {
		return tryTenant(pool, f.tenantID, `
			INSERT INTO movements (id, tenant_id, ledger_id, idempotency_key, request_hash, type, parent_movement_id)
			VALUES ($1, $2, $3, $4, '\x00', 'return', $5)`,
			uuid.New(), f.tenantID, ledgerID, "child-"+uuid.NewString(), m2.ID)
	}
	if err := insertChild(f.ledger.ID); err != nil {
		t.Errorf("a return in the same ledger: %v", err)
	}
	if err := insertChild(other.ledger.ID); err == nil {
		t.Error("a return in another ledger than its parent's was accepted")
	}
}

func TestTransitAccount(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()

	transit, err := s.CreateAccount(ctx, domain.Account{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: "liabilities:transit",
		Path: "liabilities:transit", Type: domain.AccountLiability, NormalBalance: domain.NormalCredit,
		Status: domain.AccountActive, Transit: true, CreatedAt: time.Now().UTC(),
	})
	if err != nil || !transit.Transit {
		t.Fatalf("create transit account = (%+v, %v)", transit, err)
	}
	read, err := s.GetAccount(ctx, f.tenantID, transit.ID)
	if err != nil || !read.Transit {
		t.Errorf("get transit account = (%+v, %v)", read, err)
	}
	if f.cash.Transit {
		t.Error("an ordinary account is a transit account")
	}
	if got, err := s.GetAccount(ctx, f.tenantID, f.cash.ID); err != nil || got.Transit {
		t.Errorf("ordinary account reads transit=%v (%v)", got.Transit, err)
	}

	// Never changed, in either direction, by anyone the runtime role is.
	for name, id := range map[string]uuid.UUID{"unmark": transit.ID, "mark": f.cash.ID} {
		flip := `UPDATE accounts SET transit = NOT transit WHERE id = $1`
		if err := tryTenant(pool, f.tenantID, flip, id); err == nil {
			t.Errorf("%s: transit was flipped", name)
		}
		if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL ledger.allow_maintenance = '1'`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, flip, id)
			return err
		}); err == nil {
			t.Errorf("%s: the runtime role flipped transit through ledger.allow_maintenance", name)
		}
	}
	// The other controls of the account still change.
	frozen := domain.AccountFrozen
	if _, err := s.UpdateAccount(ctx, f.tenantID, transit.ID, domain.AccountUpdate{Status: &frozen}, time.Now().UTC()); err != nil {
		t.Errorf("freeze a transit account: %v", err)
	}
}
