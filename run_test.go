package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// git runs the hooks as this test binary.
func TestMain(m *testing.M) { testkit.Main(m) }

// schema makes a fresh schema on the package's Postgres and returns a
// database URL that uses it. Each statement in setup runs in it first.
func schema(t *testing.T, setup ...string) string {
	t.Helper()
	dsn := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+name+" cascade")
		admin.Close()
	})
	if _, err := admin.Exec(ctx, "create schema "+name); err != nil {
		t.Fatal(err)
	}
	for _, s := range setup {
		if _, err := admin.Exec(ctx, "set search_path = "+name+"; "+s); err != nil {
			t.Fatal(err)
		}
	}
	return dsn + "&currentSchema=" + name
}

// otlp is a telemetry endpoint that counts what it receives per path.
type otlp struct {
	mu    sync.Mutex
	paths map[string]int
}

func (o *otlp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	o.mu.Lock()
	o.paths[r.URL.Path]++
	o.mu.Unlock()
}

func (o *otlp) got(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.paths[path]
}

// certificatesAPI is where a test's holder would fetch from; nothing listens there.
const certificatesAPI = "https://certificates.qits.example.test/certificates/api/public-certificate"

// environment sets everything run reads for a working service.
func environment(t *testing.T) (*testkit.Idp, *otlp) {
	t.Helper()
	mainDB, esDB := schema(t), schema(t) // before QITS_DOMAIN goes: pgtest may read it
	idp := testkit.NewIdp(t)
	sink := &otlp{paths: map[string]int{}}
	telemetry := httptest.NewServer(sink)
	t.Cleanup(telemetry.Close)
	for k, v := range map[string]string{
		"QITS_DOMAIN":                     "",
		"QITS_TELEMETRY_ENDPOINT":         telemetry.URL,
		"QITS_RESOURCE_IDP_URL":           idp.URL,
		"QITS_RESOURCE_IDP_CLIENT_ID":     "dev-qits-githost",
		"QITS_RESOURCE_IDP_CLIENT_SECRET": "secret",
		"QITS_RESOURCE_DB_URL":            mainDB,
		"QITS_RESOURCE_EVENTSTREAM_URL":   esDB,
		"QITS_GITHOST_DATA_DIR":           t.TempDir(),
		"QITS_GITHOST_STORAGE_CLIENT":     testkit.StorageClient,
		"QITS_HTTP_ADDR":                  "127.0.0.1:0",
		"QITS_GITHOST_GIT":                "git",
		"QITS_EVENTSTREAM_ENABLED":        "false",
		// No public registration: publicclaim_test.go turns them on.
		"QITS_PUBLIC_CLAIM_ENABLED":   "false",
		"QITS_PUBLIC_INGRESS_ENABLED": "false",
	} {
		t.Setenv(k, v)
	}
	return idp, sink
}

// start runs the service until the test ends and returns its address.
func serve(t *testing.T) (string, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addr := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(a, _ net.Addr) { addr <- a }) }()
	stop := func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Minute):
			t.Fatal("run did not stop")
			return nil
		}
	}
	select {
	case a := <-addr:
		return "http://" + a.String(), stop
	case err := <-done:
		cancel()
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		cancel()
		t.Fatal("run did not start")
	}
	return "", nil
}

