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
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	internalcert "qits.wohlben.eu/qits-githost-goservice/internal/certificate"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/hooks"
	"qits.wohlben.eu/qits-githost-goservice/internal/ingress"
	"qits.wohlben.eu/qits-githost-goservice/internal/maintenance"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/public"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/signin"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
	"qits.wohlben.eu/qits-githost-goservice/migrations"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/publicclaim"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
	"qits.wohlben.eu/qits-integrations-golib/trust"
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
		// To stderr: the default logger only exports, and run's end shut its
		// exporter down.
		slog.New(slog.NewTextHandler(stderr, nil)).Error("qits-githost-goservice stopped", "error", err)
		return 1
	}
	return 0
}

// run serves until ctx ends, configured from the environment. listening,
// when set, is told the addresses the server listens on: plain, and TLS (nil
// without a certificate).
func run(ctx context.Context, listening func(plain, secure net.Addr)) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	certificate, err := certificateFromEnv(cfg, tokens)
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
	repos, err := gitrepo.NewStore(cfg.ReposDir(), cfg.Git)
	if err != nil {
		return err
	}
	rows := &repositories.Rows{DB: pool, PublicURL: cfg.PublicURL}
	if err := checkStorage(ctx, rows, repos, log); err != nil {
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
	peerHTTP := httpx.NewClient(tokens)
	var listeners []eventstream.Listener
	if certificate != nil {
		listeners = append(listeners, internalcert.Listener(certificate))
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

	validator := auth.NewValidator()
	backend, err := newBackend(cfg, log)
	if err != nil {
		return err
	}
	repacker := &maintenance.Repacker{
		Store: repos, Log: log, Debounce: cfg.RepackDebounce, Interval: cfg.RepackInterval,
		Lock: repackLock(pool),
	}
	go repacker.Run(ctx)

	// The backups to the twins on the outside forge (qits-3386).
	var egressResolver *forge.EgressResolver
	var egressConfig *forge.EgressConfig
	if cfg.EgressURL != "" {
		egressResolver = &forge.EgressResolver{
			BaseURL: cfg.EgressURL,
			DB:      pool,
			Repos:   repos,
			Log:     log,
		}
		if tokens != nil {
			egressConfig = &forge.EgressConfig{
				BaseURL: cfg.EgressURL,
				Token:   tokens.Token,
				Resolve: egressResolver.Resolve,
			}
		}
	}
	fg := &forge.Git{Bin: cfg.Git, Credentials: cfg.CredentialsFile(), Egress: egressConfig}
	if err := fg.Prepare(); err != nil {
		return err
	}
	backups := &backup.Service{
		Rows: rows, Repos: repos, Git: fg,
		Enabled: cfg.Backup.Enabled, Debounce: cfg.Backup.Debounce, Log: log,
	}
	go backups.Run(ctx, cfg.Backup.Interval)
	sessions := &signin.Sessions{Rows: backups.Rows, Repos: repos, Git: fg, Linger: cfg.Backup.SignInLinger, Log: log}
	defer sessions.Close()

	index := &names.Index{DB: pool}
	d := &app.Deps{
		Config:    cfg,
		Repos:     repos,
		DB:        pool,
		Names:     index,
		Auth:      &access.Authenticator{Verifier: validator},
		Announcer: &events.Announcer{Bus: bus, Log: log, Slugs: index, Listeners: []events.PushListener{repacker, backups}},
		Forge:     fg,
		Egress:    egressResolver,
		Backups:   backups,
		SignIn:    sessions,
		PeerHTTP:  peerHTTP,
		Log:       log,
	}
	d.Auth.Reach = d.Reaches
	d.Auth.Resolve = d.ResolveRepository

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
	if certificate != nil {
		probes.AddReadiness("public-certificate", func(context.Context) error {
			if !certificate.Ready() {
				return errors.New("no public certificate yet")
			}
			return nil
		})
	}

	handler := ingress.Wrap(server.New(d, backend, &probes, api.Routes...), ingressOptions(cfg, certificate, validator, tokens, log))
	plain, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	opts := tlsserve.Options{
		PlainListener: plain,
		Log:           log,
		// The drain the service had before tlsserve: 30 s for running
		// clones and pushes.
		Linger: 30 * time.Second,
		// Without a certificate the service stops as it did before: no
		// delay. With one, tlsserve's 5 s, so pooled clients move on.
		ShutdownDelay: -1,
	}
	var secure net.Addr
	if certificate != nil {
		tl, err := net.Listen("tcp", cfg.TLSAddr)
		if err != nil {
			plain.Close()
			return err
		}
		opts.Source, opts.TLSListener, opts.ShutdownDelay, secure = certificate, tl, 0, tl.Addr()
	}
	log.Info("qits-githost-goservice listening", "addr", plain.Addr().String(), "tls", secure != nil,
		"gate", certificate != nil && cfg.Ingress.Gate, "repositories", cfg.ReposDir())
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	// The registrations at the two public hosts (qits-3758, qits-5008), beside
	// the service's own server and never in its way. They release and drain
	// when ctx ends, alongside the server's own drain, or when the server
	// fails.
	claimCtx, stopClaim := context.WithCancel(ctx)
	claimed := startPublicClaim(claimCtx, cfg, tokens, log)
	err = tlsserve.Serve(ctx, handler, opts)
	stopClaim()
	awaitPublicClaim(claimed, publicClaimWait, log)
	return err
}

// checkStorage refuses the start when the database has repository rows and
// none of them can be opened on disk: the storage volume is missing, empty or
// another one, and every repository would answer 404 no-such-repository,
// which consumers act on (qits-4759). One that opens is enough, and the check
// stops there. A directory that cannot be read (gitrepo.ErrUnreadable) does
// not count as one: only a repository that opens proves the storage.
func checkStorage(ctx context.Context, rows *repositories.Rows, repos *gitrepo.Store, log *slog.Logger) error {
	list, err := rows.List(ctx)
	if err != nil {
		return fmt.Errorf("cannot read the repository rows: %w", err)
	}
	if len(list) == 0 {
		return nil
	}
	unreadable := 0
	var cause error
	for _, row := range list {
		there, err := repos.Exists(row.ID)
		if there {
			return nil
		}
		if err != nil {
			unreadable++
			if cause == nil {
				cause = err
			}
		}
	}
	attrs := []any{"storage", repos.Root, "rows", len(list), "unreadable", unreadable}
	err = fmt.Errorf("none of the %d repositories in the database can be opened in the storage %s (%d cannot be read); is its volume mounted? See README.md, \"Start without the repositories\"",
		len(list), repos.Root, unreadable)
	if cause != nil {
		attrs = append(attrs, "error", cause)
		err = fmt.Errorf("%w: %w", err, cause)
	}
	log.Error("not starting: no repository of the database can be opened in the storage", attrs...)
	return err
}

// publicClaimWait bounds the wait for both registrations' release and drain on
// shutdown: publicclaim's ReleaseGrace (1 s) and DrainTimeout (20 s), and
// some slack. The task's stop grace period (deployments.yml, default 30 s)
// is longer.
var publicClaimWait = 25 * time.Second

// publicMaxStreams caps the requests served at once for the public ingress,
// as many as it forwards to one application. Each can hold 256 KiB of unread
// body, in the memory that git needs (deployments.yml, memory).
const publicMaxStreams = 32

// publicOptions changes the options of a public registration; tests point it
// at their own servers.
var publicOptions = func(string, *publicclaim.Options) {}

// startPublicClaim registers public.Handler with the workload certificate at
// both public hosts until ctx ends: public.Prefix at qits-public (qits-3758)
// and public.Ping at the public ingress (qits-5008). Each has its switch
// (QITS_PUBLIC_CLAIM_ENABLED, QITS_PUBLIC_INGRESS_ENABLED) and needs its
// address (QITS_DOMAIN; the deployer's QITS_PUBLIC_ENDPOINT_HOST). With
// neither it returns nil. They share only the certificate, and a failure only
// logs: the git host serves without them. The channel closes when both have
// released and drained.
func startPublicClaim(ctx context.Context, cfg config.Config, tokens trust.TokenSource, log *slog.Logger) <-chan struct{} {
	type registration struct {
		at    string
		serve func(context.Context, publicclaim.Options) error
		opts  publicclaim.Options
	}
	var all []registration
	switch {
	case !cfg.PublicClaim:
		log.Info("the public claim is off (QITS_PUBLIC_CLAIM_ENABLED=false)")
	case publicclaim.DefaultAddress() == "":
		log.Info("no public claim: no public address (QITS_DOMAIN)")
	default:
		all = append(all, registration{"qits-public", publicclaim.Serve,
			publicclaim.Options{Prefixes: []string{public.Prefix}}})
	}
	switch {
	case !cfg.PublicIngress:
		log.Info("the registration at the public ingress is off (QITS_PUBLIC_INGRESS_ENABLED=false)")
	case os.Getenv(publicclaim.EnvEndpointHost) == "":
		log.Info("no registration at the public ingress: the deployer named no public host", "variable", publicclaim.EnvEndpointHost)
	default:
		all = append(all, registration{"public-ingress", publicclaim.ServeIngress,
			publicclaim.Options{Prefixes: []string{public.Ping}, MaxStreams: publicMaxStreams}})
	}
	if len(all) == 0 {
		return nil
	}
	workload := &trust.Workload{URL: trust.WorkloadURL(), Tokens: tokens}
	go workload.Run(ctx)
	var running sync.WaitGroup
	for _, r := range all {
		r.opts.Handler, r.opts.Workload, r.opts.Log = public.Handler(), workload, log
		publicOptions(r.at, &r.opts)
		running.Go(func() {
			if err := r.serve(ctx, r.opts); err != nil {
				log.Error("a public registration did not start; the git host serves without it", "at", r.at, "error", err)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		running.Wait()
		close(done)
	}()
	return done
}

// awaitPublicClaim waits for the registrations to release and drain, at most wait.
func awaitPublicClaim(done <-chan struct{}, wait time.Duration, log *slog.Logger) {
	if done == nil {
		return
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		log.Warn("the public registrations did not drain in time", "waited", wait)
	}
}

// certificateFromEnv holds the certificate in memory (qits-3258): the one
// the deployer hands over for `tls: wildcard` (QITS_TLS_CERT_FILE,
// QITS_TLS_KEY_FILE), then each new one from qits-certificates, fetched with
// the service's bearer. Nil: no file named, or direct ingress turned off with
// QITS_INGRESS_TLS_ENABLED=false.
func certificateFromEnv(cfg config.Config, tokens tlscert.TokenSource) (*tlscert.Holder, error) {
	if !cfg.Ingress.TLS {
		return nil, nil
	}
	return internalcert.FromEnv(tlscert.Options{Tokens: tokens})
}

// ingressOptions: with a certificate, the gate (unless turned off) and CORS
// (unless turned off); without one, nothing, as before qits-3260.
func ingressOptions(cfg config.Config, certificate *tlscert.Holder, validator *auth.Validator,
	tokens *auth.ClientCredentials, log *slog.Logger) ingress.Options {
	if certificate == nil {
		return ingress.Options{}
	}
	o := ingress.Options{CORS: cfg.Ingress.CORS}
	if cfg.Ingress.Gate {
		o.Gate = &auth.Normalizer{Validator: validator, Client: tokens, Log: log}
	}
	return o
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
