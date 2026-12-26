package tagsgc_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/tagsgc"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// shot is where the fixture's commits keep their one baseline reference.
const shot = ".baselines/src/__screenshots__/shot.png.ref"

func digest(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name))) }

func ref(name string) string { return "sha256:" + digest(name) + " 12\n" }

func digests(names ...string) []string {
	out := []string{}
	for _, n := range names {
		out = append(out, digest(n))
	}
	slices.Sort(out)
	return out
}

// named says which of the fixture's baselines blobs are, for a failure.
func named(blobs []string) (names []string) {
	for _, n := range []string{"C0", "C1", "C8", "C9", "L1", "L2", "L3", "L4", "L5", "L6", "L7", "L8", "L9", "x", "y", "z"} {
		if slices.Contains(blobs, digest(n)) {
			names = append(names, n)
		}
	}
	return names
}

func (f *fx) baselines(t *testing.T, refs int, want ...string) {
	t.Helper()
	got, err := f.c.Baselines(context.Background(), pinned)
	if err != nil {
		t.Fatal(err)
	}
	if !got.GeneratedAt.Equal(now) || int(got.Refs) != refs || !reflect.DeepEqual(got.Blobs, digests(want...)) {
		t.Fatalf("%v, %d refs, %v; want %d refs, %v", got.GeneratedAt, got.Refs, named(got.Blobs), refs, want)
	}
}

// unread holds an answer to an UnreadError that says each of want.
func (f *fx) unread(t *testing.T, want ...string) {
	t.Helper()
	got, err := f.c.Baselines(context.Background(), pinned)
	var unread *tagsgc.UnreadError
	if !errors.As(err, &unread) || !reflect.DeepEqual(got, tagsgc.BaselinePins{}) {
		t.Fatalf("%+v %v", got, err)
	}
	for _, w := range want {
		if !strings.Contains(unread.Detail(), w) || strings.Contains(unread.Detail(), "\n") {
			t.Errorf("%q does not say %q in one line", unread.Detail(), w)
		}
	}
}

func deleteRef(t *testing.T, r *gitrepo.Repo, ref string) {
	t.Helper()
	if err := r.UpdateRef(context.Background(), "-d", ref); err != nil {
		t.Fatal(err)
	}
}

// commit puts a commit of these files on a branch of lib.
func (f *fx) commit(t *testing.T, branch string, files, links map[string]string) string {
	t.Helper()
	sha := testkit.Commit(t, f.lib, "", testkit.Text(files), links, "feat(qits-1): "+branch+"\n")
	testkit.SetRef(t, f.lib, "refs/heads/"+branch, sha)
	return sha
}

// Every reason keeps a release's baselines but its age (L5), and what
// nothing keeps (C0) goes. L1's release goes too, but v1.0.0 names it.
func TestBaselinesOfEveryKeptRef(t *testing.T) {
	f := setup(t)
	before := tags(t, f.lib)
	f.baselines(t, 12, "C1", "C8", "C9", "L1", "L2", "L3", "L4", "L6", "L7")
	if !reflect.DeepEqual(tags(t, f.lib), before) || len(f.bus.Take()) != 0 {
		t.Fatal("it changed something")
	}
	for tag, only := range map[string]string{
		"v1.0.0":     "L1", // no release tag: never deleted
		"2026.102.1": "L2", // PINNED_VERSION
		"2026.104.1": "L4", // IN_FLIGHT
		"2026.106.1": "L6", // NEWEST
	} {
		f := setup(t)
		deleteRef(t, f.lib, "refs/tags/"+tag)
		got, err := f.c.Baselines(context.Background(), pinned)
		if err != nil || slices.Contains(got.Blobs, digest(only)) {
			t.Errorf("without %s: %v %v", tag, named(got.Blobs), err)
		}
	}
}

// GITLINK: L3 goes once the wrapper pins it no more. C1 stays, because lib's
// main pins it.
func TestBaselinesFollowGitlinks(t *testing.T) {
	f := setup(t)
	w := testkit.Repo(t, f.repos, wrapID)
	testkit.SetRef(t, w, "refs/heads/main", testkit.Commit(t, w, "", testkit.Text(map[string]string{"a": "a\n"}), nil, "chore(platform): none\n"))
	f.baselines(t, 11, "C1", "C8", "C9", "L1", "L2", "L4", "L6", "L7")
}

