package maintenance

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// fakeGit writes a shell script that stands in for git.
func fakeGit(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunStopsWithItsContextAndSweepsOnTheInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := store(t)
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	tip := commits(t, repo, 1, "")
	var mu sync.Mutex
	done := 0
	r := &Repacker{Store: s, Debounce: time.Hour, Interval: 100 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Done: func(_ string, err error) {
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			done++
			mu.Unlock()
		}}
	stopped := make(chan struct{})
	go func() { r.Run(ctx); close(stopped) }()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return done == 1 })
	// New loose objects and no push: the next sweep finds them.
	tip = commits(t, repo, 1, tip)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return done == 2 })
	if NeedsRepack(repo) {
		t.Fatal("still unpacked")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}

	// No interval is six hours; the first sweep still runs at once.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	commits(t, repo, 1, tip)
	r2 := &Repacker{Store: s, Done: func(string, error) { cancel() }}
	r2.Run(ctx)
	if NeedsRepack(repo) {
		t.Fatal("the first sweep did not repack")
	}
}

func TestASweepThatCannotListMarksNothing(t *testing.T) {
	s := store(t)
	os.RemoveAll(s.Root)
	r := &Repacker{Store: s}
	r.init()
	r.sweep()
	if id, _ := r.next(); id != "" {
		t.Fatalf("marked %s", id)
	}
}

func TestRepackFailures(t *testing.T) {
	ctx := context.Background()
	s := store(t)
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	commits(t, repo, 1, "")
	if err := (&Repacker{Store: s}).Repack(ctx, "gone"); err != nil {
		t.Fatalf("a missing repository: %v", err)
	}
	if err := os.Symlink(s.Path("loop"), s.Path("loop")); err != nil {
		t.Fatal(err)
	}
	if err := (&Repacker{Store: s}).Repack(ctx, "loop"); !errors.Is(err, gitrepo.ErrUnreadable) {
		t.Fatalf("an unreadable repository: %v", err)
	}
	// The lock cannot be asked: the repository is marked for later.
	r := &Repacker{Store: s, Debounce: time.Hour, Lock: func(context.Context) (func(), bool, error) {
		return nil, false, errors.New("database down")
	}}
	if err := r.Repack(ctx, "r1"); err == nil {
		t.Fatal("no error without the lock")
	}
	if id, wait := r.next(); id != "r1" || wait < 59*time.Minute {
		t.Fatalf("marked %q in %v", id, wait)
	}
	for name, body := range map[string]string{
		"pack-refs": `case "$*" in *pack-refs*) exit 1;; esac; exec git "$@"`,
		"repack":    `case "$*" in *" repack "*) exit 1;; esac; exec git "$@"`,
	} {
		s.Git = fakeGit(t, body)
		if err := (&Repacker{Store: s}).Repack(ctx, "r1"); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A repository git cannot count has no loose objects to repack for.
func TestLooseWithoutAnAnswer(t *testing.T) {
	for _, body := range []string{"exit 1", "echo in-pack: 3"} {
		s := &gitrepo.Store{Root: t.TempDir(), Git: fakeGit(t, body)}
		os.MkdirAll(s.Path("r1"), 0o755)
		os.WriteFile(filepath.Join(s.Path("r1"), "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
		os.MkdirAll(filepath.Join(s.Path("r1"), "objects"), 0o755)
		os.MkdirAll(filepath.Join(s.Path("r1"), "refs"), 0o755)
		repo, err := s.Open("r1")
		if err != nil {
			t.Fatal(err)
		}
		if n := loose(repo); n != 0 {
			t.Errorf("%q: %d", body, n)
		}
	}
}
