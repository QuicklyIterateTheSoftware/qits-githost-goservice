package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/hooks"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
)

// git runs the hooks as this test binary.
func TestMain(m *testing.M) { testkit.Main(m) }

// syncBuffer is a log sink the CGI goroutines may write while a test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixture struct {
	backend *transport.Backend
	repo    *gitrepo.Repo
	logs    *syncBuffer
	url     string
	// push is what each receive-pack is decided to be.
	push func() *transport.Push
	// moved is what Serve returned for the last receive-pack.
	moved []refrules.Command
}

func start(t *testing.T) *fixture {
	t.Helper()
	data := t.TempDir()
	repos, err := gitrepo.NewStore(filepath.Join(data, "repositories"), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := repos.Create(context.Background(), "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(data, "state")
	hooksDir := filepath.Join(state, "hooks")
	if err := hooks.Install(hooksDir); err != nil {
		t.Fatal(err)
	}
	bin, _ := os.Executable()
	git, _ := exec.LookPath("git")
	logs := &syncBuffer{}
	f := &fixture{
		backend: &transport.Backend{
			Git: git, ReposDir: repos.Root, StateDir: state, HooksDir: hooksDir, HookBin: bin,
			MaxNegotiation: 1 << 20, Log: slog.New(slog.NewTextHandler(logs, nil)),
		},
		repo: repo, logs: logs,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := strings.TrimPrefix(r.URL.Path, "/r1.git/")
		var p *transport.Push
		if op == transport.ReceivePack && f.push != nil {
			p = f.push()
		}
		moved, err := f.backend.Serve(w, r, repo, op, p, "tester\x07")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if op == transport.ReceivePack {
			f.moved = moved
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/r1.git"
	return f
}

func service() refrules.Scope {
	return refrules.ScopeOf(&refrules.Credential{Roles: []string{refrules.SystemRole}})
}

// clone makes a work tree with one commit and the fixture as origin.
func (f *fixture) work(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "feat(qits-1): one"},
		{"remote", "add", "origin", f.url},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func gitIn(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	return string(out), err
}

func pushes(t *testing.T, f *fixture) []string {
	t.Helper()
	entries, _ := os.ReadDir(f.backend.StateDir)
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), transport.PushPrefix) || strings.HasPrefix(e.Name(), transport.TmpPrefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// A push runs the hooks, writes the record, announces what moved and
// leaves no state directory.
func TestAPushIsAnnouncedAndCleanedUp(t *testing.T) {
	f := start(t)
	var announced transport.Received
	var record []byte
	f.push = func() *transport.Push {
		return &transport.Push{Scope: service(), Record: []byte(`{"r":1}`), Announce: func(r transport.Received) error {
			announced = r
			matches, _ := filepath.Glob(filepath.Join(f.backend.StateDir, r.PushID, transport.RecordFile))
			if len(matches) == 1 {
				record, _ = os.ReadFile(matches[0])
			}
			return nil
		}}
	}
	dir := f.work(t)
	if out, err := gitIn(dir, "push", "-q", "origin", "main"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if len(f.moved) != 1 || f.moved[0].Ref != "refs/heads/main" {
		t.Fatalf("moved %v", f.moved)
	}
	if len(announced.Moves) != 1 || !strings.HasPrefix(announced.PushID, transport.PushPrefix) {
		t.Fatalf("announced %+v", announced)
	}
	if string(record) != `{"r":1}` {
		t.Fatalf("record %q", record)
	}
	if left := pushes(t, f); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	// The user name reaches git with its control characters removed.
	if strings.Contains(f.logs.String(), "\x07") {
		t.Fatal("a control character reached the log")
	}
}

// left is the response to a caller who is gone: every write fails.
type left struct{ http.ResponseWriter }

func (left) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// git writes before the refs have moved (here, a refusal) and the caller is
// gone: post-receive still says what moved (qits-4822).
func TestAPushWhoseCallerIsGoneSaysWhatMoved(t *testing.T) {
	f := start(t)
	f.push = func() *transport.Push { return &transport.Push{Scope: service()} }
	dir := f.work(t)
	if out, err := gitIn(dir, "push", "-q", "origin", "main"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := gitIn(dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "feat(qits-1): two"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var moved []refrules.Command
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := strings.TrimPrefix(r.URL.Path, "/r1.git/")
		if op != transport.ReceivePack {
			f.backend.Serve(w, r, f.repo, op, nil, "t")
			return
		}
		moved, _ = f.backend.Serve(left{w}, r, f.repo, op, &transport.Push{Scope: service(), ProtectedRef: "refs/heads/main"}, "t")
	}))
	gitIn(dir, "push", srv.URL+"/r1.git", "main:main", "main:side")
	srv.Close() // waits for the push to end
	if sha, err := f.repo.RefSHA(context.Background(), "refs/heads/side"); err != nil || sha == "" {
		t.Fatalf("side did not move (%v)", err)
	}
	if len(moved) != 1 || moved[0].Ref != "refs/heads/side" {
		t.Fatalf("side moved, git told %v", moved)
	}
}

// An announcement that fails keeps the state directory for a replay.
func TestAFailedAnnouncementKeepsTheRecord(t *testing.T) {
	f := start(t)
	f.push = func() *transport.Push {
		return &transport.Push{Scope: service(), Announce: func(transport.Received) error { return errors.New("bus down") }}
	}
	if out, err := gitIn(f.work(t), "push", "-q", "origin", "main"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	left := pushes(t, f)
	if len(left) != 1 || !strings.HasPrefix(left[0], transport.PushPrefix) {
		t.Fatalf("left %v", left)
	}
	if !strings.Contains(f.logs.String(), "bus down") {
		t.Fatalf("log %q", f.logs.String())
	}
}

// A push without a decided scope may move nothing, and the hooks' refusal
// reaches git's stderr in the log.
func TestAPushWithoutADecisionMovesNothing(t *testing.T) {
	f := start(t)
	out, err := gitIn(f.work(t), "push", "origin", "main")
	if err == nil || !strings.Contains(out, refrules.NoIdentityRefusal) {
		t.Fatalf("%v %s", err, out)
	}
	if f.moved != nil {
		t.Fatalf("moved %v", f.moved)
	}
}

// A large push arrives chunked and still lands.
func TestAChunkedPushLands(t *testing.T) {
	f := start(t)
	f.push = func() *transport.Push { return &transport.Push{Scope: service()} }
	dir := f.work(t)
	big := make([]byte, 2<<20)
	for i := range big {
		big[i] = byte(i * 7919 >> 3)
	}
	os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o600)
	gitIn(dir, "add", "big.bin")
	if out, err := gitIn(dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "feat(qits-1): big"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := gitIn(dir, "-c", "http.postBuffer=65536", "push", "-q", "origin", "main"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if len(f.moved) != 1 {
		t.Fatalf("moved %v", f.moved)
	}
	if out, err := gitIn(t.TempDir(), "clone", "-q", f.url, "c"); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
}

func serve(t *testing.T, f *fixture, method, target, op string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, body)
	if _, err := f.backend.Serve(w, r, f.repo, op, nil, ""); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestOnlySmartHTTPIsServed(t *testing.T) {
	f := start(t)
	if w := serve(t, f, "GET", "/r1.git/info/refs", transport.InfoRefs, nil); w.Code != http.StatusForbidden {
		t.Fatalf("dumb info/refs: %d", w.Code)
	}
	if w := serve(t, f, "GET", "/r1.git/HEAD", "HEAD", nil); w.Code != http.StatusNotFound {
		t.Fatalf("other op: %d", w.Code)
	}
	w := serve(t, f, "GET", "/r1.git/info/refs?service=git-receive-pack", transport.InfoRefs, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "report-status") {
		t.Fatalf("receive-pack advertisement: %d %q", w.Code, w.Body)
	}
}

// Without a logger the backend logs to the default one.
func TestTheBackendFallsBackToTheDefaultLogger(t *testing.T) {
	f := start(t)
	f.backend.Log = nil
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	// http-backend says on stderr that a repository is missing.
	missing := *f.repo
	missing.ID = "missing"
	f.repo = &missing
	serve(t, f, "GET", "/missing.git/info/refs?service=git-upload-pack", transport.InfoRefs, nil)
	if got := logs.String(); !strings.Contains(got, "git http-backend") || !strings.Contains(got, "stderr=") {
		t.Fatalf("default log %q", got)
	}
}

// A receive-pack fails before git starts when the state directory cannot
// hold its scratch, or its record cannot be written.
func TestAPushNeedsItsStateDirectory(t *testing.T) {
	f := start(t)
	f.backend.StateDir = filepath.Join(t.TempDir(), "gone")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/r1.git/git-receive-pack", strings.NewReader(""))
	if _, err := f.backend.Serve(w, r, f.repo, transport.ReceivePack, nil, ""); err == nil {
		t.Fatal("served without a state directory")
	}
}
