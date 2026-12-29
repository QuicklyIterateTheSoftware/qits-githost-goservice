package maintenance

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

var ident = []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x"}

// commits writes n loose commits on refs/heads/main, each with its own blob,
// and returns the last one.
func commits(t *testing.T, repo *gitrepo.Repo, n int, parent string) string {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		blob, err := repo.Run(ctx, strings.NewReader(fmt.Sprintf("content %d %s\n", i, parent)), "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatal(err)
		}
		tree, err := repo.Run(ctx, strings.NewReader("100644 blob "+strings.TrimSpace(string(blob))+"\tf\n"), "mktree")
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"commit-tree", strings.TrimSpace(string(tree)), "-m", fmt.Sprint(i)}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		out, err := repo.RunEnv(ctx, ident, nil, args...)
		if err != nil {
			t.Fatal(err)
		}
		parent = strings.TrimSpace(string(out))
	}
	if _, err := repo.Run(ctx, nil, "update-ref", "refs/heads/main", parent); err != nil {
		t.Fatal(err)
	}
	return parent
}

func needsRepack(t *testing.T, repo *gitrepo.Repo) bool {
	t.Helper()
	due, err := NeedsRepack(repo)
	if err != nil {
		t.Fatal(err)
	}
	return due
}

func store(t *testing.T) *gitrepo.Store {
	t.Helper()
	s, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestARepackLeavesOneBitmappedPackAndKeepsUnreachableObjects(t *testing.T) {
	ctx := context.Background()
	s := store(t)
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	if due, err := NeedsRepack(repo); due || err != nil {
		t.Fatal("an empty repository needs a repack")
	}
	orphan := commits(t, repo, 3, "")
	tip := commits(t, repo, 20, "")
	if due, err := NeedsRepack(repo); !due || err != nil {
		t.Fatal("loose objects need no repack")
	}
	r := &Repacker{Store: s}
	if err := r.Repack(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if due, err := NeedsRepack(repo); due || err != nil {
		out, _ := repo.Run(ctx, nil, "count-objects", "-v")
		files, _ := filepath.Glob(filepath.Join(repo.Dir, "objects", "pack", "*"))
		t.Fatalf("still needs a repack: %s %v", out, files)
	}
	if _, err := repo.Run(ctx, nil, "fsck", "--no-progress"); err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{tip, orphan} {
		if _, err := repo.Run(ctx, nil, "cat-file", "-e", sha); err != nil {
			t.Fatalf("%s is gone: %v", sha, err)
		}
	}
	// Packed refs, too.
	if _, err := os.Stat(filepath.Join(repo.Dir, "refs", "heads", "main")); !os.IsNotExist(err) {
		t.Fatalf("main is still a loose ref: %v", err)
	}
	// And a commit-graph.
	if _, err := os.Stat(filepath.Join(repo.Dir, "objects", "info", "commit-graph")); err != nil {
		t.Fatalf("no commit-graph: %v", err)
	}
	// A gone repository is no error.
	if err := r.Repack(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
}

// A repository packed before the repacker wrote commit-graphs needs a
// repack, so the sweep backfills one; one whose refs reach no commit never
// gets one, and needs nothing.
func TestAPackWithoutACommitGraphNeedsARepack(t *testing.T) {
	ctx := context.Background()
	s := store(t)
	repo, err := s.Create(ctx, "old", "main")
	if err != nil {
		t.Fatal(err)
	}
	commits(t, repo, 5, "")
	if _, err := repo.Run(ctx, nil, "repack", "-a", "-d", "-b", "-q"); err != nil {
		t.Fatal(err)
	}
	if !needsRepack(t, repo) {
		t.Fatal("a bitmapped pack without a commit-graph needs no repack")
	}
	r := &Repacker{Store: s}
	if err := r.Repack(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	if needsRepack(t, repo) {
		t.Fatal("still needs a repack after one")
	}

	// A commit-graph chain counts as one.
	if err := os.Remove(filepath.Join(repo.Dir, "objects", "info", "commit-graph")); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Run(ctx, nil, "commit-graph", "write", "--reachable", "--split"); err != nil {
		t.Fatal(err)
	}
	if needsRepack(t, repo) {
		t.Fatal("a commit-graph chain needs a repack")
	}

	blobs, err := s.Create(ctx, "blobs", "main")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := blobs.Run(ctx, strings.NewReader("x\n"), "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobs.Dir, "refs", "heads", "blob"), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Repack(ctx, "blobs"); err != nil {
		t.Fatal(err)
	}
	if needsRepack(t, blobs) {
		t.Fatal("a repository without commits needs a repack after one")
	}
}

func TestPushesAreDebouncedAndTheSweepFindsUnpackedRepositories(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := store(t)
	for _, id := range []string{"swept", "pushed"} {
		repo, err := s.Create(ctx, id, "main")
		if err != nil {
			t.Fatal(err)
		}
		commits(t, repo, 2, "")
	}
	var mu sync.Mutex
	done := map[string]int{}
	r := &Repacker{Store: s, Debounce: 300 * time.Millisecond, Interval: time.Hour,
		Done: func(id string, err error) {
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			done[id]++
			mu.Unlock()
		}}
	// The sweep at start repacks both; then three quick pushes make one more.
	go r.Run(ctx)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return done["swept"] == 1 && done["pushed"] == 1 })
	pushed, err := s.Open("pushed")
	if err != nil {
		t.Fatal(err)
	}
	commits(t, pushed, 1, "")
	for i := 0; i < 3; i++ {
		r.Pushed("pushed", nil)
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	if done["pushed"] != 1 {
		t.Fatalf("repacked inside the debounce: %v", done)
	}
	mu.Unlock()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return done["pushed"] == 2 })
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if done["pushed"] != 2 || done["swept"] != 1 {
		t.Fatalf("%v", done)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPackReuseFollowsGitsVersion(t *testing.T) {
	for v, want := range map[[2]int]string{{2, 39}: "true", {2, 43}: "true", {2, 44}: "multi", {2, 52}: "multi", {3, 0}: "multi"} {
		if got := gitrepo.PackReuse(v[0], v[1]); got != want {
			t.Errorf("%v: %s", v, got)
		}
	}
	if major, minor, err := gitrepo.Version("git"); err != nil || major < 2 || minor < 0 {
		t.Fatal(major, minor, err)
	}
}

func TestALockHeldElsewhereDefersTheRepack(t *testing.T) {
	ctx := context.Background()
	s := store(t)
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	commits(t, repo, 2, "")
	held := true
	r := &Repacker{Store: s, Debounce: time.Hour, Lock: func(context.Context) (func(), bool, error) {
		return func() { held = false }, !held, nil
	}}
	if err := r.Repack(ctx, "r1"); err != nil || !needsRepack(t, repo) {
		t.Fatalf("repacked under another's lock: %v", err)
	}
	if id, _ := r.next(); id != "r1" {
		t.Fatal("not marked for later")
	}
	held = false
	if err := r.Repack(ctx, "r1"); err != nil || needsRepack(t, repo) {
		t.Fatalf("%v", err)
	}
}

func TestRepackShutdownCancellationLogsInfoAndFailuresLogWarn(t *testing.T) {
	ctx := context.Background()
	s := store(t)
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	commits(t, repo, 1, "")

	// Shutdown cancellation while git repack is running logs at INFO with no WARN.
	started := filepath.Join(t.TempDir(), "started")
	s.Git = fakeGit(t, fmt.Sprintf(`case "$*" in *" repack "*) touch %q; exec sleep 30;; esac; exec git "$@"`, started))
	var logs bytes.Buffer
	r := &Repacker{Store: s, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	shutdownCtx, cancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() { errCh <- r.Repack(shutdownCtx, "r1") }()
	waitFor(t, func() bool { _, err := os.Stat(started); return err == nil })
	cancel()
	if err := <-errCh; err == nil {
		t.Fatal("expected error when parent context is canceled")
	}
	out := logs.String()
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, `msg="repack stopped on shutdown"`) {
		t.Errorf("expected INFO shutdown log, got: %s", out)
	}
	if strings.Contains(out, "level=WARN") {
		t.Errorf("expected no WARN on shutdown cancellation, got: %s", out)
	}

	// Pre-canceled parent context on pack-refs also logs INFO with no WARN.
	logs.Reset()
	if err := r.Repack(shutdownCtx, "r1"); err == nil {
		t.Fatal("expected error with canceled parent context")
	}
	out = logs.String()
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, `msg="repack stopped on shutdown"`) {
		t.Errorf("expected INFO shutdown log for pack-refs, got: %s", out)
	}
	if strings.Contains(out, "level=WARN") {
		t.Errorf("expected no WARN for pre-canceled parent context, got: %s", out)
	}

	// Genuine failures (pack-refs, repack, commit-graph) log actionable WARN.
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"pack-refs":    {`case "$*" in *pack-refs*) exit 1;; esac; exec git "$@"`, "pack-refs failed; check the repository on disk"},
		"repack":       {`case "$*" in *" repack "*) exit 1;; esac; exec git "$@"`, "repack failed; check the repository on disk"},
		"commit-graph": {`case "$*" in *commit-graph*) exit 1;; esac; exec git "$@"`, "commit-graph write failed; check the repository on disk"},
	} {
		logs.Reset()
		s.Git = fakeGit(t, tc.body)
		if err := r.Repack(ctx, "r1"); err == nil {
			t.Fatalf("%s: expected error", name)
		}
		out = logs.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, tc.want) {
			t.Errorf("%s: expected actionable WARN %q, got: %s", name, tc.want, out)
		}
	}

	// Per-repack timeout with a live parent context still logs actionable WARN.
	logs.Reset()
	s.Git = fakeGit(t, `case "$*" in *" repack "*) exec sleep 30;; esac; exec git "$@"`)
	rTimed := &Repacker{Store: s, Timeout: 50 * time.Millisecond, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	if err := rTimed.Repack(ctx, "r1"); err == nil {
		t.Fatal("expected timeout error")
	}
	out = logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "repack failed; check the repository on disk") {
		t.Errorf("expected actionable WARN on repack timeout, got: %s", out)
	}
}
