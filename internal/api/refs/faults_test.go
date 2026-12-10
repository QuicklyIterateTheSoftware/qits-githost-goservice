package refs_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/refs"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// faultyGit is a git that runs the real one, except that it fails the nth
// call of one subcommand after fail is set: a git that breaks mid-request,
// as a full disk or a killed process does.
type faultyGit struct {
	t   *testing.T
	dir string
}

// startFaulty is start with the service's git replaced by a faultyGit.
func startFaulty(t *testing.T) (*fixture, *faultyGit) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	g := &faultyGit{t: t, dir: t.TempDir()}
	script := fmt.Sprintf(`#!/bin/sh
rule=%[1]s/rule
if [ -s "$rule" ]; then
  read want nth < "$rule"
  for a in "$@"; do
    if [ "$a" = "$want" ]; then
      n=$(( $(cat %[1]s/count 2>/dev/null || echo 0) + 1 ))
      echo $n > %[1]s/count
      if [ "$n" = "$nth" ]; then
        echo "injected failure of $want" >&2
        exit 2
      fi
      break
    fi
  done
fi
exec %[2]s "$@"
`, g.dir, real)
	path := filepath.Join(g.dir, "git")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env := testkit.Start(t, testkit.Options{
		Routes: []server.Routes{refs.Register},
		Config: func(c *config.Config) { c.Git = path },
	})
	return &fixture{Env: env, t: t, system: env.Idp.Mint(t, []string{"qits:system"}, nil)}, g
}

// fail makes the nth call of subcommand fail, counted from now.
func (g *faultyGit) fail(subcommand string, nth int) {
	g.t.Helper()
	_ = os.Remove(filepath.Join(g.dir, "count"))
	if err := os.WriteFile(filepath.Join(g.dir, "rule"), []byte(fmt.Sprintf("%s %d\n", subcommand, nth)), 0o600); err != nil {
		g.t.Fatal(err)
	}
}

// heal makes every call succeed again.
func (g *faultyGit) heal() {
	_ = os.Remove(filepath.Join(g.dir, "rule"))
}

// fault is one git call failing during one request.
type fault struct {
	name       string
	subcommand string
	nth        int
}

// expectFailure sends body to path with fault in place: the answer is a 500,
// the target ref has not moved, and nothing is announced.
func (f *fixture) expectFailure(g *faultyGit, fl fault, repo, method, path string, body any, target string) {
	f.t.Helper()
	before := f.ref(repo, target)
	f.Bus.Take()
	g.fail(fl.subcommand, fl.nth)
	status, out := f.call(method, api+repo+path, body)
	g.heal()
	if status != 500 {
		f.t.Errorf("%s: status %d, want 500: %v", fl.name, status, out)
	}
	if after := f.ref(repo, target); after != before {
		f.t.Errorf("%s: %s moved from %q to %q", fl.name, target, before, after)
	}
	if n := len(f.Bus.Take()); n != 0 {
		f.t.Errorf("%s: %d events", fl.name, n)
	}
}

// An octopus merge whose git fails at any step answers 500 and moves no ref;
// the same merge succeeds once git works again.
func TestAMergeWhoseGitFailsMovesNothing(t *testing.T) {
	f, g := startFaulty(t)
	repo := f.seedThreeBranches()
	body := f.onTarget(repo, request("refs/heads/release/f1", "feature/a", "feature/b", "feature/c"))
	for _, fl := range []fault{
		{"an ancestry check", "merge-base", 1},
		{"the first fold", "merge-tree", 1},
		{"the accumulator commit", "hash-object", 1},
		{"the merge commit", "hash-object", 2},
		{"the ref update", "update-ref", 1},
	} {
		f.expectFailure(g, fl, repo, "POST", "/merges", body, "refs/heads/release/f1")
	}
	merged := f.merge(repo, 200, body)
	equal(t, "outcome", merged["outcome"], "merged")
	equal(t, "ref", f.ref(repo, "refs/heads/release/f1"), merged["sha"])
}

