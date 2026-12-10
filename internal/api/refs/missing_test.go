package refs_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// logs sends the service's log to a buffer from now on.
func (f *fixture) logs() *bytes.Buffer {
	var b bytes.Buffer
	f.Deps.Log = slog.New(slog.NewTextHandler(&b, nil))
	return &b
}

// unreadable makes path unreadable to the service until the test ends.
func (f *fixture) unreadable(path string, mode os.FileMode) {
	f.t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = os.Chmod(path, mode) })
}

// What is not there stays the caller's mistake: 404 for a rev or object
// that is not there, 400 for one that is no commit.
func TestAMissingRevIsStillA404OrA400(t *testing.T) {
	f := start(t)
	id := f.seed()
	tree := strings.TrimSpace(f.git(id, "rev-parse", "main^{tree}"))
	missing := strings.Repeat("1", 40)

	f.expect(404, "POST", api+id+"/tags", tagBody("v1", "nothing", "x"))
	f.expect(400, "POST", api+id+"/tags", tagBody("v1", missing, "x"))
	f.expect(400, "POST", api+id+"/tags", tagBody("v1", tree, "x"))
	f.expect(404, "GET", api+id+"/contains?commit=nothing&in=main", nil)
	f.expect(404, "GET", api+id+"/contains?commit=main&in=nothing", nil)
	f.expect(404, "GET", api+id+"/contains?commit="+missing+"&in=main", nil)
	f.expect(400, "GET", api+id+"/contains?commit="+tree+"&in=main", nil)
	f.expect(404, "GET", api+id+"/branches/nothing", nil)
	body := f.onTip(id, commitBody("refs/heads/main", "test(qits-3358): x"))
	body["files"] = map[string]any{"a": "x"}
	body["parent"] = missing
	f.expect(404, "POST", api+id+"/commits", body)
	body["parent"] = tree
	f.expect(400, "POST", api+id+"/commits", body)
	equal(t, "merge", f.merge(id, 404, request("refs/heads/release/9", "nothing"))["error"], "no-such-source")
	// A symbolic ref to a ref that is not there names nothing.
	f.git(id, "symbolic-ref", "refs/heads/dangling", "refs/heads/none")
	f.expect(404, "GET", api+id+"/contains?commit=dangling&in=main", nil)
}