func call(t *testing.T, method, url, bearer, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

// The whole service starts from its environment, migrates both databases,
// serves and stops cleanly, flushing its telemetry on the way out.
func TestRunServesAndStops(t *testing.T) {
	idp, sink := environment(t)
	events := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(events.Close)
	t.Setenv("QITS_EVENTSTREAM_ENABLED", "")
	t.Setenv("QITS_EVENTS_URL", events.URL)
	prev := recoverInterval
	recoverInterval = 20 * time.Millisecond
	t.Cleanup(func() { recoverInterval = prev })
	url, stop := serve(t)

	// The periodic recovery clears a crashed push's leftovers.
	stale := filepath.Join(os.Getenv("QITS_GITHOST_DATA_DIR"), "state", "push-crashed")
	os.MkdirAll(stale, 0o750)
	os.WriteFile(filepath.Join(stale, "record.json"), []byte("{}"), 0o600)
	old := time.Now().Add(-24 * time.Hour)
	os.Chtimes(filepath.Join(stale, "record.json"), old, old)
	os.Chtimes(stale, old, old)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(stale); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the periodic recovery did not run")
		}
	}
	if code, body := call(t, "GET", url+"/githost/q/health/ready", "", ""); code != http.StatusOK {
		t.Fatalf("ready: %d %s", code, body)
	}
	if code, _ := call(t, "GET", url+"/git", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("an anonymous list: %d", code)
	}
	system := idp.Mint(t, []string{auth.RoleSystem}, nil)
	if code, body := call(t, "PUT", url+"/git/r-main-1", system, `{"defaultBranch":"main"}`); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, body := call(t, "GET", url+"/git", system, ""); code != http.StatusOK || !strings.Contains(body, "r-main-1") {
		t.Fatalf("list: %d %s", code, body)
	}
	// A push is announced: qits-events cannot take it (the fake idp mints
	// no client token), so the event waits in the outbox.
	work := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "feat(qits-1): one"},
		{"-c", "http.extraHeader=Authorization: Bearer " + system, "push", "-q", url + "/git/r-main-1", "main"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", work}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	cfg, err := db.ConfigFromPrefix("QITS_RESOURCE_EVENTSTREAM")
	if err != nil {
		t.Fatal(err)
	}
	es, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close()
	var announced int
	deadline := time.Now().Add(30 * time.Second)
	for announced == 0 && time.Now().Before(deadline) {
		_ = es.QueryRow(context.Background(), "select count(*) from outbox_event where name = 'SCMPublishCommit'").Scan(&announced)
		if announced == 0 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if announced == 0 {
		t.Fatal("the push was not announced")
	}
	if err := stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if sink.got("/v1/logs") == 0 {
		t.Fatalf("no logs exported: %v", sink.paths)
	}
	if _, err := http.Get(url + "/githost/q/health/live"); err == nil {
		t.Fatal("still serving after the stop")
	}
}

// Without a telemetry endpoint the service runs, exporting nothing.
func TestRunWithoutTelemetry(t *testing.T) {
	environment(t)
	t.Setenv("QITS_TELEMETRY_ENDPOINT", "")
	url, stop := serve(t)
	if code, _ := call(t, "GET", url+"/githost/q/health/live", "", ""); code != http.StatusOK {
		t.Fatalf("live: %d", code)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// Each thing run needs and cannot have stops it at start with an error
// that names it.
func TestRunRefusesToStart(t *testing.T) {
	notGit := filepath.Join(t.TempDir(), "git")
	os.WriteFile(notGit, []byte("#!/bin/sh\nexit 1\n"), 0o755)
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)

	cases := []struct {
		name string
		set  func(t *testing.T) map[string]string
		want string
	}{
		{"no storage client", nil, "QITS_GITHOST_STORAGE_CLIENT"},
		{"no idp client", nil, auth.ErrNotConfigured.Error()},
		{"no database", nil, "QITS_RESOURCE_DB_URL"},
		{"a database that will not migrate", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_DB_URL": schema(t, "create table repository_loc (x int)")}
		}, "repository_loc"},
		{"no eventstream database", nil, "QITS_RESOURCE_EVENTSTREAM_URL"},
		{"no qits-events address", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_EVENTSTREAM_ENABLED": "", "QITS_EVENTS_URL": ""}
		}, "no qits-events address"},
		{"an eventstream database that is not there", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": otherDatabase(t, pgtest.DSN(t), "no_such_db")}
		}, "no_such_db"},
		{"an eventstream database that will not migrate", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": schema(t, "create table outbox_event (x int)")}
		}, "outbox_event"},
		{"a data directory below a file", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_GITHOST_DATA_DIR": filepath.Join(file, "data")}
		}, "not a directory"},
		{"a state directory that is a file", func(t *testing.T) map[string]string {
			data := t.TempDir()
			os.WriteFile(filepath.Join(data, "state"), nil, 0o600)
			return map[string]string{"QITS_GITHOST_DATA_DIR": data}
		}, "not a directory"},
		{"a credentials directory that is a file", func(t *testing.T) map[string]string {
			data := t.TempDir()
			os.WriteFile(filepath.Join(data, "credentials"), nil, 0o600)
			return map[string]string{"QITS_GITHOST_DATA_DIR": data}
		}, "not a directory"},
		{"no git", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_GITHOST_GIT": filepath.Join(t.TempDir(), "none")}
		}, "no such file"},
		{"a git that cannot say its version", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_GITHOST_GIT": notGit}
		}, "cannot read git's version"},
		// qits-3258: the deployer's certificate pair must load; no fallback.
		// The certificates API is named, as QITS_DOMAIN names it in a
		// deployment (qits-3607), so the pair is what refuses.
		{"a certificate pair that does not load", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_TLS_CERT_FILE": file, "QITS_TLS_KEY_FILE": file, "QITS_CERTIFICATES_CLIENT_URL": certificatesAPI}
		}, "not a usable certificate pair"},
		{"a certificate file that cannot be read", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_TLS_CERT_FILE": filepath.Join(t.TempDir(), "none"), "QITS_TLS_KEY_FILE": file, "QITS_CERTIFICATES_CLIENT_URL": certificatesAPI}
		}, "QITS_TLS_CERT_FILE"},
		{"an address that cannot be listened on", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_HTTP_ADDR": "127.0.0.1:not-a-port"}
		}, "not-a-port"},
	}
	unset := map[string]string{
		"no storage client":       "QITS_GITHOST_STORAGE_CLIENT",
		"no idp client":           "QITS_RESOURCE_IDP_CLIENT_ID",
		"no database":             "QITS_RESOURCE_DB_URL",
		"no eventstream database": "QITS_RESOURCE_EVENTSTREAM_URL",
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			environment(t)
			if name, ok := unset[c.name]; ok {
				t.Setenv(name, "")
			}
			if c.set != nil {
				for k, v := range c.set(t) {
					t.Setenv(k, v)
				}
			}
			var called atomic.Bool
			err := run(context.Background(), func(_, _ net.Addr) { called.Store(true) })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if called.Load() {
				t.Fatal("it listened")
			}
		})
	}
}

