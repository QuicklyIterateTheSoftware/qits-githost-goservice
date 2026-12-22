package maintenance

import (
	"bytes"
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
	if needsRepack(t, repo) {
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
	if needsRepack(t, repo) {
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

// The sweep logs each repository it cannot read, every time, and goes on with
// the others. One that is gone says nothing.
func TestTheSweepLogsWhatItSkips(t *testing.T) {
	ctx := context.Background()
	s := store(t)
	for _, id := range []string{"r1", "packs"} {
		repo, err := s.Create(ctx, id, "main")
		if err != nil {
			t.Fatal(err)
		}
		commits(t, repo, 1, "")
	}
	loop := func(path string) {
		if err := errors.Join(os.RemoveAll(path), os.Symlink(path, path)); err != nil {
			t.Fatal(err)
		}
	}
	loop(s.Path("loop"))
	loop(filepath.Join(s.Path("packs"), "objects", "pack"))
	var logs bytes.Buffer
	r := &Repacker{Store: s, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	r.init()
	for range 2 {
		logs.Reset()
		r.sweep()
		for _, id := range []string{"loop", "packs"} {
			if n := strings.Count(logs.String(), "repo="+id+" "); n != 1 {
				t.Errorf("%s is in %d lines: %s", id, n, logs.String())
			}
		}
		if strings.Count(logs.String(), "too many levels of symbolic links") != 2 {
			t.Errorf("no cause: %s", logs.String())
		}
	}
	if _, marked := r.due["r1"]; !marked || len(r.due) != 1 {
		t.Errorf("marked %v", r.due)
	}
	if due, err := r.unpacked("gone"); due || err != nil {
		t.Errorf("a gone repository: %v %v", due, err)
	}
	// Deleted while git counts its objects.
	s.Git = fakeGit(t, `rm -rf "${1#--git-dir=}"; exit 128`)
	if _, err := (&gitrepo.Store{Root: s.Root, Git: "git"}).Create(ctx, "going", "main"); err != nil {
		t.Fatal(err)
	}
	if due, err := r.unpacked("going"); due || err != nil {
		t.Errorf("a repository deleted meanwhile: %v %v", due, err)
	}
}

// git that fails tells nothing; git that names no count found no loose object.
func TestLooseWithoutAnAnswer(t *testing.T) {
	for body, fails := range map[string]bool{"exit 1": true, "echo in-pack: 3": false} {
		s := &gitrepo.Store{Root: t.TempDir(), Git: fakeGit(t, body)}
		os.MkdirAll(s.Path("r1"), 0o755)
		os.WriteFile(filepath.Join(s.Path("r1"), "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
		os.MkdirAll(filepath.Join(s.Path("r1"), "objects"), 0o755)
		os.MkdirAll(filepath.Join(s.Path("r1"), "refs"), 0o755)
		repo, err := s.Open("r1")
		if err != nil {
			t.Fatal(err)
		}
		if n, err := loose(repo); n != 0 || (err != nil) != fails {
			t.Errorf("%q: %d %v", body, n, err)
		}
	}
}