// A corrupt object, a directory that is no repository and refs or packs
// the service cannot read are a 500 with one log line that names the
// repository and git's error. They were a 400 or a 404 (qits-3358).
func TestAGitOrDiskFaultIsA500(t *testing.T) {
	f := start(t)
	expect500 := func(id, method, path string, body any) {
		t.Helper()
		log := f.logs()
		if status, out := f.call(method, api+id+path, body); status != 500 {
			t.Errorf("%s %s: status %d, want 500: %v", method, path, status, out)
		}
		lines := strings.Split(strings.TrimSpace(log.String()), "\n")
		if len(lines) != 1 || !strings.Contains(lines[0], "level=ERROR") || !strings.Contains(lines[0], "repository "+id) {
			t.Errorf("%s %s: log %q", method, path, log.String())
		}
		if strings.Contains(log.String(), f.system) {
			t.Errorf("%s %s: the log holds the caller's bearer", method, path)
		}
	}
	commitTo := func(ref, parent, expectedOld string) map[string]any {
		body := commitBody(ref, "test(qits-3358): x")
		body["files"] = map[string]any{"a": "x"}
		body["expectedOld"] = expectedOld
		if parent != "" {
			body["parent"] = parent
		}
		return body
	}

	// The seed commit's object no longer inflates: git finds it, then fails
	// to read it. release/1 moves on first to a commit that still reads.
	corrupt := f.seed()
	tip := f.ref(corrupt, "refs/heads/main")
	f.expect(200, "POST", api+corrupt+"/commits", commitTo("refs/heads/release/1", "", f.ref(corrupt, "refs/heads/release/1")))
	object := filepath.Join(f.Deps.Repos.Path(corrupt), "objects", tip[:2], tip[2:])
	_ = os.Chmod(object, 0o644)
	if err := os.WriteFile(object, []byte("not zlib"), 0o644); err != nil {
		t.Fatal(err)
	}
	expect500(corrupt, "POST", "/tags", tagBody("v1", "main", "x"))
	expect500(corrupt, "POST", "/tags", tagBody("v1", tip, "x"))
	expect500(corrupt, "GET", "/contains?commit=main&in=release/1", nil)
	expect500(corrupt, "GET", "/contains?commit=release/1&in=main", nil)
	expect500(corrupt, "GET", "/branches/main", nil)
	expect500(corrupt, "POST", "/commits", commitTo("refs/heads/main", "", tip))
	expect500(corrupt, "POST", "/merges", f.onTarget(corrupt, request("refs/heads/release/9", "main")))
	expect500(corrupt, "POST", "/merges", f.onTarget(corrupt, request("refs/heads/main", "release/1")))

	// A ref file that holds no sha: git ignores it with a warning.
	broken := f.seed()
	if err := os.WriteFile(filepath.Join(f.Deps.Repos.Path(broken), "refs", "heads", "bad"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	expect500(broken, "POST", "/tags", tagBody("v1", "bad", "x"))
	expect500(broken, "GET", "/contains?commit=main&in=bad", nil)
	expect500(broken, "POST", "/merges", f.onTarget(broken, request("refs/heads/release/9", "bad")))

	// The objects directory is gone: git no longer takes it for a repository.
	gone := f.seed()
	if err := os.RemoveAll(filepath.Join(f.Deps.Repos.Path(gone), "objects")); err != nil {
		t.Fatal(err)
	}
	expect500(gone, "GET", "/contains?commit=nothing&in=main", nil)

	// git lists an unreadable ref as no ref, without a word.
	refs := f.seed()
	refsTip := f.ref(refs, "refs/heads/main")
	refsFold := f.onTarget(refs, request("refs/heads/release/9", "release/1"))
	f.unreadable(filepath.Join(f.Deps.Repos.Path(refs), "refs", "heads"), 0o755)
	expect500(refs, "GET", "/branches/main", nil)
	expect500(refs, "GET", "/contains?commit=main&in=main", nil)
	expect500(refs, "GET", "/contains?commit="+refsTip+"&in=main", nil)
	expect500(refs, "POST", "/commits", commitTo("refs/heads/main", "", refsTip))
	expect500(refs, "POST", "/merges", refsFold)

	// An unreadable pack: git takes its objects for objects that are not there.
	pack := f.seed()
	tip = f.ref(pack, "refs/heads/main")
	packRelease := f.ref(pack, "refs/heads/release/1")
	f.git(pack, "repack", "-a", "-d", "-q")
	packs, err := filepath.Glob(filepath.Join(f.Deps.Repos.Path(pack), "objects", "pack", "*.pack"))
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs %v %v", packs, err)
	}
	f.unreadable(packs[0], 0o444)
	expect500(pack, "GET", "/contains?commit="+tip+"&in="+tip, nil)
	expect500(pack, "POST", "/tags", tagBody("v1", tip, "x"))
	expect500(pack, "POST", "/commits", commitTo("refs/heads/release/1", tip, packRelease))
	expect500(pack, "POST", "/merges", f.onTarget(pack, request("refs/heads/release/9", tip)))
}

// A HEAD git cannot read is no reason to delete a branch.
func TestABranchDeleteWhoseHeadCannotBeReadMovesNothing(t *testing.T) {
	f, g := startFaulty(t)
	repo := f.seed()
	f.expectFailure(g, fault{"reading HEAD", "symbolic-ref", 1}, repo, "DELETE", "/branches/release/1", nil, "refs/heads/release/1")
	f.expect(204, "DELETE", api+repo+"/branches/release/1", nil)
}