// A young release keeps nothing through its gitlinks either, though the tag
// collection keeps the release it pins.
func TestAYoungReleasePinsNoBaseline(t *testing.T) {
	f := setup(t)
	next := func(parent, n, core string) string {
		return testkit.Commit(t, f.lib, parent, testkit.Text(map[string]string{shot: ref(n)}), map[string]string{"core": f.sha[core]}, "feat(qits-1): "+n+"\n")
	}
	l8 := next(f.sha["L7"], "L8", "C0")
	testkit.SetRef(t, f.lib, "refs/heads/main", next(l8, "L9", "C1"))
	deleteRef(t, f.lib, "refs/tags/2026.105.1")
	young := []string{"GIT_COMMITTER_NAME=qits", "GIT_COMMITTER_EMAIL=qits@local", "GIT_COMMITTER_DATE=" + now.Add(-time.Hour).Format(time.RFC3339)}
	if out, err := f.lib.RunEnv(context.Background(), young, nil, "tag", "-a", "-m", "young", "--", "2026.105.1", l8); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	rep, err := f.c.Collect(context.Background(), pinned, true)
	if err != nil || rep.Kept.Young != 1 || slices.ContainsFunc(rep.Deleted, func(d tagsgc.DeletedTag) bool { return d.Repository == "core" }) {
		t.Fatalf("%+v %v", rep, err)
	}
	f.baselines(t, 12, "C1", "C8", "C9", "L1", "L2", "L3", "L4", "L6", "L7", "L9")
}

