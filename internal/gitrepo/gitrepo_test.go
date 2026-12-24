package gitrepo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRefSHAIsExact(t *testing.T) {
	ctx := context.Background()
	s, err := NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	out, err := repo.RunEnv(ctx, []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x"}, nil,
		"commit-tree", "4b825dc642cb6eb9a060e54bf8d69288fbee4904", "-m", "x")
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	if _, err := repo.Run(ctx, nil, "update-ref", "refs/heads/a/b", sha); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.RefSHA(ctx, "refs/heads/a"); got != "" {
		t.Fatalf("refs/heads/a matched %s", got)
	}
	if got, _ := repo.RefSHA(ctx, "refs/heads/a/b"); got != sha {
		t.Fatalf("got %q", got)
	}
}

func TestRunCappedStopsPastTheCap(t *testing.T) {
	ctx := context.Background()
	s, err := NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	out, over, err := repo.RunCapped(ctx, 100, "symbolic-ref", "HEAD")
	if err != nil || over || strings.TrimSpace(string(out)) != "refs/heads/main" {
		t.Fatalf("under the cap: %q %v %v", out, over, err)
	}
	out, over, err = repo.RunCapped(ctx, 4, "symbolic-ref", "HEAD")
	if err != nil || !over || out != nil {
		t.Fatalf("past the cap: %q %v %v", out, over, err)
	}
	if _, _, err = repo.RunCapped(ctx, 100, "rev-parse", "--verify", "absent"); ExitCode(err) != 128 {
		t.Fatalf("a failing git: %v", err)
	}
	bad := &Repo{ID: "x", Dir: t.TempDir(), git: "/nonexistent/git"}
	if _, _, err = bad.RunCapped(ctx, 100, "version"); err == nil {
		t.Fatal("a git that does not start")
	}
}

func TestCancelledContextIsCanceled(t *testing.T) {
	s, err := NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(context.Background(), "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = repo.Run(ctx, nil, "symbolic-ref", "HEAD")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("already cancelled: %v", err)
	}

	if _, err := s.Create(ctx, "r2", "main"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a create, cancelled: %v", err)
	}
	// Cancelled between two blobs: git dies, and the read of the next breaks off.
	oneBlob := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(oneBlob, []byte("#!/bin/sh\nprintf 'a blob 1\\nx\\n'\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	err = (&Repo{ID: "r1", Dir: repo.Dir, git: oneBlob}).EachBlob(ctx, []string{"a", "b"}, func(string, []byte) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a batch, cancelled between two blobs: %v", err)
	}

	// Cancelled mid-run: git blocks reading stdin until the context ends.
	pr, pw, err := os.Pipe() // an *os.File, so Wait has no copy goroutine to wait for
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err = repo.Run(ctx, pr, "cat-file", "--batch")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled mid-run: %v", err)
	}
	if !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("message does not say why: %v", err)
	}
}

func TestIsAncestorAndSetHead(t *testing.T) {
	ctx := context.Background()
	s, err := NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x"}
	commit := func(args ...string) string {
		out, err := repo.RunEnv(ctx, env, nil, append([]string{"commit-tree", "4b825dc642cb6eb9a060e54bf8d69288fbee4904", "-m", "x"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	a := commit()
	b := commit("-p", a)
	for _, c := range []struct {
		ancestor, descendant string
		want                 bool
	}{{a, b, true}, {a, a, true}, {b, a, false}} {
		if got, err := repo.IsAncestor(ctx, c.ancestor, c.descendant); err != nil || got != c.want {
			t.Fatalf("IsAncestor(%s, %s) = %v, %v", c.ancestor, c.descendant, got, err)
		}
	}
	if _, err := repo.IsAncestor(ctx, a, "0000000000000000000000000000000000000001"); err == nil {
		t.Fatal("a missing commit was no fault")
	}
	if err := repo.SetHead(ctx, "refs/heads/trunk"); err != nil {
		t.Fatal(err)
	}
	if head, err := repo.HeadRef(ctx); err != nil || head != "refs/heads/trunk" {
		t.Fatalf("HEAD is %q, %v", head, err)
	}
}
