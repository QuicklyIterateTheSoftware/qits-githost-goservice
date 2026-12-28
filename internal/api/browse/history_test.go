package browse_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/browse"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	nameindex "qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// history writes commits straight into one bare repository.
type history struct {
	t    *testing.T
	repo *gitrepo.Repo
}

func (f *fixture) history(t *testing.T) *history {
	t.Helper()
	id := newID()
	f.create(t, id)
	return &history{t: t, repo: testkit.Repo(t, f.Deps.Repos, id)}
}

func (h *history) git(stdin []byte, env []string, args ...string) string {
	h.t.Helper()
	var in *bytes.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	var out []byte
	var err error
	if in == nil {
		out, err = h.repo.RunEnv(context.Background(), append(env, testkit.Ident...), nil, args...)
	} else {
		out, err = h.repo.RunEnv(context.Background(), append(env, testkit.Ident...), in, args...)
	}
	if err != nil {
		h.t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// commit writes a commit on parents (the first one's tree, changed): each
// file is written, or removed when its content is nil; each gitlink pinned.
func (h *history) commit(parents []string, files map[string][]byte, gitlinks map[string]string, message string) string {
	h.t.Helper()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(h.t.TempDir(), "index")}
	if len(parents) > 0 {
		h.git(nil, env, "read-tree", parents[0])
	}
	for p, data := range files {
		if data == nil {
			h.git([]byte("0 "+gitrepo.ZeroSHA+"\t"+p+"\n"), env, "update-index", "--index-info")
			continue
		}
		blob := h.git(data, env, "hash-object", "-w", "--stdin")
		h.git(nil, env, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+p)
	}
	for p, sha := range gitlinks {
		h.git(nil, env, "update-index", "--add", "--cacheinfo", "160000,"+sha+","+p)
	}
	args := []string{"commit-tree", h.git(nil, env, "write-tree"), "-m", message}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return h.git(nil, env, args...)
}

func (h *history) ref(name, sha string) { testkit.SetRef(h.t, h.repo, "refs/heads/"+name, sha) }

func text(s string) []byte { return []byte(s) }

func get(m map[string]any, key string) any { return m[key] }

func list(v any) []map[string]any {
	var out []map[string]any
	for _, e := range v.([]any) {
		out = append(out, e.(map[string]any))
	}
	return out
}

func strs(v any) []string {
	out := []string{}
	for _, e := range v.([]any) {
		out = append(out, e.(string))
	}
	return out
}

func TestBranchesStandAgainstTheMainBranch(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	root := h.commit(nil, map[string][]byte{"README.md": text("one\n")}, nil, "feat(qits-1): root")
	main := h.commit([]string{root}, map[string][]byte{"README.md": text("two\n")}, nil, "feat(qits-1): main")
	b1 := h.commit([]string{root}, map[string][]byte{"a.txt": text("a\n")}, nil, "feat(qits-2): a")
	b2 := h.commit([]string{b1}, map[string][]byte{"b.txt": text("b\n")}, nil, "feat(qits-2): b")
	h.ref("main", main)
	h.ref("feature/two", b2)
	h.ref("same", main)

	body := f.getJSON(t, api+h.repo.ID+"/branches", 200)
	got := list(body["branches"])
	want := []map[string]any{
		{"name": "feature/two", "sha": b2, "parent": "main", "ahead": 2.0, "behind": 1.0, "canCleanup": false},
		{"name": "main", "sha": main, "parent": nil, "ahead": nil, "behind": nil, "canCleanup": false},
		// Nothing ahead, but the stand-in cannot say what qits-workspaces
		// holds on it: no cleanup.
		{"name": "same", "sha": main, "parent": "main", "ahead": 0.0, "behind": 0.0, "canCleanup": false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("branches: %v\nwant %v", got, want)
	}

	// The repository row's main branch counts over HEAD's.
	rows := &repositories.Rows{DB: f.Deps.DB}
	mainBranch := "feature/two"
	if _, err := rows.Upsert(context.Background(), h.repo.ID, repositories.Input{ProjectID: newID(), ProjectSlug: "p", MainBranch: &mainBranch}); err != nil {
		t.Fatal(err)
	}
	got = list(f.getJSON(t, api+h.repo.ID+"/branches", 200)["branches"])
	if got[0]["parent"] != nil || got[1]["parent"] != "feature/two" || got[1]["ahead"] != 1.0 || got[1]["behind"] != 2.0 {
		t.Fatalf("against the row's main branch: %v", got)
	}

	// No main branch to count against: the parent stays, the counts are null.
	empty := f.history(t)
	empty.ref("lonely", empty.commit(nil, map[string][]byte{"x": text("x\n")}, nil, "feat(qits-1): x"))
	got = list(f.getJSON(t, api+empty.repo.ID+"/branches", 200)["branches"])
	if len(got) != 1 || got[0]["parent"] != "main" || got[0]["ahead"] != nil || len(got[0]["sha"].(string)) != 40 {
		t.Fatalf("without a main branch: %v", got)
	}
	f.wantError(t, api+newID()+"/branches", 404, "no-such-repository")
	f.wantError(t, api+"-bad/branches", 400, "")
}

// lookup is a qits-workspaces that answers per branch.
type lookup struct {
	cleanable map[string]bool
	err       error
	asked     []string
}

func (l *lookup) HasChildren(context.Context, string, string) (bool, error) { return false, l.err }

func (l *lookup) Cleanable(_ context.Context, _, branch string) (bool, error) {
	l.asked = append(l.asked, branch)
	return l.cleanable[branch], l.err
}

// canCleanup is qits-workspaces' rule over the branches: not the main
// branch, nothing ahead of it, and qits-workspaces lets it go. A lookup
// that fails says no.
func TestBranchesSayWhichCanBeCleanedUp(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	root := h.commit(nil, map[string][]byte{"README.md": text("one\n")}, nil, "feat(qits-1): root")
	ahead := h.commit([]string{root}, map[string][]byte{"a.txt": text("a\n")}, nil, "feat(qits-2): a")
	h.ref("main", root)
	for _, b := range []string{"merged", "held", "ahead", "-dash"} {
		h.ref(b, root)
	}
	h.ref("ahead", ahead)
	l := &lookup{cleanable: map[string]bool{"merged": true, "ahead": true, "main": true, "-dash": true}}
	f.Deps.Workspaces = l
	can := func() map[string]any {
		out := map[string]any{}
		for _, b := range list(f.getJSON(t, api+h.repo.ID+"/branches", 200)["branches"]) {
			out[b["name"].(string)] = b["canCleanup"]
		}
		return out
	}
	want := map[string]any{"-dash": false, "ahead": false, "held": false, "main": false, "merged": true}
	if got := can(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	// Only a branch with nothing ahead is asked about; never main.
	if !slices.Equal(l.asked, []string{"held", "merged"}) {
		t.Fatalf("asked %v", l.asked)
	}
	l.err = errors.New("qits-workspaces is down")
	if got := can(); got["merged"] != false {
		t.Fatalf("a failed lookup: %v", got)
	}
}

// The counts are git's own: each branch stands against main as
// `rev-list --left-right --count main...branch` says, an unrelated history
// included.
func TestBranchCountsAreRevListsOwn(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	root := h.commit(nil, map[string][]byte{"README.md": text("one\n")}, nil, "feat(qits-1): root")
	m1 := h.commit([]string{root}, map[string][]byte{"README.md": text("two\n")}, nil, "feat(qits-1): m1")
	m2 := h.commit([]string{m1}, map[string][]byte{"README.md": text("three\n")}, nil, "feat(qits-1): m2")
	a1 := h.commit([]string{m2}, map[string][]byte{"a": text("a\n")}, nil, "feat(qits-2): a1")
	a2 := h.commit([]string{a1}, map[string][]byte{"a": text("aa\n")}, nil, "feat(qits-2): a2")
	d1 := h.commit([]string{m1}, map[string][]byte{"d": text("d\n")}, nil, "feat(qits-3): d1")
	u1 := h.commit(nil, map[string][]byte{"u": text("u\n")}, nil, "feat(qits-4): u1")
	merge := h.commit([]string{d1, u1}, map[string][]byte{"e": text("e\n")}, nil, "feat(qits-3): merge")
	u2 := h.commit([]string{u1}, map[string][]byte{"u": text("uu\n")}, nil, "feat(qits-4): u2")
	h.ref("main", m2)
	branches := map[string]string{"ahead": a2, "behind": root, "diverged": merge, "equal": m2, "unrelated": u2}
	for name, sha := range branches {
		h.ref(name, sha)
	}

	got := map[string]map[string]any{}
	for _, b := range list(f.getJSON(t, api+h.repo.ID+"/branches", 200)["branches"]) {
		got[b["name"].(string)] = b
	}
	for name, sha := range branches {
		f := strings.Fields(h.git(nil, nil, "rev-list", "--left-right", "--count", m2+"..."+sha, "--"))
		behind, _ := strconv.ParseFloat(f[0], 64)
		ahead, _ := strconv.ParseFloat(f[1], 64)
		if got[name]["ahead"] != ahead || got[name]["behind"] != behind {
			t.Errorf("%s: ahead %v behind %v, rev-list says %v %v", name, got[name]["ahead"], got[name]["behind"], ahead, behind)
		}
	}
	if b := got["unrelated"]; b["ahead"] != 2.0 || b["behind"] != 3.0 {
		t.Errorf("unrelated: %v", b)
	}
	if b := got["diverged"]; b["ahead"] != 3.0 || b["behind"] != 1.0 {
		t.Errorf("diverged: %v", b)
	}
}

// countingGit is a git that writes a line to the returned file each time it
// starts, then runs the real git; with failRevList, a rev-list fails.
func countingGit(t *testing.T, failRevList bool) (git, calls string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	fail := ""
	if failRevList {
		fail = `for a; do [ "$a" = rev-list ] && { echo "rev-list refused" >&2; exit 1; }; done` + "\n"
	}
	git = filepath.Join(dir, "git")
	script := "#!/bin/sh\necho \"$*\" >> '" + calls + "'\n" + fail + "exec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(git, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return git, calls
}

// One listing starts the same gits for 2 branches as for 50 (qits-5180):
// one walk counts them all.
func TestABranchListingStartsTheSameGitsForAnyNumberOfBranches(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	root := h.commit(nil, map[string][]byte{"README.md": text("one\n")}, nil, "feat(qits-1): root")
	h.ref("main", root)
	h.ref("b-0", h.commit([]string{root}, map[string][]byte{"b": text("0\n")}, nil, "feat(qits-2): 0"))
	started := func() int {
		git, calls := countingGit(t, false)
		real := f.Deps.Repos.Git
		f.Deps.Repos.Git = git
		defer func() { f.Deps.Repos.Git = real }()
		f.getJSON(t, api+h.repo.ID+"/branches", 200)
		data, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "\n")
	}
	few := started()
	for i := 1; i < 50; i++ {
		h.ref("b-"+strconv.Itoa(i), h.commit([]string{root}, map[string][]byte{"b": text(strconv.Itoa(i) + "\n")}, nil, "feat(qits-2): b"))
	}
	if many := started(); many != few || few > 4 {
		t.Fatalf("2 branches start %d gits, 51 start %d", few, many)
	}
	if n := len(list(f.getJSON(t, api+h.repo.ID+"/branches", 200)["branches"])); n != 51 {
		t.Fatalf("%d branches", n)
	}
}

// A walk that fails is a 500, never a branch with null counts.
func TestAFailingWalkFailsTheBranchListing(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	root := h.commit(nil, map[string][]byte{"README.md": text("one\n")}, nil, "feat(qits-1): root")
	h.ref("main", root)
	h.ref("other", root)
	git, _ := countingGit(t, true)
	real := f.Deps.Repos.Git
	f.Deps.Repos.Git = git
	defer func() { f.Deps.Repos.Git = real }()
	if res, body := f.get(t, api+h.repo.ID+"/branches"); res.StatusCode != 500 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}

func TestTheCommitLogReadsABranchAgainstItsParent(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	root := h.commit(nil, map[string][]byte{"README.md": text("one\n")}, nil, "feat(qits-1): root")
	main := h.commit([]string{root}, map[string][]byte{"README.md": text("two\n")}, nil, "feat(qits-1): main")
	b1 := h.commit([]string{root}, map[string][]byte{"a.txt": text("a\n"), "c.txt": text("c\n")}, nil, "feat(qits-2): a")
	merge := h.commit([]string{b1, main}, map[string][]byte{"README.md": text("two\n")}, nil, "Merge main")
	h.ref("main", main)
	h.ref("feature", merge)
	id := h.repo.ID

	body := f.getJSON(t, api+id+"/commits?branch=feature", 200)
	if body["branch"] != "feature" || body["parent"] != "main" || body["truncated"] != false {
		t.Fatalf("log: %v", body)
	}
	commits := list(body["commits"])
	if len(commits) != 2 || commits[0]["hash"] != merge || commits[1]["hash"] != b1 {
		t.Fatalf("main..feature: %v", commits)
	}
	if got := strs(commits[0]["parents"]); !reflect.DeepEqual(got, []string{b1, main}) || len(strs(commits[0]["files"])) != 0 {
		t.Fatalf("the merge: %v", commits[0])
	}
	c := commits[1]
	if !reflect.DeepEqual(strs(c["files"]), []string{"a.txt", "c.txt"}) || c["message"] != "feat(qits-2): a" ||
		c["author"] != "qits contract" || c["email"] != "contract@qits.test" || !strings.HasPrefix(c["date"].(string), "2026-01-01T00:00:00") ||
		c["fold"] != false || !strings.HasPrefix(b1, c["shortHash"].(string)) || !reflect.DeepEqual(strs(c["parents"]), []string{root}) {
		t.Fatalf("a commit: %v", c)
	}

	// The main branch is its whole history.
	body = f.getJSON(t, api+id+"/commits?branch=main", 200)
	if body["parent"] != nil || len(list(body["commits"])) != 2 || len(strs(list(body["commits"])[1]["parents"])) != 0 {
		t.Fatalf("main: %v", body)
	}
	// A named parent is a range: root..main.
	body = f.getJSON(t, api+id+"/commits?branch="+main+"&parent="+root, 200)
	if body["parent"] != root || len(list(body["commits"])) != 1 || list(body["commits"])[0]["hash"] != main {
		t.Fatalf("a range: %v", body)
	}
	// limit cuts and says so.
	body = f.getJSON(t, api+id+"/commits?branch=feature&limit=1", 200)
	if body["truncated"] != true || len(list(body["commits"])) != 1 {
		t.Fatalf("limit: %v", body)
	}
	f.wantError(t, api+id+"/commits?branch=absent", 404, "no-such-rev")
	f.wantError(t, api+id+"/commits?branch=main&parent=absent", 404, "no-such-rev")
	for _, q := range []string{"", "?branch=-x", "?branch=main&parent=--all", "?branch=main&limit=0", "?branch=main&limit=1001", "?branch=a..b"} {
		f.wantError(t, api+id+"/commits"+q, 400, "")
	}
}

func TestChangesAndDiffsReadACommitAgainstItsBase(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	moved := strings.Repeat("a line that stays the same\n", 20)
	root := h.commit(nil, map[string][]byte{"README.md": text("one\n"), "old.txt": text(moved), "gone.txt": text("bye\n")}, nil, "feat(qits-1): root")
	pin := strings.Repeat("ab", 20)
	next := h.commit([]string{root}, map[string][]byte{
		"README.md": text("two\n"), "new.txt": text("new\n"), "gone.txt": nil, "old.txt": nil, "moved.txt": text(moved),
	}, map[string]string{"sub": pin}, "feat(qits-1): next")
	other := h.commit(nil, map[string][]byte{"other.txt": text("o\n")}, nil, "feat(qits-1): other root")
	merge := h.commit([]string{next, other}, map[string][]byte{"other.txt": text("o\n")}, nil, "Merge other")
	h.ref("main", merge)
	id := h.repo.ID

	body := f.getJSON(t, api+id+"/commits/"+next+"/changes", 200)
	if body["commit"] != next || body["parent"] != root || body["truncated"] != false || body["total"] != 5.0 {
		t.Fatalf("changes: %v", body)
	}
	byPath := map[string]map[string]any{}
	for _, c := range list(body["files"]) {
		byPath[c["path"].(string)] = c
	}
	readme := strings.TrimSpace(h.git(nil, nil, "rev-parse", root+":README.md"))
	want := map[string]map[string]any{
		"README.md": {"path": "README.md", "oldPath": nil, "changeType": "MODIFIED", "oldMode": "100644", "newMode": "100644",
			"oldSha": readme, "newSha": h.git(nil, nil, "rev-parse", next+":README.md"), "submodule": nil},
		"new.txt": {"path": "new.txt", "oldPath": nil, "changeType": "ADDED", "oldMode": nil, "newMode": "100644",
			"oldSha": nil, "newSha": h.git(nil, nil, "rev-parse", next+":new.txt"), "submodule": nil},
		"gone.txt": {"path": "gone.txt", "oldPath": nil, "changeType": "DELETED", "oldMode": "100644", "newMode": nil,
			"oldSha": h.git(nil, nil, "rev-parse", root+":gone.txt"), "newSha": nil, "submodule": nil},
		"moved.txt": {"path": "moved.txt", "oldPath": "old.txt", "changeType": "RENAMED", "oldMode": "100644", "newMode": "100644",
			"oldSha": h.git(nil, nil, "rev-parse", root+":old.txt"), "newSha": h.git(nil, nil, "rev-parse", next+":moved.txt"), "submodule": nil},
		"sub": {"path": "sub", "oldPath": nil, "changeType": "ADDED", "oldMode": nil, "newMode": "160000", "oldSha": nil, "newSha": pin,
			"submodule": map[string]any{"repositoryName": nil, "name": nil, "oldSha": nil, "newSha": pin,
				"detail": "The fold does not declare this path as a submodule"}},
	}
	if !reflect.DeepEqual(byPath, want) {
		t.Fatalf("files: %v\nwant %v", byPath, want)
	}

	// A root commit reads against the empty tree, with no parent.
	body = f.getJSON(t, api+id+"/commits/"+root+"/changes", 200)
	if body["parent"] != nil || body["total"] != 3.0 {
		t.Fatalf("root: %v", body)
	}
	// A merge reads against its first parent, never an empty answer.
	body = f.getJSON(t, api+id+"/commits/main/changes", 200)
	if body["commit"] != "main" || body["parent"] != next || body["total"] != 1.0 {
		t.Fatalf("merge: %v", body)
	}
	// A named base, the empty tree included, is a range.
	body = f.getJSON(t, api+id+"/commits/"+next+"/changes?parent="+browse.EmptyTree, 200)
	if body["parent"] != browse.EmptyTree || body["total"] != 4.0 {
		t.Fatalf("against the empty tree: %v", body)
	}
	body = f.getJSON(t, api+id+"/commits/"+merge+"/changes?parent="+root, 200)
	if body["parent"] != root || body["total"] != 6.0 {
		t.Fatalf("a range: %v", body)
	}

	// One file's patch.
	body = f.getJSON(t, api+id+"/commits/"+next+"/diff?path=README.md", 200)
	if body["path"] != "README.md" || body["changeType"] != "MODIFIED" || body["truncated"] != false ||
		!strings.Contains(body["diff"].(string), "-one\n+two\n") {
		t.Fatalf("diff: %v", body)
	}
	for path, kind := range map[string]string{"new.txt": "ADDED", "gone.txt": "DELETED", "absent.txt": "MODIFIED"} {
		if got := f.getJSON(t, api+id+"/commits/"+next+"/diff?path="+path, 200)["changeType"]; got != kind {
			t.Errorf("%s: %v, want %s", path, got, kind)
		}
	}
	if got := f.getJSON(t, api+id+"/commits/"+next+"/diff?path=absent.txt", 200)["diff"]; got != "" {
		t.Errorf("an untouched path: %q", got)
	}

	// Without oldPath a renamed file reads as added; with it, as the rename.
	if got := f.getJSON(t, api+id+"/commits/"+next+"/diff?path=moved.txt", 200); got["changeType"] != "ADDED" || got["oldPath"] != nil {
		t.Errorf("a rename without oldPath: %v", got)
	}
	if got := f.getJSON(t, api+id+"/commits/"+next+"/diff?path=moved.txt&oldPath=old.txt", 200); got["changeType"] != "RENAMED" ||
		got["oldPath"] != "old.txt" || got["path"] != "moved.txt" || got["truncated"] != false {
		t.Errorf("a pure rename: %v", got)
	}
	// oldPath equal to path, or naming no rename, changes nothing.
	if got := f.getJSON(t, api+id+"/commits/"+next+"/diff?path=README.md&oldPath=README.md", 200); got["changeType"] != "MODIFIED" || got["oldPath"] != nil {
		t.Errorf("oldPath equal to path: %v", got)
	}
	if got := f.getJSON(t, api+id+"/commits/"+next+"/diff?path=README.md&oldPath=new.txt", 200); got["changeType"] == "RENAMED" || got["oldPath"] != nil {
		t.Errorf("oldPath that is no rename: %v", got)
	}
	for _, q := range []string{"&oldPath=-x", "&oldPath=../x", "&oldPath=/etc/passwd", "&oldPath="} {
		f.wantError(t, api+id+"/commits/"+next+"/diff?path=moved.txt"+q, 400, "")
	}

	f.wantError(t, api+id+"/commits/"+strings.Repeat("0", 40)+"/changes", 404, "no-such-rev")
	f.wantError(t, api+id+"/commits/"+next+"/changes?parent=absent", 404, "no-such-rev")
	f.wantError(t, api+id+"/commits/"+next+"/diff?path=README.md&parent=absent", 404, "no-such-rev")
	f.wantError(t, api+newID()+"/commits/"+next+"/changes", 404, "no-such-repository")
	for _, q := range []string{"/commits/-x/changes", "/commits/main/changes?parent=-x", "/commits/main/diff",
		"/commits/main/diff?path=-x", "/commits/main/diff?path=../x", "/commits/main/diff?path=/etc/passwd"} {
		f.wantError(t, api+id+q, 400, "")
	}
}

func TestTheCapsCutAndSaySo(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	files := map[string][]byte{"big.txt": bytes.Repeat([]byte("0123456789abcdef\n"), browse.MaxDiffBytes/17+10)}
	for i := range browse.MaxChangedFiles + 1 {
		files[fmt.Sprintf("f/%04d", i)] = []byte{byte(i), byte(i >> 8)}
	}
	c := h.commit(nil, files, nil, "feat(qits-1): many")
	h.ref("main", c)
	id := h.repo.ID

	body := f.getJSON(t, api+id+"/commits/"+c+"/changes", 200)
	if body["truncated"] != true || body["total"] != float64(browse.MaxChangedFiles+2) || len(list(body["files"])) != browse.MaxChangedFiles {
		t.Fatalf("changes: truncated %v total %v files %d", body["truncated"], body["total"], len(list(body["files"])))
	}
	// qits-4002: the rest of the list, read from an offset, is the files past the first page.
	first := list(body["files"])
	body = f.getJSON(t, api+id+"/commits/"+c+"/changes?offset="+strconv.Itoa(browse.MaxChangedFiles), 200)
	rest := list(body["files"])
	if body["truncated"] != false || body["total"] != float64(browse.MaxChangedFiles+2) || len(rest) != 2 {
		t.Fatalf("changes from the offset: truncated %v total %v files %d", body["truncated"], body["total"], len(rest))
	}
	seen := map[any]bool{}
	for _, file := range append(first, rest...) {
		path := file["path"]
		if seen[path] {
			t.Fatalf("changes: %v is on both pages", path)
		}
		seen[path] = true
	}
	if len(seen) != browse.MaxChangedFiles+2 {
		t.Fatalf("changes: the two pages hold %d files", len(seen))
	}
	body = f.getJSON(t, api+id+"/commits/"+c+"/changes?offset="+strconv.Itoa(browse.MaxChangedFiles+5), 200)
	if body["truncated"] != false || len(list(body["files"])) != 0 {
		t.Fatalf("changes past the end: truncated %v files %d", body["truncated"], len(list(body["files"])))
	}
	for _, q := range []string{"-1", "x"} {
		f.wantError(t, api+id+"/commits/"+c+"/changes?offset="+q, 400, "")
	}
	body = f.getJSON(t, api+id+"/commits/"+c+"/diff?path=big.txt", 200)
	if body["truncated"] != true || body["diff"] != "" || body["changeType"] != "ADDED" {
		t.Fatalf("diff: %v %v %d", body["truncated"], body["changeType"], len(body["diff"].(string)))
	}
}

func TestCommitSubjectsCountTheForms(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	c := h.commit(nil, map[string][]byte{"a": text("a\n")}, nil, "tidy up\n\nfeat(qits-9): not the first line")
	c = h.commit([]string{c}, map[string][]byte{"b": text("b\n")}, nil, "feat(qits-7, qits-007, other-2): several")
	side := h.commit(nil, map[string][]byte{"s": text("s\n")}, nil, "no form at all")
	c = h.commit([]string{c, side}, nil, nil, "Merge whatever")
	c = h.commit([]string{c}, map[string][]byte{"c": text("c\n")}, nil, "bump(qits-1163): 2 dependencies")
	c = h.commit([]string{c}, map[string][]byte{"d": text("d\n")}, nil, "release(2026.1207.1): ship")
	c = h.commit([]string{c}, map[string][]byte{"e": text("e\n")}, nil, "chore(platform): set up")
	c = h.commit([]string{c}, map[string][]byte{"f": text("f\n")}, nil, "fix(qits-8): last\nbody")
	h.ref("main", c)
	h.ref("other", side)
	id := h.repo.ID

	body := f.getJSON(t, api+id+"/commit-subjects", 200)
	want := map[string]any{"total": 8.0, "merge": 1.0, "bump": 1.0, "release": 1.0, "platform": 1.0, "subject": 2.0, "nonComplying": 2.0}
	if body["branch"] != "main" || body["limit"] != 100.0 || !reflect.DeepEqual(body["counts"], want) {
		t.Fatalf("subjects: %v", body)
	}
	if got := strs(body["qualifiedIds"]); !reflect.DeepEqual(got, []string{"qits-8", "qits-7", "other-2"}) {
		t.Fatalf("ids: %v", got)
	}
	nc := list(body["nonComplying"])
	subjects := []string{}
	for _, c := range nc {
		subjects = append(subjects, c["subject"].(string))
	}
	if slices.Sort(subjects); !reflect.DeepEqual(subjects, []string{"no form at all", "tidy up"}) || nc[0]["authorName"] != "qits contract" {
		t.Fatalf("non-complying: %v", nc)
	}
	body = f.getJSON(t, api+id+"/commit-subjects?branch=other&limit=1", 200)
	if body["branch"] != "other" || body["limit"] != 1.0 || get(body["counts"].(map[string]any), "total") != 1.0 {
		t.Fatalf("other: %v", body)
	}
	f.wantError(t, api+id+"/commit-subjects?branch=absent", 404, "no-such-rev")
	f.wantError(t, api+id+"/commit-subjects?limit=0", 400, "")
	f.wantError(t, api+id+"/commit-subjects?limit=1001", 400, "")
	f.wantError(t, api+id+"/commit-subjects?branch=-x", 400, "")
}

// wrapper is a superproject and its submodule, named in one project.
type wrapper struct {
	super, sub *history
	s1, s2     string // two commits of the submodule, s2 on s1
	w1, w2     string // the superproject pinning s1, then s2
}

const subPath = "components/qits-ci/qits-ci-service"

const gitmodules = "[submodule \"qits-ci-service\"]\n\tpath = " + subPath + "\n\turl = ../qits-ci-service.git\n"

func (f *fixture) wrapper(t *testing.T) wrapper {
	t.Helper()
	w := wrapper{super: f.history(t), sub: f.history(t)}
	project := newID()
	for id, name := range map[string]string{w.super.repo.ID: "qits-qits", w.sub.repo.ID: "qits-ci-service"} {
		if _, _, err := f.Deps.Names.Apply(context.Background(), id, project, "slug-"+project, []string{name}, 1); err != nil {
			t.Fatal(err)
		}
	}
	w.s1 = w.sub.commit(nil, map[string][]byte{"README.md": text("one\n")}, nil, "feat(qits-1): one")
	w.s2 = w.sub.commit([]string{w.s1}, map[string][]byte{"README.md": text("two\n"), "new.txt": text("n\n")}, nil, "feat(qits-1): two")
	w.sub.ref("main", w.s2)
	w.w1 = w.super.commit(nil, map[string][]byte{".gitmodules": text(gitmodules)}, map[string]string{subPath: w.s1}, "feat(qits-1): pin")
	w.w2 = w.super.commit([]string{w.w1}, map[string][]byte{"README.md": text("w\n")}, map[string]string{subPath: w.s2}, "feat(qits-1): move")
	w.super.ref("main", w.w2)
	return w
}

func TestASubmoduleChangeExpandsIntoTheSubmodule(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	base := api + w.super.repo.ID + "/commits/"

	body := f.getJSON(t, base+w.w2+"/submodule?path="+subPath, 200)
	if body["path"] != subPath || body["repositoryName"] != "qits-ci-service" || body["name"] != "qits-ci-service" ||
		body["oldSha"] != w.s1 || body["newSha"] != w.s2 || body["detail"] != nil || body["truncated"] != false {
		t.Fatalf("expanded: %v", body)
	}
	if commits := list(body["commits"]); len(commits) != 1 || commits[0]["hash"] != w.s2 {
		t.Fatalf("commits: %v", commits)
	}
	files := list(body["files"])
	if len(files) != 2 || files[0]["path"] != "README.md" || files[1]["path"] != "new.txt" || files[1]["changeType"] != "ADDED" {
		t.Fatalf("files: %v", files)
	}
	diff := f.getJSON(t, base+w.w2+"/submodule/diff?path="+subPath+"&file=README.md", 200)
	if diff["path"] != "README.md" || diff["changeType"] != "MODIFIED" || !strings.Contains(diff["diff"].(string), "-one\n+two\n") {
		t.Fatalf("diff: %v", diff)
	}
	// The same with an explicit base.
	if got := f.getJSON(t, base+"main/submodule?path="+subPath+"&parent="+w.w1, 200); got["newSha"] != w.s2 || got["detail"] != nil {
		t.Fatalf("with a base: %v", got)
	}
}

// A commit's change list labels each gitlink with the repository it names
// and its two pins, or with why it cannot be expanded, as qits-projects'
// release request labels a fold's; every other file has no label.
func TestTheChangesLabelEachGitlink(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	h := w.super
	label := func(commit, path string) map[string]any {
		t.Helper()
		for _, file := range list(f.getJSON(t, api+h.repo.ID+"/commits/"+commit+"/changes", 200)["files"]) {
			if file["path"] == path {
				if file["submodule"] == nil {
					return nil
				}
				return file["submodule"].(map[string]any)
			}
		}
		t.Fatalf("%s does not change %s", commit, path)
		return nil
	}
	if got := label(w.w2, subPath); !reflect.DeepEqual(got, map[string]any{
		"repositoryName": "qits-ci-service", "name": "qits-ci-service", "oldSha": w.s1, "newSha": w.s2, "detail": nil}) {
		t.Fatalf("moved: %v", got)
	}
	if got := label(w.w2, "README.md"); got != nil {
		t.Fatalf("a file: %v", got)
	}
	if got := label(w.w1, subPath); got["detail"] != "Added by this release" || got["oldSha"] != nil || got["newSha"] != w.s1 {
		t.Fatalf("added: %v", got)
	}
	removed := h.commit([]string{w.w2}, map[string][]byte{subPath: text("now a file\n")}, nil, "feat(qits-1): drop")
	if got := label(removed, subPath); got["detail"] != "Removed by this release" || got["repositoryName"] != "qits-ci-service" {
		t.Fatalf("removed: %v", got)
	}
	other := "components/other/x"
	undeclared := h.commit([]string{w.w2}, nil, map[string]string{other: w.s1}, "feat(qits-1): undeclared")
	if got := label(undeclared, other); got["detail"] != "The fold does not declare this path as a submodule" || got["name"] != nil {
		t.Fatalf("undeclared: %v", got)
	}
	foreign := h.commit([]string{w.w2}, map[string][]byte{".gitmodules": text(gitmodules + "[submodule \"x\"]\n\tpath = " + other + "\n\turl = ../elsewhere.git\n")},
		map[string]string{other: w.s1}, "feat(qits-1): foreign")
	if got := label(foreign, other); got["detail"] != "This submodule is not a repository of this project" || got["name"] != "elsewhere" || got["repositoryName"] != nil {
		t.Fatalf("foreign: %v", got)
	}
	blank := "components/ "
	nameless := h.commit([]string{w.w2}, map[string][]byte{".gitmodules": text(gitmodules + "[submodule \"x\"]\n\tpath = \"" + blank + "\"\n")},
		map[string]string{blank: w.s1}, "feat(qits-1): nameless")
	if got := label(nameless, blank); got["detail"] != "The fold's manifest gives this submodule no name to resolve" {
		t.Fatalf("nameless: %v", got)
	}
	broken := h.commit([]string{w.w2}, map[string][]byte{".gitmodules": text("[submodule \"x\"\n")}, map[string]string{subPath: w.s1}, "feat(qits-1): broken")
	if got := label(broken, subPath); got["detail"] != "The fold does not declare this path as a submodule" {
		t.Fatalf("broken: %v", got)
	}
	// A superproject no project names resolves nothing.
	lone := f.history(t)
	c := lone.commit(nil, map[string][]byte{".gitmodules": text(gitmodules)}, map[string]string{subPath: w.s1}, "feat(qits-1): pin")
	if got := list(f.getJSON(t, api+lone.repo.ID+"/commits/"+c+"/changes", 200)["files"]); got[1]["submodule"].(map[string]any)["detail"] != "This submodule is not a repository of this project" {
		t.Fatalf("lone: %v", got)
	}
}

// A submodule's repository goes by the name its row has, whichever of its names
// .gitmodules has, and never by one of another project's. A name that leads
// nowhere stays the text it is, without a repository.
func TestASubmoduleIsNamedAsItsRowIs(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	held, err := f.Deps.Names.Of(t.Context(), w.sub.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	rows := &repositories.Rows{DB: f.Deps.DB}
	row := func(id, project, name string, revision int64, names ...string) {
		t.Helper()
		if _, err := rows.Upsert(t.Context(), id, repositories.Input{ProjectID: project, ProjectSlug: "slug-" + project,
			Name: &name, Names: names, NamesRevision: revision}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, name any) {
		t.Helper()
		base := api + w.super.repo.ID + "/commits/" + w.w2
		one := f.getJSON(t, base+"/submodule?path="+subPath, 200)
		// The repository of that name in the other project is not on disk, so it could not be read.
		if one["repositoryName"] != name || one["name"] != "qits-ci-service" || (one["detail"] == nil) != (name != nil) {
			t.Errorf("%s: the submodule %v", what, one)
		}
		for _, file := range list(f.getJSON(t, base+"/changes", 200)["files"]) {
			if s, _ := file["submodule"].(map[string]any); s != nil && (s["repositoryName"] != name || s["name"] != "qits-ci-service" || (s["detail"] == nil) != (name != nil)) {
				t.Errorf("%s: the label %v", what, s)
			}
		}
	}
	other := newID()
	row(other, newID(), "qits-ci-service", 1, "qits-ci-service")
	check("without a row", "qits-ci-service")
	row(w.sub.repo.ID, *held.ProjectID, "qits-ci-goservice", 2, "qits-ci-goservice", "qits-ci-service")
	check("a second name", "qits-ci-goservice")
	row(w.sub.repo.ID, *held.ProjectID, "qits-ci-goservice", 3, "qits-ci-goservice")
	check("renamed", nil)
}

func TestASubmoduleChainThatStopsSaysWhy(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	h := w.super
	short := func(sha string) string { return sha[:10] }
	absent := strings.Repeat("cd", 20)
	unrelated := w.sub.commit(nil, map[string][]byte{"x": text("x\n")}, nil, "feat(qits-1): unrelated")
	w.sub.ref("unrelated", unrelated)
	moved := func(gitlinks map[string]string, files map[string][]byte) string {
		return h.commit([]string{w.w2}, files, gitlinks, "feat(qits-1): change")
	}
	cases := []struct {
		name, commit, parent, path, detail string
		repository                         bool
	}{
		{"an untouched path", w.w2, "", "elsewhere", "This release does not change this path", false},
		{"a file", w.w2, "", "README.md", "This path is not a submodule in this release", false},
		{"an added gitlink", w.w1, "", subPath, "Added by this release", false},
		{"a removed gitlink", h.commit([]string{w.w2}, map[string][]byte{subPath: nil}, nil, "feat(qits-1): drop"), "", subPath, "Removed by this release", false},
		{"no declaration", moved(map[string]string{subPath: w.s1}, map[string][]byte{".gitmodules": text("[submodule \"x\"]\n\tpath = other\n")}), "", subPath,
			"The fold does not declare this path as a submodule", false},
		{"a name no repository has", moved(map[string]string{subPath: w.s1}, map[string][]byte{".gitmodules": text(strings.ReplaceAll(gitmodules, "../qits-ci-service.git", "../nobody.git"))}), "", subPath,
			"This submodule is not a repository of this project", false},
		{"a pin the submodule lacks", moved(map[string]string{subPath: absent}, nil), "", subPath, short(absent) + " is not in qits-ci-service's history", true},
		{"a pin moved back", moved(map[string]string{subPath: w.s1}, nil), "", subPath, "This release moves the pin back to " + short(w.s1), true},
		{"a pin moved sideways", moved(map[string]string{subPath: unrelated}, nil), "", subPath,
			"The new pin is not a descendant of the old one; these are the commits it adds, not the whole difference", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := "?path=" + c.path
			if c.parent != "" {
				q += "&parent=" + c.parent
			}
			body := f.getJSON(t, api+h.repo.ID+"/commits/"+c.commit+"/submodule"+q, 200)
			if body["detail"] != c.detail {
				t.Fatalf("detail %q, want %q (%v)", body["detail"], c.detail, body)
			}
			if (body["repositoryName"] != nil) != c.repository {
				t.Fatalf("repositoryName %v", body["repositoryName"])
			}
			diff := f.getJSON(t, api+h.repo.ID+"/commits/"+c.commit+"/submodule/diff"+q+"&file=README.md", 200)
			sideways := c.name == "a pin moved sideways" || c.name == "a pin moved back"
			if !sideways && (diff["diff"] != "" || diff["changeType"] != "MODIFIED" || diff["path"] != "README.md") {
				t.Fatalf("a stopped chain's diff: %v", diff)
			}
		})
	}
	// The superproject's own commit must be there; a bad path is refused.
	f.wantError(t, api+h.repo.ID+"/commits/"+absent+"/submodule?path="+subPath, 404, "no-such-rev")
	f.wantError(t, api+h.repo.ID+"/commits/main/submodule", 400, "")
	f.wantError(t, api+h.repo.ID+"/commits/main/submodule/diff?path="+subPath, 400, "")
}

func TestTheHistoryReadsAdmitTheBrowseRoles(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	h.ref("main", h.commit(nil, map[string][]byte{"a": text("a\n")}, nil, "feat(qits-1): a"))
	paths := []string{"/branches", "/commits?branch=main", "/commits/main/changes", "/commits/main/diff?path=a",
		"/commits/main/submodule?path=a", "/commits/main/submodule/diff?path=a&file=a", "/commit-subjects"}
	for _, role := range []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:agent", "qits:system"} {
		bearer := f.Idp.Mint(t, []string{role}, nil)
		for _, p := range paths {
			if res, body := f.Request(t, "GET", api+h.repo.ID+p, bearer, ""); res.StatusCode != 200 {
				t.Errorf("%s %s: %d %s", role, p, res.StatusCode, body)
			}
		}
	}
	outsider := f.Idp.Mint(t, []string{"qits:ci-run"}, nil)
	for _, p := range paths {
		if res, _ := f.Request(t, "GET", api+h.repo.ID+p, "", ""); res.StatusCode != 401 {
			t.Errorf("anonymous %s: %d", p, res.StatusCode)
		}
		if res, _ := f.Request(t, "GET", api+h.repo.ID+p, outsider, ""); res.StatusCode != 403 {
			t.Errorf("qits:ci-run %s: %d", p, res.StatusCode)
		}
	}
}

// A database or a git that fails is a 500, never a guess.
func TestTheHistoryReadsFailLoudly(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	id := w.super.repo.ID
	reads := []string{"/branches", "/commits?branch=main", "/commits/main/changes", "/commits/main/diff?path=README.md",
		"/commits/main/submodule?path=" + subPath, "/commits/main/submodule/diff?path=" + subPath + "&file=README.md", "/commit-subjects"}

	// The database: the main branch and the name index cannot be read.
	db, idx := f.Deps.DB, f.Deps.Names
	f.Deps.DB = brokenDB{}
	f.Deps.Names = &nameindex.Index{DB: brokenDB{}}
	for _, p := range []string{"/branches", "/commits?branch=main", "/commit-subjects", "/commits/main/changes",
		"/commits/main/submodule?path=" + subPath, "/commits/main/submodule/diff?path=" + subPath + "&file=README.md"} {
		if res, body := f.get(t, api+id+p); res.StatusCode != 500 {
			t.Errorf("database %s: %d %s", p, res.StatusCode, body)
		}
	}
	f.Deps.DB, f.Deps.Names = db, idx

	// git cannot run.
	git := f.Deps.Repos.Git
	f.Deps.Repos.Git = filepath.Join(t.TempDir(), "no-git")
	for _, p := range reads {
		if res, body := f.get(t, api+id+p); res.StatusCode != 500 {
			t.Errorf("git %s: %d %s", p, res.StatusCode, body)
		}
	}
	f.Deps.Repos.Git = git
}

// Objects missing from disk: the reads that need them are a 500, and a
// branch that points at no commit has null counts.
func TestMissingObjectsFailTheHistoryReads(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	id := h.repo.ID
	good := h.commit(nil, map[string][]byte{"a": text("a\n")}, nil, "feat(qits-1): a")
	h.ref("main", good)
	noTree := f.commitOf(t, id, strings.Repeat("1", 40))
	tree := f.rawGit(t, id, "100644 blob "+strings.Repeat("2", 40)+"\tx.txt\n", "mktree", "--missing")
	noBlob := f.commitOf(t, id, tree)
	h.ref("no-tree", noTree)
	h.ref("no-blob", noBlob)
	blob := f.object(t, id, "blob", "x")
	if err := os.WriteFile(filepath.Join(h.repo.Dir, "refs", "heads", "a-blob"), []byte(blob+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	branches := list(f.getJSON(t, api+id+"/branches", 200)["branches"])
	for _, b := range branches {
		if b["name"] == "a-blob" && b["ahead"] != nil {
			t.Errorf("a branch at a blob: %v", b)
		}
	}
	for _, p := range []string{"/commits/no-tree/changes", "/commits/no-blob/diff?path=x.txt", "/commits/no-tree/diff?path=x.txt",
		"/commits?branch=no-tree&parent=" + good} {
		if res, body := f.get(t, api+id+p); res.StatusCode != 500 {
			t.Errorf("%s: %d %s", p, res.StatusCode, body)
		}
	}
}

// A submodule whose repository is gone from disk, or whose objects are
// missing, is one sentence: the read of it failed.
func TestAnUnreadableSubmoduleIsASentence(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	q := api + w.super.repo.ID + "/commits/" + w.w2 + "/submodule?path=" + subPath

	// The submodule's history cannot be walked: a pin whose tree is missing.
	broken := f.commitOf(t, w.sub.repo.ID, strings.Repeat("3", 40))
	moved := w.super.commit([]string{w.w2}, nil, map[string]string{subPath: broken}, "feat(qits-1): broken")
	body := f.getJSON(t, api+w.super.repo.ID+"/commits/"+moved+"/submodule?path="+subPath, 200)
	if body["detail"] != "Could not read qits-ci-service" || body["repositoryName"] != "qits-ci-service" {
		t.Fatalf("a broken pin: %v", body)
	}
	diff := f.getJSON(t, api+w.super.repo.ID+"/commits/"+moved+"/submodule/diff?path="+subPath+"&file=README.md", 200)
	if diff["diff"] != "" || diff["changeType"] != "MODIFIED" {
		t.Fatalf("a broken pin's diff: %v", diff)
	}

	if _, err := f.Deps.Repos.Delete(w.sub.repo.ID); err != nil {
		t.Fatal(err)
	}
	body = f.getJSON(t, q, 200)
	if body["detail"] != "Could not read qits-ci-service" || body["repositoryName"] != "qits-ci-service" || body["oldSha"] != w.s1 {
		t.Fatalf("a submodule gone from disk: %v", body)
	}
}

// A superproject nobody named has no project to resolve the submodule in.
func TestASuperprojectWithoutAProjectResolvesNothing(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	if err := f.Deps.Names.Purge(context.Background(), w.super.repo.ID); err != nil {
		t.Fatal(err)
	}
	body := f.getJSON(t, api+w.super.repo.ID+"/commits/"+w.w2+"/submodule?path="+subPath, 200)
	if body["detail"] != "This submodule is not a repository of this project" || body["name"] != "qits-ci-service" {
		t.Fatalf("%v", body)
	}
}

// A submodule moving many commits ahead says the log was cut.
func TestALongSubmoduleLogIsCut(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	tip := w.s2
	for i := range browse.MaxLogCommits + 1 {
		tip = w.sub.commit([]string{tip}, nil, nil, fmt.Sprintf("feat(qits-1): %d", i))
	}
	moved := w.super.commit([]string{w.w2}, nil, map[string]string{subPath: tip}, "feat(qits-1): far")
	body := f.getJSON(t, api+w.super.repo.ID+"/commits/"+moved+"/submodule?path="+subPath, 200)
	want := fmt.Sprintf("This submodule release brings more than %d commits; the newest %d are listed", browse.MaxLogCommits, browse.MaxLogCommits)
	if body["detail"] != want || len(list(body["commits"])) != browse.MaxLogCommits {
		t.Fatalf("detail %v, %d commits", body["detail"], len(list(body["commits"])))
	}
}

func TestDiffOfARenameWithAnEditHoldsOnlyTheEdit(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	body := strings.Repeat("a line that stays the same\n", 30)
	root := h.commit(nil, map[string][]byte{"old.txt": text(body)}, nil, "feat(qits-1): root")
	next := h.commit([]string{root}, map[string][]byte{"old.txt": nil, "dir/new.txt": text(body + "an added line\n")}, nil, "feat(qits-1): move and edit")
	id := h.repo.ID

	plain := f.getJSON(t, api+id+"/commits/"+next+"/diff?path=dir/new.txt", 200)
	if plain["changeType"] != "ADDED" || !strings.Contains(plain["diff"].(string), "+a line that stays the same\n") {
		t.Fatalf("without oldPath: %v", plain)
	}
	got := f.getJSON(t, api+id+"/commits/"+next+"/diff?path=dir/new.txt&oldPath=old.txt", 200)
	diff, _ := got["diff"].(string)
	if got["changeType"] != "RENAMED" || got["oldPath"] != "old.txt" || got["path"] != "dir/new.txt" ||
		!strings.Contains(diff, "rename from old.txt\nrename to dir/new.txt\n") ||
		!strings.Contains(diff, "+an added line\n") || strings.Contains(diff, "+a line that stays the same") {
		t.Fatalf("with oldPath: %v", got)
	}
}