// repackLock is one lock across every process on the database.
func TestRepackLockIsExclusive(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	lock := repackLock(pool)
	release, ok, err := lock(ctx)
	if err != nil || !ok {
		t.Fatalf("first: %v %v", ok, err)
	}
	other := repackLock(testkit.Database(t)) // another pool, as another process
	if _, ok, err := other(ctx); err != nil || ok {
		t.Fatalf("taken twice: %v %v", ok, err)
	}
	release()
	again, ok, err := other(ctx)
	if err != nil || !ok {
		t.Fatalf("after the release: %v %v", ok, err)
	}
	again()
	pool.Close()
	if _, ok, err := lock(ctx); err == nil || ok {
		t.Fatalf("a closed database locked: %v %v", ok, err)
	}
}

func TestEveryRunsUntilTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var n atomic.Int32
	done := make(chan struct{})
	go func() {
		every(ctx, time.Millisecond, func() {
			if n.Add(1) == 3 {
				cancel()
			}
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("every did not return")
	}
	if n.Load() < 3 {
		t.Fatalf("ran %d times", n.Load())
	}
}

// The binary is a git hook when told so, else the service, whose start
// failure is exit code 1 and whose clean stop is 0.
func TestStartDispatches(t *testing.T) {
	var stderr strings.Builder
	if code := start([]string{"bin", "hook", "no-such-hook"}, strings.NewReader(""), &stderr); code != 1 || !strings.Contains(stderr.String(), "no-such-hook") {
		t.Fatalf("hook: %d %q", code, stderr.String())
	}
	environment(t)
	t.Setenv("QITS_GITHOST_STORAGE_CLIENT", "")
	if code := start([]string{"bin"}, nil, io.Discard); code != 1 {
		t.Fatalf("a refused start: %d", code)
	}
	environment(t)
	free, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := free.Addr().String()
	free.Close()
	t.Setenv("QITS_HTTP_ADDR", addr)
	listening := func() bool {
		res, err := http.Get("http://" + addr + "/githost/q/health/live")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusOK
	}
	done := make(chan int, 1)
	go func() { done <- start([]string{"bin"}, nil, io.Discard) }()
	// The service stops on SIGTERM once it serves.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		select {
		case code := <-done:
			t.Fatalf("stopped early: %d", code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("never served")
		}
		if listening() {
			break
		}
	}
	syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("stop: %d", code)
		}
	case <-time.After(time.Minute):
		t.Fatal("SIGTERM did not stop it")
	}
}

// otherDatabase is dsn naming the database name instead. It swaps the URL's
// path rather than a "/postgres" substring, so it holds whatever database
// pgtest hands out.
func otherDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}
