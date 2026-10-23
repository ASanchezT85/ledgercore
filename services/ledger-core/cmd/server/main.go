// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Command server runs the ledger-core service: the double-entry transactional
// engine of LedgerCore. See README.md for configuration and endpoints.
// `server rebuild-balances`, `server verify-chain`, `server anchor-heads` and
// `server audit-log` are operator tools run instead of the server (see
// subcommands).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/obs"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/adapters/http"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/adapters/natsconsumer"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/adapters/outbox"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/adapters/postgres"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
)

const (
	serviceName   = "ledger-core"
	serviceSchema = "ledger"
	defaultAddr   = ":8081"
)

type config struct {
	HTTPAddr     string
	DatabaseURL  string
	NATSURL      string
	JWKSURL      string
	AuthDisabled bool
	AutoMigrate  bool
	Env          string // LEDGERCORE_ENV: dev (default) or sandbox-public
	// HoldSweepInterval: how often expired holds are swept (ADR-016).
	HoldSweepInterval time.Duration
	// BackingCheckInterval: how often every ledger with provider accounts is
	// checked for unbacked customer funds (ADR-020).
	BackingCheckInterval time.Duration
	// StaleSweepInterval: how often open movements are checked against their
	// ledger's stale_movement_after (ADR-019 §8).
	StaleSweepInterval time.Duration
	// IntercompanyCheckInterval: how often every tenant's ledger transfers are
	// checked for due accounts that do not eliminate (ADR-015).
	IntercompanyCheckInterval time.Duration
}

func loadConfig() (config, error) {
	cfg := config{
		HTTPAddr:     getenv("LEDGERCORE_HTTP_ADDR", defaultAddr),
		DatabaseURL:  os.Getenv("LEDGERCORE_DATABASE_URL"),
		NATSURL:      os.Getenv("LEDGERCORE_NATS_URL"),
		JWKSURL:      getenv("LEDGERCORE_JWKS_URL", "http://localhost:8082/.well-known/jwks.json"),
		AuthDisabled: os.Getenv("LEDGERCORE_AUTH_DISABLED") == "true",
		AutoMigrate:  os.Getenv("LEDGERCORE_AUTO_MIGRATE") == "true",
		Env:          getenv("LEDGERCORE_ENV", "dev"),
	}
	if cfg.DatabaseURL == "" {
		return config{}, errors.New("LEDGERCORE_DATABASE_URL is required")
	}
	cfg.HoldSweepInterval = time.Minute
	if v := os.Getenv("LEDGERCORE_HOLD_SWEEP_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return config{}, fmt.Errorf("LEDGERCORE_HOLD_SWEEP_INTERVAL must be a positive duration (e.g. 1m), got %q", v)
		}
		cfg.HoldSweepInterval = d
	}
	cfg.BackingCheckInterval = 5 * time.Minute
	if v := os.Getenv("LEDGERCORE_BACKING_CHECK_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return config{}, fmt.Errorf("LEDGERCORE_BACKING_CHECK_INTERVAL must be a positive duration (e.g. 5m), got %q", v)
		}
		cfg.BackingCheckInterval = d
	}
	cfg.IntercompanyCheckInterval = 10 * time.Minute
	if v := os.Getenv("LEDGERCORE_INTERCOMPANY_CHECK_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return config{}, fmt.Errorf("LEDGERCORE_INTERCOMPANY_CHECK_INTERVAL must be a positive duration (e.g. 10m), got %q", v)
		}
		cfg.IntercompanyCheckInterval = d
	}
	cfg.StaleSweepInterval = 5 * time.Minute
	if v := os.Getenv("LEDGERCORE_STALE_SWEEP_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return config{}, fmt.Errorf("LEDGERCORE_STALE_SWEEP_INTERVAL must be a positive duration (e.g. 5m), got %q", v)
		}
		cfg.StaleSweepInterval = d
	}
	// Fail closed on public sandbox deployments: disabled auth must never
	// reach an internet-facing environment.
	if cfg.Env == "sandbox-public" && cfg.AuthDisabled {
		return config{}, errors.New("refusing to start: LEDGERCORE_AUTH_DISABLED=true is forbidden when LEDGERCORE_ENV=sandbox-public")
	}
	return cfg, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// subcommands are the operator tools run inside the container instead of the
