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
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/follow"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/hooks"
	"qits.wohlben.eu/qits-githost-goservice/internal/maintenance"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/signin"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
	"qits.wohlben.eu/qits-githost-goservice/migrations"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
)

func main() { os.Exit(start(os.Args, os.Stdin, os.Stderr)) }

// start runs the binary with args and returns its exit code: a git hook
// when args name one, else the service until SIGINT or SIGTERM.
func start(args []string, stdin io.Reader, stderr io.Writer) int {
	if len(args) > 2 && args[1] == "hook" {
		return hooks.Main(args[2], args[3:], stdin, stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, nil)
	stop()
	if err != nil {
		slog.Error("qits-githost-goservice stopped", "error", err)
		return 1
	}
	return 0
}

// run serves until ctx ends, configured from the environment. listening,
// when set, is told the address the server listens on.
func run(ctx context.Context, listening func(net.Addr)) error {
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
	// The follow of qits-projects' repository rows (qits-3384), off unless
	// QITS_GITHOST_FOLLOW_ENABLED=true. Its listener exists only when it runs.
	var follower *follow.Follower
	var listeners []eventstream.Listener
	if cfg.Follow.Enabled {
		follower = &follow.Follower{
			Source:   &follow.ProjectsClient{URL: cfg.Follow.ProjectsURL, HTTP: httpx.NewClient(tokens)},
			Rows:     &repositories.Rows{DB: pool, PublicURL: cfg.PublicURL},
			Interval: cfg.Follow.Interval,
			Log:      log,
		}
		listeners = append(listeners, follower.Listener())
		if err := follow.Metrics(follower); err != nil {
			return err
		}
	}

	bus, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            esdb,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        telemetry.Logger("eventstream"),
		Publisher:     Publisher,
		Listeners:     listeners,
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

	// The backups to the twins on the outside forge (qits-3386), idle
	// while the follow runs: qits-projects backs up until the cutover.
	fg := &forge.Git{Bin: cfg.Git, Credentials: cfg.CredentialsFile()}
	if err := fg.Prepare(); err != nil {
		return err
	}
	backups := &backup.Service{
		Rows: &repositories.Rows{DB: pool, PublicURL: cfg.PublicURL}, Repos: repos, Git: fg,
		Enabled: cfg.Backup.Enabled, Paused: func() bool { return cfg.Follow.Enabled },
		Debounce: cfg.Backup.Debounce, Log: log,
	}
	go backups.Run(ctx, cfg.Backup.Interval)
	sessions := &signin.Sessions{Rows: backups.Rows, Repos: repos, Git: fg, Linger: cfg.Backup.SignInLinger, Log: log}
	defer sessions.Close()

	d := &app.Deps{
		Config:    cfg,
		Repos:     repos,
		DB:        pool,
		Names:     &names.Index{DB: pool},
		Auth:      &access.Authenticator{Verifier: auth.NewValidator()},
		Announcer: &events.Announcer{Bus: bus, Log: log, Listeners: []events.PushListener{repacker, backups}},
		Follow:    follower,
		Forge:     fg,
		Backups:   backups,
		SignIn:    sessions,
		Log:       log,
	}
	if follower != nil {
		go follower.Run(ctx)
	}

	// What a crash left behind: unannounced pushes, scratch directories.
	// Again every few minutes, for a push whose events could not be stored.
	server.Recover(ctx, d, cfg.StateDir())
	go every(ctx, recoverInterval, func() { server.Recover(ctx, d, cfg.StateDir()) })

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
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	errs := make(chan error, 1)
	go func() { errs <- srv.Serve(ln) }()
	log.Info("qits-githost-goservice listening", "addr", cfg.Addr, "repositories", cfg.ReposDir())
	if listening != nil {
		listening(ln.Addr())
	}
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

// recoverInterval is how often the leftovers of crashed pushes are looked
// for again.
var recoverInterval = 5 * time.Minute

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
// name, fixed.
const Publisher = "qits-githost-goservice"
