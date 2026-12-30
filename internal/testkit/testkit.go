// Package testkit runs the whole service in a test: a fake idp that mints
// real RS256 bearers, a fresh Postgres schema, a data directory and the git
// hooks, with an in-memory event bus. Tests that push must call Main from
// their TestMain, because git runs the hooks as the test binary.
package testkit

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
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
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-integrations-golib/publishes"
)

// Main runs a test binary that may also be invoked as a git hook, with the
// package's embedded Postgres (pgtest), stopped after the tests.
func Main(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "hook" {
		os.Exit(hooks.Main(os.Args[2], os.Args[3:], os.Stdin, os.Stderr))
	}
	os.Exit(pgtest.Run(m))
}

// Idp is a fake qits-idp: discovery and JWKS, and Mint for bearers. For
// the gate (qits-3260) it also has the client-credentials grant, which
// accepts only GrantClient, and token introspection, which answers only the
// service's own client (OwnClient) and knows only LiveToken. Every
// credential is judged here: there is no bypass.
type Idp struct {
	URL string
	key *rsa.PrivateKey
	// Grants and Introspections count the calls to those two APIs.
	Grants, Introspections atomic.Int32
	srv                    *httptest.Server
}

// Close stops the fake idp before the test ends: idp out of reach.
func (i *Idp) Close() { i.srv.Close() }

// The credentials the fake idp knows for the gate.
const (
	// GrantClientID and GrantClientSecret are a CI client's pair (maven,
	// npm, git): the grant answers a qits:system JWT for them.
	GrantClientID, GrantClientSecret = "ci-client", "ci-secret"
	// OwnClientID and OwnClientSecret are the service's own idp client, the
	// only one allowed to introspect.
	OwnClientID, OwnClientSecret = "dev-qits-githost", "secret"
	// LiveToken is the one qits_tok_ value introspection knows.
	LiveToken = "qits_tok_live"
)

