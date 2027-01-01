package signin_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/signin"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	secret  = "s3cr3t-sign-in-token"
	project = "0190a5b0-0000-7000-8000-0000000000aa"
	repoID  = "0190a5b0-0000-7000-8000-0000000000c1"
)

// sink records what a client was sent.
type sink struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (s *sink) Write(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.WriteString(text)
}

func (s *sink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// waitFor waits until the sink holds want.
func (s *sink) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(s.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in %q", want, s.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type ended chan int

func (e ended) end(code int) { e <- code }

func (e ended) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-e:
		return code
	case <-time.After(20 * time.Second):
		t.Fatal("the session did not end")
		return 0
	}
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type fx struct {
	s     *signin.Sessions
	rows  *repositories.Rows
	repos *gitrepo.Store
	forge *testkit.Forge
	twin  string
	main  string
	log   *logBuffer
	data  string
}

func setup(t *testing.T) *fx {
	t.Helper()
	data := t.TempDir()
	repos, err := gitrepo.NewStore(filepath.Join(data, "repositories"), "git")
	if err != nil {
		t.Fatal(err)
	}
	f := &fx{rows: &repositories.Rows{DB: testkit.Database(t)}, repos: repos, log: &logBuffer{}, data: data}
	f.forge = testkit.StartForge(t, "bot", secret)
	f.twin = f.forge.Create(t, "org/qits-ci-service.git")
	git := &forge.Git{Bin: "git", Credentials: filepath.Join(data, "credentials", "git-credentials"), Protocols: "http"}
	if err := git.Prepare(); err != nil {
		t.Fatal(err)
	}
	f.s = &signin.Sessions{Rows: f.rows, Repos: repos, Git: git, Linger: time.Minute, Log: slog.New(slog.NewTextHandler(f.log, nil))}
	t.Cleanup(f.s.Close)
	r, err := repos.Create(context.Background(), repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	f.main = testkit.Commit(t, r, "", testkit.Text(map[string]string{"README.md": "# ci\n"}), nil, "chore(platform): seed\n")
	testkit.SetRef(t, r, "refs/heads/main", f.main)
	f.row(t, &f.twin, "main")
	return f
}

func ptr(s string) *string { return &s }

func (f *fx) row(t *testing.T, twin *string, main string) {
	t.Helper()
	in := repositories.Input{ProjectID: project, ProjectSlug: "qits", Name: ptr("qits-ci-service"), BackupURL: twin}
	if main != "" {
		in.MainBranch = &main
	}
	if _, err := f.rows.Upsert(context.Background(), repoID, in); err != nil {
		t.Fatal(err)
	}
}

func (f *fx) twinMain(t *testing.T) string {
	t.Helper()
	sha, err := f.forge.Repo(t, "org/qits-ci-service.git").RefSHA(context.Background(), "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

// A sign-in prompts for the credential in the terminal, pushes main, and
// leaves the credential in the store — and nowhere else.
func TestSignInPushesAndStoresTheCredential(t *testing.T) {
	f := setup(t)
	out, end := &sink{}, make(ended, 1)
	h, err := f.s.Open(context.Background(), repoID, out, end.end)
	if err != nil {
		t.Fatal(err)
	}
	out.waitFor(t, "Signing in to "+f.twin)
	h.Resize(120, 40)
	h.Resize(0, 5000)
	out.waitFor(t, "Username for")
	h.Input([]byte("bot\r"))
	out.waitFor(t, "Password for")
	h.Input([]byte(secret + "\r"))
	if code := end.wait(t); code != 0 {
		t.Fatalf("git exited %d: %s", code, out.String())
	}
	if f.twinMain(t) != f.main {
		t.Fatal("main was not pushed")
	}
	stored, err := os.ReadFile(filepath.Join(f.data, "credentials", "git-credentials"))
	if err != nil || !strings.Contains(string(stored), "bot:"+secret+"@") {
		t.Fatalf("store %q %v", stored, err)
	}
	if strings.Contains(out.String(), secret) || strings.Contains(f.log.String(), secret) {
		t.Fatal("the credential was echoed or logged")
	}
	// Not in the bare's config, refs, logs or anything else on the volume.
	_ = filepath.Walk(filepath.Join(f.data, "repositories"), func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if raw, _ := os.ReadFile(path); bytes.Contains(raw, []byte(secret)) {
				t.Errorf("%s holds the credential", path)
			}
		}
		return nil
	})
	if f.s.Live(repoID) {
		t.Fatal("the session outlived git")
	}
	// Attaching to an ended session replays it and ends at once.
	late, lateEnd := &sink{}, make(ended, 1)
	h.Detach()
	if _, err := f.s.Open(context.Background(), repoID, late, lateEnd.end); err != nil {
		t.Fatal(err)
	}
	// That started a new session; the stored credential pushes at once.
	if code := lateEnd.wait(t); code != 0 || !strings.Contains(late.String(), "Everything up-to-date") {
		t.Fatalf("%d %q", code, late.String())
	}
}

// A wrong password fails the push; git says so in the terminal and the
// store stays empty.
func TestAWrongPasswordStoresNothing(t *testing.T) {
	f := setup(t)
	out, end := &sink{}, make(ended, 1)
	h, err := f.s.Open(context.Background(), repoID, out, end.end)
	if err != nil {
		t.Fatal(err)
	}
	out.waitFor(t, "Username for")
	h.Input([]byte("bot\r"))
	out.waitFor(t, "Password for")
	h.Input([]byte("wrong\r"))
	if code := end.wait(t); code == 0 {
		t.Fatal("a wrong password pushed")
	}
	if stored, _ := os.ReadFile(filepath.Join(f.data, "credentials", "git-credentials")); len(stored) != 0 {
		t.Fatalf("stored %q", stored)
	}
	if f.twinMain(t) != "" {
		t.Fatal("pushed")
	}
}

// A second client attaches to the same session with the output replayed;
// the session outlives its clients for the linger, and ends after it.
func TestReattachAndLinger(t *testing.T) {
	f := setup(t)
	f.s.Linger = 300 * time.Millisecond
	first, end1 := &sink{}, make(ended, 1)
	h1, err := f.s.Open(context.Background(), repoID, first, end1.end)
	if err != nil {
		t.Fatal(err)
	}
	first.waitFor(t, "Username for")
	h1.Detach()
	h1.Detach()
	second, end2 := &sink{}, make(ended, 1)
	h2, err := f.s.Open(context.Background(), repoID, second, end2.end)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(second.String(), "Signing in to") || !strings.Contains(second.String(), "Username for") {
		t.Fatalf("no replay: %q", second.String())
	}
	time.Sleep(500 * time.Millisecond)
	if !f.s.Live(repoID) {
		t.Fatal("an attached session ended")
	}
	h2.Detach()
	deadline := time.Now().Add(10 * time.Second)
	for {
		live := f.s.Live(repoID)
		logs := f.log.String()
		if !live &&
			strings.Contains(logs, "ending an unattended sign-in terminal") &&
			strings.Contains(logs, "sign-in terminal ended") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("an unattended session did not end (live=%v): %s", live, logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case <-end1:
		t.Fatal("first detached client heard the end")
	default:
	}
	select {
	case <-end2:
		t.Fatal("second detached client heard the end")
	default:
	}
}

// A client that attaches as the linger runs out never gets the session
// being hung up: it gets a live one, a fresh one if need be (qits-5084).
func TestAttachAsTheLingerEnds(t *testing.T) {
	f := setup(t)
	f.s.Linger = time.Millisecond
	for i := 0; i < 24; i++ {
		first := &sink{}
		h, err := f.s.Open(context.Background(), repoID, first, func(int) {})
		if err != nil {
			t.Fatal(err)
		}
		first.waitFor(t, "Username for")
		h.Detach()
		// Around the linger: before, as and after its callback decides.
		time.Sleep(time.Duration(i%8)*250*time.Microsecond + time.Millisecond)
		second, end := &sink{}, make(ended, 1)
		if _, err := f.s.Open(context.Background(), repoID, second, end.end); err != nil {
			t.Fatal(err)
		}
		if !f.s.Live(repoID) {
			t.Fatalf("iteration %d: attached to a session that is not live", i)
		}
		select {
		case code := <-end:
			t.Fatalf("iteration %d: attached to a dying session, ended %d: %q", i, code, second.String())
		case <-time.After(300 * time.Millisecond):
		}
		if !f.s.Live(repoID) {
			t.Fatalf("iteration %d: an attached session ended", i)
		}
		f.s.Close()
		end.wait(t)
	}
}

// Close ends every session; git is hung up.
func TestCloseEndsEverySession(t *testing.T) {
	f := setup(t)
	out, end := &sink{}, make(ended, 1)
	if _, err := f.s.Open(context.Background(), repoID, out, end.end); err != nil {
		t.Fatal(err)
	}
	out.waitFor(t, "Username for")
	f.s.Close()
	if code := end.wait(t); code == 0 {
		t.Fatal("a hung-up git succeeded")
	}
}

func TestOpenRefusals(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	open := func() error {
		_, err := f.s.Open(ctx, repoID, &sink{}, func(int) {})
		return err
	}
	f.row(t, nil, "main")
	if err := open(); !errors.Is(err, signin.ErrNoRemote) {
		t.Fatalf("no remote: %v", err)
	}
	f.row(t, ptr("file:///tmp/x.git"), "main")
	if err := open(); err == nil || !strings.Contains(err.Error(), "not one this host pushes to") {
		t.Fatalf("a file url: %v", err)
	}
	f.row(t, &f.twin, "-x")
	if err := open(); err == nil || !strings.Contains(err.Error(), "not a branch name") {
		t.Fatalf("bad branch: %v", err)
	}
	f.row(t, &f.twin, "")
	if err := os.WriteFile(filepath.Join(testkit.Repo(t, f.repos, repoID).Dir, "HEAD"), []byte(strings.Repeat("a", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := open(); err == nil || !strings.Contains(err.Error(), "main branch could not be read") {
		t.Fatalf("a HEAD that names no branch: %v", err)
	}
	restore := testkit.Unreadable(t, f.repos, repoID)
	if err := open(); err == nil || !strings.Contains(err.Error(), "cannot read repository") || strings.Contains(err.Error(), f.repos.Root) {
		t.Fatalf("an unreadable repository: %v", err)
	}
	restore()
	if _, err := f.repos.Delete(repoID); err != nil {
		t.Fatal(err)
	}
	if err := open(); err == nil || !strings.Contains(err.Error(), "holds no repository") {
		t.Fatalf("no bare: %v", err)
	}
	if _, err := f.s.Open(ctx, "0190a5b0-0000-7000-8000-00000000dead", &sink{}, func(int) {}); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("no row: %v", err)
	}
	f.row(t, &f.twin, "main")
	f.s.Git = &forge.Git{Bin: "/no/such/git", Credentials: f.s.Git.Credentials, Protocols: "http"}
	if _, err := f.repos.Create(ctx, repoID, "main"); err != nil {
		t.Fatal(err)
	}
	if err := open(); err == nil || !strings.Contains(err.Error(), "Failed to start") {
		t.Fatalf("no git: %v", err)
	}
}