// server: `/ledger-core <name> -flags...`.
var subcommands = map[string]func(context.Context, []string, io.Writer) error{
	"rebuild-balances": rebuildBalances,              // rebuild.go
	"verify-chain":     verifyChain,                  // chain.go
	"anchor-heads":     anchorHeads,                  // chain.go
	"audit-log":        auditCommand("audit-log"),    // libs/go/audit
	"audit-verify":     auditCommand("audit-verify"), // libs/go/audit
	"audit-heads":      auditCommand("audit-heads"),  // libs/go/audit
}

func auditCommand(name string) func(context.Context, []string, io.Writer) error {
	return func(ctx context.Context, args []string, w io.Writer) error {
		return audit.RunCommand(ctx, name, args, serviceSchema, "ledger-core", w)
	}
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if len(os.Args) > 1 {
		if cmd, ok := subcommands[os.Args[1]]; ok {
			if err := cmd(context.Background(), os.Args[2:], os.Stdout); err != nil {
				slog.Error(os.Args[1], "error", err)
				os.Exit(1)
			}
			return
		}
	}
	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	shutdownObs, err := obs.Setup(ctx, serviceName)
	if err != nil {
		return fmt.Errorf("observability setup: %w", err)
	}
	defer shutdownObs()

	pool, err := pgxutil.NewPool(ctx, cfg.DatabaseURL, serviceSchema)
	if err != nil {
		return err
	}
	defer pool.Close()

	if cfg.AutoMigrate {
		slog.Info("applying migrations", "schema", serviceSchema)
		if err := postgres.Migrate(ctx, pool); err != nil {
			return err
		}
	}

	store := postgres.NewStore(pool)
	svc := app.NewService(store)
	go svc.RunHoldSweeper(ctx, cfg.HoldSweepInterval)
	go svc.RunBackingSweeper(ctx, cfg.BackingCheckInterval)
	go svc.RunIntercompanySweeper(ctx, cfg.IntercompanyCheckInterval)
	go svc.RunStaleSweeper(ctx, cfg.StaleSweepInterval)

	// Outbox poller: only when NATS is configured. Without it the service
	// still works; events accumulate in the outbox until a poller drains them.
	if cfg.NATSURL != "" {
		nc, err := nats.Connect(cfg.NATSURL,
			nats.Name(serviceName),
			nats.MaxReconnects(-1),
			nats.ReconnectWait(2*time.Second),
		)
		if err != nil {
			return fmt.Errorf("connect to NATS at %s: %w", cfg.NATSURL, err)
		}
		defer nc.Drain() //nolint:errcheck // best-effort flush on shutdown
		publisher, err := events.NewNATSPublisher(nc)
		if err != nil {
			return err
		}
		go outbox.NewPoller(pool, publisher, outbox.DefaultInterval).Run(ctx)

		// Sandbox TTL: purge this schema when identity announces an
		// expired tenant.
		purgeSub, err := natsconsumer.StartPurgeConsumer(ctx, nc, pool)
		if err != nil {
			return err
		}
		defer purgeSub.Unsubscribe() //nolint:errcheck // best-effort on shutdown
	} else {
		slog.Info("LEDGERCORE_NATS_URL is empty; outbox poller disabled, events stay in the outbox table")
	}

	handler := httpapi.NewRouter(svc, pool.Ping, cfg.JWKSURL, cfg.AuthDisabled)
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           obs.HTTP(handler, serviceName),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	slog.Info("ledger-core listening",
		"addr", cfg.HTTPAddr,
		"auth_disabled", cfg.AuthDisabled,
		"auto_migrate", cfg.AutoMigrate,
	)

	select {
	case <-ctx.Done():
		slog.Info("shutdown signal received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("http shutdown: %w", err)
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
