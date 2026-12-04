package testkit

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// Ident is who the seeded commits belong to, at a fixed time, so their shas
// are stable: the Java githost's provider states use the same.
var Ident = []string{
	"GIT_AUTHOR_NAME=qits contract", "GIT_AUTHOR_EMAIL=contract@qits.test", "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
	"GIT_COMMITTER_NAME=qits contract", "GIT_COMMITTER_EMAIL=contract@qits.test", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
}

// Commit writes a commit on top of parent ("" for a root commit) whose tree
// is parent's with files written (path -> content) and gitlinks pinned
// (path -> sha), and returns its sha. No ref moves.
func Commit(t testing.TB, repo *gitrepo.Repo, parent string, files map[string][]byte, gitlinks map[string]string, message string) string {
	t.Helper()
	ctx := context.Background()
	index := filepath.Join(t.TempDir(), "index")
	env := []string{"GIT_INDEX_FILE=" + index}
	run := func(stdin []byte, args ...string) string {
		t.Helper()
		var in *bytes.Reader
		if stdin != nil {
			in = bytes.NewReader(stdin)
		}
		var out []byte
		var err error
		if in == nil {
			out, err = repo.RunEnv(ctx, append(env, Ident...), nil, args...)
		} else {
			out, err = repo.RunEnv(ctx, append(env, Ident...), in, args...)
		}
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	if parent != "" {
		run(nil, "read-tree", parent)
	} else {
		_ = os.Remove(index)
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		blob := run(files[p], "hash-object", "-w", "--stdin")
		run(nil, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+p)
	}
	for p, sha := range gitlinks {
		run(nil, "update-index", "--add", "--cacheinfo", "160000,"+sha+","+p)
	}
	tree := run(nil, "write-tree")
	args := []string{"commit-tree", tree, "-m", strings.TrimSuffix(message, "\n")}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return run(nil, args...)
}

// Text turns path -> text into path -> bytes.
func Text(files map[string]string) map[string][]byte {
	out := make(map[string][]byte, len(files))
	for k, v := range files {
		out[k] = []byte(v)
	}
	return out
}

// SetRef points ref at sha, creating it.
func SetRef(t testing.TB, repo *gitrepo.Repo, ref, sha string) {
	t.Helper()
	if _, err := repo.Run(context.Background(), nil, "update-ref", ref, sha); err != nil {
		t.Fatal(err)
	}
}