// NewIdp starts a fake idp for the test.
func NewIdp(t testing.TB) *Idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &Idp{key: key}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.srv = srv
	idp.URL = srv.URL + "/idp"
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "jwks_uri": idp.URL + "/jwks"})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, r *http.Request) {
		e := big.NewInt(int64(key.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(e),
		}}})
	})
	mux.HandleFunc("POST /idp/token", func(w http.ResponseWriter, r *http.Request) {
		idp.Grants.Add(1)
		id, secret, _ := r.BasicAuth()
		if r.FormValue("grant_type") != "client_credentials" || id != GrantClientID || secret != GrantClientSecret {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": idp.mint([]string{auth.RoleSystem}), "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("POST /idp/api/tokens/introspect", func(w http.ResponseWriter, r *http.Request) {
		idp.Introspections.Add(1)
		id, secret, _ := r.BasicAuth()
		if id != OwnClientID || secret != OwnClientSecret {
			http.Error(w, "not your API", http.StatusUnauthorized)
			return
		}
		var in struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Token != LiveToken {
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": idp.mint([]string{auth.RoleSystem}), "expiresIn": 3600})
	})
	return idp
}

// mint signs a bearer with roles; the idp's own handlers use it.
func (i *Idp) mint(roles []string) string {
	c := jwt.MapClaims{
		"iss": i.URL, "aud": auth.Audience, "sub": "test-subject",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "groups": roles,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, _ := tok.SignedString(i.key)
	return s
}

// Mint returns a bearer with roles and extra claims.
func (i *Idp) Mint(t testing.TB, roles []string, claims map[string]any) string {
	t.Helper()
	c := jwt.MapClaims{
		"iss": i.URL, "aud": auth.Audience, "sub": "test-subject",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		"groups": roles,
	}
	for k, v := range claims {
		c[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(i.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Database returns a pool on a fresh schema of the package's embedded
// Postgres with the service's migrations applied. A test without its
// database fails; it never skips.
func Database(t testing.TB) *db.Pool {
	t.Helper()
	url := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+schema+" cascade")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// Bus records the events the service publishes.
type Bus struct {
	mu     sync.Mutex
	Events []eventstream.Event
	// Causes holds the causation id on the context of each publish.
	Causes []string
	Cause  func(context.Context) string
	// Fail, when set, is what every publish answers: the event is neither
	// delivered nor stored.
	Fail error
	// Observe, when set, hears the name of every event the service asks to
	// publish, first and even when Fail is set: the name as the service gives
	// it, without the bus's NamePrefix, as Java's event.name().
	Observe publishes.Observer
}

// Publish records e.
func (b *Bus) Publish(ctx context.Context, e eventstream.Event) (string, error) {
	if b.Observe != nil {
		b.Observe(ctx, e.Name)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Fail != nil {
		return "", b.Fail
	}
	b.Events = append(b.Events, e)
	cause := e.ParentID
	if cause == "" && b.Cause != nil {
		cause = b.Cause(ctx)
	}
	b.Causes = append(b.Causes, cause)
	return fmt.Sprint(len(b.Events)), nil
}

// Take returns the recorded events and forgets them.
func (b *Bus) Take() []eventstream.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.Events
	b.Events, b.Causes = nil, nil
	return out
}

// Names returns the names of the recorded events, in order, and keeps them.
func (b *Bus) Names() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.Events))
	for i, e := range b.Events {
		out[i] = e.Name
	}
	return out
}

// Env is a running service.
type Env struct {
	URL  string
	Deps *app.Deps
	Idp  *Idp
	Bus  *Bus
	Data string
	// Register registers the service's routes, as the running server has
	// them, on another mux: the OpenAPI check's recorder.
	Register func(mux app.Mux)
}

// StorageClient is the storage client a test service is configured with;
// mint its self-role clients/<StorageClient> to reach /git/<repoId>.
const StorageClient = "dev-qits-projects-goservice"

// PublicURL is the clone URL origin a test service is configured with.
const PublicURL = "https://githost.example.test"

// Options change the service a test starts.
type Options struct {
	// Config changes the configuration before the service starts.
	Config func(*config.Config)
	// Routes are the REST route groups to serve.
	Routes []server.Routes
	// Log is the service's log; nil discards it.
	Log io.Writer
}

// Start runs the service for the test.
func Start(t testing.TB, opts Options) *Env {
	t.Helper()
	data := t.TempDir()
	cfg := config.Config{
		DataDir:        data,
		Git:            "git",
		StorageClient:  StorageClient,
		AuthorName:     "qits",
		AuthorEmail:    "qits@local",
		MaxNegotiation: 64 << 20,
		PublicURL:      PublicURL,
		// The service's defaults (config.Load).
		TagGC:  config.TagGC{KeepNewest: 5, MinAge: 24 * time.Hour},
		Backup: config.Backup{SignInLinger: time.Minute, Forge: ForgeAddress},
	}
	if opts.Config != nil {
		opts.Config(&cfg)
	}
	pool := Database(t)
	idp := NewIdp(t)
	repos, err := gitrepo.NewStore(cfg.ReposDir(), cfg.Git)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.StateDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	hooksDir := filepath.Join(cfg.StateDir(), "hooks")
	if err := hooks.Install(hooksDir); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath(cfg.Git)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if opts.Log != nil {
		log = slog.New(slog.NewTextHandler(opts.Log, nil))
	}
	bus := &Bus{Cause: func(ctx context.Context) string { return httpx.From(ctx).CausationID }}
	// The forge is reached over plain http in the tests (StartForge).
	fg := &forge.Git{Bin: cfg.Git, Credentials: cfg.CredentialsFile(), Protocols: "http"}
	if err := fg.Prepare(); err != nil {
		t.Fatal(err)
	}
	rows := &repositories.Rows{DB: pool, PublicURL: cfg.PublicURL}
	backups := &backup.Service{Rows: rows, Repos: repos, Git: fg, Enabled: cfg.Backup.Enabled,
		Debounce: cfg.Backup.Debounce, Log: log}
	t.Cleanup(backups.Wait)
	sessions := &signin.Sessions{Rows: rows, Repos: repos, Git: fg, Linger: cfg.Backup.SignInLinger, Log: log}
	t.Cleanup(sessions.Close)
	repackPause := &maintenance.PauseManager{
		Lock: maintenance.PostgresLock(pool, maintenance.RepackLockKey+":"+filepath.Base(data)),
		Log:  log,
	}
	t.Cleanup(repackPause.Close)
	index := &names.Index{DB: pool}
	d := &app.Deps{
		Config:      cfg,
		Repos:       repos,
		DB:          pool,
		Names:       index,
		Auth:        &access.Authenticator{Verifier: &auth.Validator{IdpURL: idp.URL}},
		Announcer:   &events.Announcer{Bus: bus, Log: log, Slugs: index, Listeners: []events.PushListener{backups}},
		Forge:       fg,
		Backups:     backups,
		SignIn:      sessions,
		RepackPause: repackPause,
		Log:         log,
	}
	d.Auth.Reach = d.Reaches
	d.Auth.Resolve = d.ResolveRepository
	backend := &transport.Backend{
		Git: git, ReposDir: cfg.ReposDir(), StateDir: cfg.StateDir(), HooksDir: hooksDir,
		HookBin: bin, PushToken: cfg.PushToken, MaxNegotiation: cfg.MaxNegotiation, Log: log,
	}
	if major, minor, err := gitrepo.Version(git); err == nil {
		backend.PackReuse = gitrepo.PackReuse(major, minor)
	}
	var probes health.Registry
	srv := httptest.NewServer(server.New(d, backend, &probes, opts.Routes...))
	t.Cleanup(srv.Close)
	register := func(mux app.Mux) { server.Register(mux, d, backend, &probes, opts.Routes...) }
	return &Env{URL: srv.URL, Deps: d, Idp: idp, Bus: bus, Data: data, Register: register}
}

// Request sends a request with bearer (none when empty) and returns the
// response with its body read.
func (e *Env) Request(t testing.TB, method, path, bearer string, body string) (*http.Response, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

// Git runs git in dir with a bearer as an extra header and returns its
// combined output and error.
func (e *Env) Git(t testing.TB, dir, bearer string, args ...string) (string, error) {
	t.Helper()
	full := []string{"-c", "http.extraHeader=Authorization: Bearer " + bearer, "-c", "protocol.version=2",
		"-c", "user.name=Test", "-c", "user.email=test@qits.test", "-c", "init.defaultBranch=main"}
	cmd := exec.Command("git", append(full, args...)...)
	cmd.Dir = dir
	cmd.Env = append(gitrepo.BaseEnv(), "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// MustGit is Git that fails the test on an error.
func (e *Env) MustGit(t testing.TB, dir, bearer string, args ...string) string {
	t.Helper()
	out, err := e.Git(t, dir, bearer, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}