// Every branch counts. Two files that name one blob, in one tree or in two,
// are one entry; a file that is no .ref, or outside .baselines, is none.
func TestBaselinesOfBranches(t *testing.T) {
	f := setup(t)
	base := []string{"C1", "C8", "C9", "L1", "L2", "L3", "L4", "L6", "L7"}
	files := map[string]string{
		".baselines/a.png.ref":       ref("x"),
		".baselines/deep/b.png.ref":  ref("x"),
		".baselines/other-size.ref":  strings.Replace(ref("x"), " 12", " 13", 1),
		".baselines/no-newline.ref":  strings.TrimSpace(ref("y")),
		".baselines/README.md":       "# not a reference\n",
		".baselines/ref":             "not one\n",
		"elsewhere/a.ref":            ref("z"),
		"nested/.baselines/deep.ref": ref("z"),
	}
	f.commit(t, "one", files, nil)
	f.baselines(t, 13, append(base, "x", "y")...)
	files["more"] = "the same .baselines in another tree\n"
	f.commit(t, "two", files, nil)
	f.baselines(t, 14, append(base, "x", "y")...)
	// Without the branches they are gone.
	deleteRef(t, f.lib, "refs/heads/one")
	deleteRef(t, f.lib, "refs/heads/two")
	f.baselines(t, 12, base...)
	// A tag of a file has no tree.
	blob, err := f.lib.Run(context.Background(), strings.NewReader("x"), "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	testkit.SetRef(t, f.lib, "refs/tags/a-file", strings.TrimSpace(string(blob)))
	f.baselines(t, 12, base...)
}

// The tag rule judges no tag of a repository without a row, so all stay.
func TestBaselinesOfARepositoryWithoutARow(t *testing.T) {
	f := setup(t)
	stray := f.bare(t, "0190a5b0-0000-7000-8000-0000000000e1")
	for n, r := range map[string]string{"x": "refs/tags/2026.101.1", "y": "refs/heads/main"} {
		testkit.SetRef(t, stray, r, testkit.Commit(t, stray, "", testkit.Text(map[string]string{shot: ref(n)}), nil, "feat(qits-1): "+n+"\n"))
	}
	f.baselines(t, 14, "C1", "C8", "C9", "L1", "L2", "L3", "L4", "L6", "L7", "x", "y")
	testkit.Unreadable(t, f.repos, stray.ID)
	f.unread(t, stray.ID)
}

func TestNoBaselinesIsAnEmptyList(t *testing.T) {
	f := setup(t)
	for _, id := range []string{libID, coreID} {
		if err := f.rows.Delete(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.repos.Delete(id); err != nil {
			t.Fatal(err)
		}
	}
	f.baselines(t, 1)
	f.c.Now = nil
	if got, err := f.c.Baselines(context.Background(), nil); err != nil || got.Blobs == nil || time.Since(got.GeneratedAt) > time.Minute {
		t.Fatalf("%+v %v", got, err)
	}
}

// Refs that move while they are read leave no gap and no error. git is a
// script that merges a branch and deletes it around the first list of the
// refs, which so shows neither; that also moves a tag that was judged to go
// and makes a new one.
func TestRefsThatMoveWhileRead(t *testing.T) {
	f := setup(t)
	commit := func(n string) string {
		return testkit.Commit(t, f.lib, f.sha["L7"], testkit.Text(map[string]string{shot: ref(n)}), nil, "feat(qits-1): "+n+"\n")
	}
	x, y, z := commit("x"), commit("y"), commit("z")
	testkit.SetRef(t, f.lib, "refs/heads/feature", x)
	script := filepath.Join(t.TempDir(), "git")
	once := filepath.Join(t.TempDir(), "once")
	body := fmt.Sprintf(`#!/bin/sh
case "$*" in
*%[1]s.git*"refs/heads refs/tags")
  if mkdir %[2]s 2>/dev/null; then
    git --git-dir="$PWD" update-ref -d refs/heads/feature || exit 9
    git "$@" || exit 9
    git --git-dir="$PWD" update-ref refs/heads/main %[3]s || exit 9
    git --git-dir="$PWD" update-ref refs/tags/2026.101.1 %[4]s || exit 9
    git --git-dir="$PWD" update-ref refs/tags/2026.950.1 %[5]s || exit 9
    exit 0
  fi ;;
esac
exec git "$@"
`, libID, once, x, y, z)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	f.repos.Git = script
	f.baselines(t, 14, "C1", "C8", "C9", "L1", "L2", "L3", "L4", "L6", "L7", "x", "y", "z")
	if _, err := os.Stat(once); err != nil {
		t.Fatal(err)
	}
}

// A .ref file that is no reference is an error that names it.
func TestAMalformedReference(t *testing.T) {
	good := strings.TrimSpace(ref("x"))
	for name, text := range map[string]string{
		"empty":          "",
		"no size":        "sha256:" + digest("x") + "\n",
		"a short hash":   "sha256:" + digest("x")[1:] + " 12\n",
		"upper case":     "sha256:" + strings.ToUpper(digest("x")) + " 12\n",
		"another hash":   "sha512:" + digest("x") + " 12\n",
		"two lines":      ref("x") + ref("y"),
		"a bad size":     good + "x\n",
		"more than ever": good + strings.Repeat(" ", 300) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.commit(t, "side", map[string]string{shot: text}, nil)
			f.unread(t, "lib: could not read refs/heads/side:"+shot)
		})
	}
}

