// Command qits-githost-goservice is the platform's git host in Go: bare
// repositories on a volume, served over smart HTTP by git http-backend, with
// the Java githost's routes, ref rules and push events.
//
// The same binary is git's receive hooks: `<binary> hook <name>`.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/alias"
	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/hooks"
	"qits.wohlben.eu/qits-githost-goservice/internal/maintenance"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
	"qits.wohlben.eu/qits-githost-goservice/migrations"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
)

func main() {
	if len(os.Args) > 2 && os.Args[1] == "hook" {
		os.Exit(hooks.Main(os.Args[2], os.Args[3:], os.Stdin, os.Stderr))
	}
	if upstream := alias.Upstream(nil); upstream != "" {
		if err := runAlias(upstream); err != nil {
			slog.Error(alias.Application+" stopped", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("qits-githost-goservice stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, telemetry.Options{Tokens: tokens})
	switch {
	case errors.Is(err, telemetry.ErrNoEndpoint):
		shutdown = func(context.Context) error { return nil }
	case err != nil:
		return err
	}
	defer shutdown(context.Background())
	log := telemetry.Logger("qits-githost-goservice")
	slog.SetDefault(log)

	pool, err := db.OpenFromEnv(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.Patience = cfg.DBRetryDeadline
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		return err
	}

	esCfg, err := db.ConfigFromPrefix("QITS_RESOURCE_EVENTSTREAM")
	if err != nil {
		return err
	}
	esdb, err := db.Open(ctx, esCfg)
	if err != nil {
		return err
	}
	defer esdb.Close()
	esdb.Patience = cfg.DBRetryDeadline
	if _, err := db.Migrate(ctx, esdb, eventstream.Migrations, db.MigrateOptions{}); err != nil {
		return err
	}
	bus, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            esdb,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        telemetry.Logger("eventstream"),
		// Which githost announced a push, so the sync task (qits-3140) can tell
		// the two apart.
		Publisher: Publisher,
	})
	if err != nil {
		return err
	}
	go bus.Run(ctx)

	repos, err := gitrepo.NewStore(cfg.ReposDir(), cfg.Git)
	if err != nil {
		return err
	}
	backend, err := newBackend(cfg, log)
	if err != nil {
		return err
	}
	repacker := &maintenance.Repacker{
		Store: repos, Log: log, Debounce: cfg.RepackDebounce, Interval: cfg.RepackInterval,
		Lock: repackLock(pool),
	}
	go repacker.Run(ctx)

	d := &app.Deps{
		Config:    cfg,
		Repos:     repos,
		DB:        pool,
		Names:     &names.Index{DB: pool},
		Auth:      &access.Authenticator{Verifier: auth.NewValidator()},
		Announcer: &events.Announcer{Bus: bus, Log: log, Listeners: []events.PushListener{repacker}},
		Log:       log,
	}

	// What a crash left behind: unannounced pushes, scratch directories.
	// Again every few minutes, for a push whose events could not be stored.
	server.Recover(ctx, d, cfg.StateDir())
	go every(ctx, 5*time.Minute, func() { server.Recover(ctx, d, cfg.StateDir()) })

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)
	probes.AddReadiness("repositories", func(context.Context) error {
		_, err := os.Stat(cfg.ReposDir())
		return err
	})

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.New(d, backend, &probes, api.Routes...),
		ReadHeaderTimeout: 30 * time.Second,
	}
	errs := make(chan error, 1)
	go func() { errs <- srv.ListenAndServe() }()
	log.Info("qits-githost-goservice listening", "addr", cfg.Addr, "repositories", cfg.ReposDir())
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(stopCtx)
}

// runAlias serves the variant qits-githost-goalias: githost-go.qits.<domain>
// forwarded to the main application (qits-3156, removed with qits-3168).
func runAlias(upstream string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	h, err := alias.Handler(upstream)
	if err != nil {
		return err
	}
	addr := os.Getenv("QITS_HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 30 * time.Second}
	errs := make(chan error, 1)
	go func() { errs <- srv.ListenAndServe() }()
	slog.Info(alias.Application+" listening", "addr", addr, "upstream", upstream)
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(stopCtx)
}

// repackLock is a postgres advisory lock on this service's database, which
// every process of the service shares: one repack at a time across a
// start-first deploy's two processes.
func repackLock(pool *db.Pool) func(context.Context) (func(), bool, error) {
	return func(ctx context.Context) (func(), bool, error) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return nil, false, err
		}
		var ok bool
		if err := conn.QueryRow(ctx, "select pg_try_advisory_lock(hashtext('qits-githost-goservice:repack'))").Scan(&ok); err != nil || !ok {
			conn.Release()
			return nil, false, err
		}
		return func() {
			_, _ = conn.Exec(context.Background(), "select pg_advisory_unlock(hashtext('qits-githost-goservice:repack'))")
			conn.Release()
		}, true, nil
	}
}

func every(ctx context.Context, interval time.Duration, fn func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}

// newBackend installs the hook scripts and returns the smart-HTTP backend.
func newBackend(cfg config.Config, log *slog.Logger) (*transport.Backend, error) {
	bin, err := os.Executable()
	if err != nil {
		return nil, err
	}
	git, err := exec.LookPath(cfg.Git)
	if err != nil {
		return nil, err
	}
	hooksDir := filepath.Join(cfg.StateDir(), "hooks")
	if err := hooks.Install(hooksDir); err != nil {
		return nil, err
	}
	major, minor, err := gitrepo.Version(git)
	if err != nil {
		return nil, fmt.Errorf("cannot read git's version: %w", err)
	}
	return &transport.Backend{
		PackReuse:      gitrepo.PackReuse(major, minor),
		Git:            git,
		ReposDir:       cfg.ReposDir(),
		StateDir:       cfg.StateDir(),
		HooksDir:       hooksDir,
		HookBin:        bin,
		PushToken:      cfg.PushToken,
		MaxNegotiation: cfg.MaxNegotiation,
		Log:            log,
	}, nil
}

// Publisher names this service on every event it publishes: its application
// name, fixed. qits-maintenance's go-publisher setting takes this value.
const Publisher = "qits-githost-goservice"
