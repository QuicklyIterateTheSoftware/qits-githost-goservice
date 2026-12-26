package gitrepo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// looseObject is the file of loose object sha.
func looseObject(repo *Repo, sha string) string {
	return filepath.Join(repo.Dir, "objects", sha[:2], sha[2:])
}

// unreadable makes path unreadable to this process until the test ends.
func unreadable(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, mode) })
}

// What is not there is no error, however it is asked for.
func TestAMissingRevIsNoError(t *testing.T) {
	ctx := context.Background()
	_, repo, sha := seeded(t)
	tree := strings.TrimSpace(string(must(repo.Run(ctx, nil, "rev-parse", sha+"^{tree}"))))
	for _, rev := range []string{"nothing", "refs/heads/nothing", strings.Repeat("1", 40), tree} {
		if _, ok, err := repo.ResolveCommit(ctx, rev); ok || err != nil {
			t.Errorf("commit %q: %v %v", rev, ok, err)
		}
	}
	if _, ok, err := repo.Resolve(ctx, "nothing"); ok || err != nil {
		t.Errorf("resolve: %v %v", ok, err)
	}
	// A symbolic ref to a ref that is not there names nothing; git warns.
	if _, err := repo.Run(ctx, nil, "symbolic-ref", "refs/heads/dangling", "refs/heads/none"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := repo.Resolve(ctx, "dangling"); ok || err != nil {
		t.Errorf("dangling: %v %v", ok, err)
	}
	if _, ok, err := repo.Lookup(ctx, strings.Repeat("1", 40), ""); ok || err != nil {
		t.Errorf("root of nothing: %v %v", ok, err)
	}
	// A repository with no pack directory is still readable: git needs none.
	if err := os.Remove(filepath.Join(repo.Dir, "objects", "pack")); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := repo.ResolveCommit(ctx, "nothing"); ok || err != nil {
		t.Errorf("no pack directory: %v %v", ok, err)
	}
}

// A corrupt object, a directory that is no repository and a ref or pack
// git cannot open are faults: an error that names the repository, never
// "not there".
func TestAFaultIsNeverAMiss(t *testing.T) {
	ctx := context.Background()
	t.Run("a corrupt object", func(t *testing.T) {
		_, repo, sha := seeded(t)
		path := looseObject(repo, sha)
		_ = os.Chmod(path, 0o644)
		if err := os.WriteFile(path, []byte("not zlib"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, ok, err := repo.ResolveCommit(ctx, "main")
		if ok || err == nil || !strings.Contains(err.Error(), "repository r1: git rev-parse") {
			t.Fatalf("%v %v", ok, err)
		}
		if _, _, err := repo.Lookup(ctx, sha, ""); err == nil {
			t.Fatal("root of a corrupt commit")
		}
	})
	t.Run("a broken ref", func(t *testing.T) {
		_, repo, _ := seeded(t)
		if err := os.WriteFile(filepath.Join(repo.Dir, "refs", "heads", "bad"), []byte("garbage\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := repo.Resolve(ctx, "bad"); ok || err == nil || !strings.Contains(err.Error(), "broken ref") {
			t.Fatalf("%v %v", ok, err)
		}
	})
	t.Run("no repository", func(t *testing.T) {
		_, repo, _ := seeded(t)
		if err := os.RemoveAll(filepath.Join(repo.Dir, "objects")); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := repo.ResolveCommit(ctx, "nothing"); ok || ExitCode(err) != 128 {
			t.Fatalf("%v %v", ok, err)
		}
	})
	t.Run("an unreadable refs directory", func(t *testing.T) {
		_, repo, _ := seeded(t)
		unreadable(t, filepath.Join(repo.Dir, "refs", "heads"), 0o755)
		if _, ok, err := repo.ResolveCommit(ctx, "main"); ok || err == nil || !strings.Contains(err.Error(), "repository r1 is not readable") {
			t.Fatalf("resolve: %v %v", ok, err)
		}
		if sha, err := repo.RefSHA(ctx, "refs/heads/main"); sha != "" || err == nil {
			t.Fatalf("ref: %q %v", sha, err)
		}
	})
	t.Run("an unreadable ref", func(t *testing.T) {
		_, repo, _ := seeded(t)
		unreadable(t, filepath.Join(repo.Dir, "refs", "heads", "main"), 0o644)
		if _, ok, err := repo.ResolveCommit(ctx, "main"); ok || err == nil {
			t.Fatalf("%v %v", ok, err)
		}
	})
	t.Run("an unreadable pack", func(t *testing.T) {
		_, repo, sha := seeded(t)
		must(repo.Run(ctx, nil, "repack", "-a", "-d", "-q"))
		packs, err := filepath.Glob(filepath.Join(repo.Dir, "objects", "pack", "*.pack"))
		if err != nil || len(packs) != 1 {
			t.Fatalf("packs %v %v", packs, err)
		}
		unreadable(t, packs[0], 0o444)
		if _, ok, err := repo.ResolveCommit(ctx, sha); ok || err == nil {
			t.Fatalf("%v %v", ok, err)
		}
	})
	// git exits 1 here, as for a miss, but says why on stderr.
	t.Run("a truncated pack", func(t *testing.T) {
		_, repo, sha := seeded(t)
		must(repo.Run(ctx, nil, "repack", "-a", "-d", "-q"))
		packs, err := filepath.Glob(filepath.Join(repo.Dir, "objects", "pack", "*.pack"))
		if err != nil || len(packs) != 1 {
			t.Fatalf("packs %v %v", packs, err)
		}
		_ = os.Chmod(packs[0], 0o644)
		if err := os.Truncate(packs[0], 40); err != nil {
			t.Fatal(err)
		}
		_, ok, err := repo.ResolveCommit(ctx, sha)
		if ok || ExitCode(err) != 1 || !strings.Contains(err.Error(), "packfile") {
			t.Fatalf("%v %v", ok, err)
		}
	})
}

// ForEachRef leaves a broken ref out; ForEveryRef does not go on without it.
// A symbolic ref to nothing names nothing, so neither minds it.
func TestForEveryRefMissesNone(t *testing.T) {
	ctx := context.Background()
	_, repo, _ := seeded(t)
	must(repo.Run(ctx, nil, "symbolic-ref", "refs/heads/dangling", "refs/heads/none"))
	list := func(ctx context.Context) (string, error) {
		out, err := repo.ForEveryRef(ctx, "--format=%(refname)", "refs/heads")
		return string(out), err
	}
	if out, err := list(ctx); err != nil || out != "refs/heads/main\n" {
		t.Fatalf("%q %v", out, err)
	}
	bad := filepath.Join(repo.Dir, "refs", "heads", "bad")
	if err := os.WriteFile(bad, []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := repo.ForEachRef(ctx, "--format=%(refname)", "refs/heads"); err != nil || string(out) != "refs/heads/main\n" {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := list(ctx); out != "" || err == nil || !strings.Contains(err.Error(), "repository r1") || !strings.Contains(err.Error(), "refs/heads/bad") {
		t.Fatalf("broken: %q %v", out, err)
	}
	unreadable(t, bad, 0o644)
	if out, err := list(ctx); out != "" || err == nil {
		t.Fatalf("unreadable: %q %v", out, err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := list(gone); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestAGitErrorNamesItsRepository(t *testing.T) {
	err := &Error{Repo: "r1", Args: []string{"cat-file", "-t", "x"}, Code: 128, Stderr: "fatal: boom\n"}
	if got := err.Error(); got != "repository r1: git cat-file -t x: exit 128: fatal: boom" {
		t.Fatal(got)
	}
}

func must(out []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return out
}