// What cannot be read is an error that names it, never a shorter list.
func TestUnreadableBaselines(t *testing.T) {
	ctx := context.Background()
	object := func(t *testing.T, r *gitrepo.Repo, rev string) string {
		t.Helper()
		out, err := r.Run(ctx, nil, "rev-parse", rev)
		if err != nil {
			t.Fatal(err)
		}
		sha := strings.TrimSpace(string(out))
		return filepath.Join(r.Dir, "objects", sha[:2], sha[2:])
	}
	remove := func(rev string) func(*testing.T, *fx) {
		return func(t *testing.T, f *fx) {
			f.commit(t, "side", map[string]string{shot: ref("x"), "only": "x\n"}, nil)
			if err := os.Remove(object(t, f.lib, rev)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		spoil func(*testing.T, *fx)
		want  []string
	}{
		"no bare": {func(t *testing.T, f *fx) { f.row(t, "0190a5b0-0000-7000-8000-0000000000d1", "gone", "", "") },
			[]string{"gone: could not read its tags or gitlinks"}},
		"an unreadable repository": {func(t *testing.T, f *fx) { testkit.Unreadable(t, f.repos, coreID) },
			[]string{"core: could not read its tags or gitlinks"}},
		"two of them": {func(t *testing.T, f *fx) {
			testkit.Unreadable(t, f.repos, coreID)
			testkit.Unreadable(t, f.repos, libID)
		}, []string{"core: could not", "lib: could not"}},
		"a kept release without a tree": {func(t *testing.T, f *fx) {
			blob, err := f.core.Run(ctx, strings.NewReader("x"), "hash-object", "-w", "--stdin")
			if err != nil {
				t.Fatal(err)
			}
			testkit.SetRef(t, f.core, "refs/tags/2026.999.1", strings.TrimSpace(string(blob)))
		}, []string{"core: could not read the gitlinks of 2026.999.1"}},
		"a broken ref": {func(t *testing.T, f *fx) {
			if err := os.WriteFile(filepath.Join(f.lib.Dir, "refs", "heads", "bad"), []byte("garbage\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, []string{"lib: could not list its branches and tags", "refs/heads/bad"}},
		"a commit that is gone":  {remove("side"), []string{"lib: could not list its branches and tags"}},
		"a tree that is gone":    {remove("side^{tree}"), []string{"lib: could not read refs/heads/side", "missing"}},
		"no .baselines tree":     {remove("side:.baselines"), []string{"lib: could not read .baselines of refs/heads/side"}},
		"no tree below it":       {remove("side:.baselines/src"), []string{"lib: could not read .baselines of refs/heads/side"}},
		"a reference is missing": {remove("side:" + shot), []string{"lib: could not read refs/heads/side:" + shot, "missing"}},
		"a corrupt reference": {func(t *testing.T, f *fx) {
			f.commit(t, "side", map[string]string{shot: ref("x")}, nil)
			path := object(t, f.lib, "side:"+shot)
			_ = os.Chmod(path, 0o644)
			if err := os.WriteFile(path, []byte("not zlib"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, []string{"lib: could not read refs/heads/side:" + shot}},
		"a malformed tree": {func(t *testing.T, f *fx) {
			tree, err := f.lib.Run(ctx, strings.NewReader("no tree"), "hash-object", "-t", "tree", "--literally", "-w", "--stdin")
			if err != nil {
				t.Fatal(err)
			}
			commit := fmt.Sprintf("tree %s\nauthor q <q@q> 0 +0000\ncommitter q <q@q> 0 +0000\n\nx\n", strings.TrimSpace(string(tree)))
			sha, err := f.lib.Run(ctx, strings.NewReader(commit), "hash-object", "-t", "commit", "-w", "--stdin")
			if err != nil {
				t.Fatal(err)
			}
			testkit.SetRef(t, f.lib, "refs/heads/side", strings.TrimSpace(string(sha)))
		}, []string{"lib: could not read refs/heads/side", "its tree is malformed"}},
		".baselines a file": {func(t *testing.T, f *fx) { f.commit(t, "side", map[string]string{".baselines": "x\n"}, nil) },
			[]string{"lib: could not read refs/heads/side", ".baselines is not a directory"}},
		".baselines a submodule": {func(t *testing.T, f *fx) { f.commit(t, "side", nil, map[string]string{".baselines": f.sha["C1"]}) },
			[]string{"lib: could not read refs/heads/side", ".baselines is not a directory"}},
		"a reference that is a submodule": {func(t *testing.T, f *fx) { f.commit(t, "side", nil, map[string]string{shot: f.sha["C1"]}) },
			[]string{"lib: could not read refs/heads/side:" + shot}},
		"no store": {func(t *testing.T, f *fx) {
			if err := os.Chmod(f.repos.Root, 0o311); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(f.repos.Root, 0o755) })
		}, []string{"could not list the repositories on disk"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			c.spoil(t, f)
			f.unread(t, c.want...)
		})
	}
}

func TestBaselinesWithADatabaseFault(t *testing.T) {
	f := setup(t)
	f.db.broken.Store(true)
	_, err := f.c.Baselines(context.Background(), pinned)
	var unread *tagsgc.UnreadError
	if !errors.Is(err, errDown) || errors.As(err, &unread) {
		t.Fatal(err)
	}
}

// A caller who leaves ends it, and the error says so.
func TestBaselinesOfACallerWhoLeft(t *testing.T) {
	f := setup(t)
	ctx, leave := context.WithCancel(context.Background())
	script := filepath.Join(t.TempDir(), "git")
	started := filepath.Join(t.TempDir(), "started")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncase \"$*\" in *--batch) touch "+started+"; exec sleep 30;; esac\nexec git \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.repos.Git = script
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				leave()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if _, err := f.c.Baselines(ctx, pinned); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