// A fast-forward and a rebuild read the parents of a head; a failed read is a 500.
func TestAFastForwardOrRebuildWhoseParentsCannotBeReadMovesNothing(t *testing.T) {
	f, g := startFaulty(t)
	repo := f.seedThreeBranches()
	f.expectFailure(g, fault{"fast-forward parents", "rev-list", 1}, repo, "POST", "/merges",
		f.onTarget(repo, request("refs/heads/release/ff", "feature/a")), "refs/heads/release/ff")

	f.merge(repo, 200, request("refs/heads/release/rb", "feature/a", "feature/b"))
	f.expectFailure(g, fault{"rebuild parents", "rev-list", 1}, repo, "POST", "/merges",
		f.onTarget(repo, rebuild(request("refs/heads/release/rb", "feature/a", "feature/c"))), "refs/heads/release/rb")
}

// A directed gitlink fold rewrites both sides and merges again; a git that
// fails in any of those steps answers 500.
func TestADirectedFoldWhoseGitFailsMovesNothing(t *testing.T) {
	f, g := startFaulty(t)
	repo := f.seedGitlinkConflict(false)
	body := f.onTarget(repo, directed(request("refs/heads/release/g1", "feature/left", "feature/right"), "sub", pinDirected))
	for _, fl := range []fault{
		{"reading ours", "ls-tree", 1},
		{"reading theirs", "ls-tree", 2},
		{"the parents of ours", "rev-list", 1},
		{"rewriting ours", "read-tree", 1},
		{"rewriting theirs", "read-tree", 2},
		{"the retried merge", "merge-tree", 2},
	} {
		f.expectFailure(g, fl, repo, "POST", "/merges", body, "refs/heads/release/g1")
	}
	equal(t, "outcome", f.merge(repo, 200, body)["outcome"], "merged")
}

// A version-pinned fold reads the three sides of the manifest and writes
// the decided one; a git that fails there answers 500.
func TestAVersionPinnedFoldWhoseGitFailsMovesNothing(t *testing.T) {
	f, g := startFaulty(t)
	repo := f.seedFileConflict("pom.xml",
		pom("demo", "2026.1005.191755", "1.4.0"),
		pom("demo", "2026.1006.55511", "1.4.10"),
		pom("demo-app", "2026.1006.64435", "1.4.2"))
	body := f.onTarget(repo, pinned(request("refs/heads/release/v1", "feature/left", "feature/right")))
	for _, fl := range []fault{
		{"reading a side", "cat-file", 3},
		{"writing the decided manifest", "hash-object", 1},
	} {
		f.expectFailure(g, fl, repo, "POST", "/merges", body, "refs/heads/release/v1")
	}
	equal(t, "outcome", f.merge(repo, 200, body)["outcome"], "merged")
}

// A commit, a branch read, a branch delete and a contains check answer 500
// when git fails under them, and change nothing.
func TestTheOtherWritesAndReadsAnswer500WhenGitFails(t *testing.T) {
	f, g := startFaulty(t)
	repo := f.seed()
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): x"))
	body["files"] = map[string]any{"a": "x"}
	f.expectFailure(g, fault{"writing the blobs", "hash-object", 1}, repo, "POST", "/commits", body, "refs/heads/release/1")
	f.expectFailure(g, fault{"building the tree", "read-tree", 1}, repo, "POST", "/commits", body, "refs/heads/release/1")
	f.expectFailure(g, fault{"reading the tip", "cat-file", 2}, repo, "GET", "/branches/main", nil, "refs/heads/main")
	f.expectFailure(g, fault{"deleting", "update-ref", 1}, repo, "DELETE", "/branches/release/1", nil, "refs/heads/release/1")
	f.expectFailure(g, fault{"the ancestry check", "merge-base", 1}, repo, "GET", "/contains?commit=main&in=release/1", nil, "refs/heads/main")
	f.expect(200, "POST", api+repo+"/commits", body)
}
