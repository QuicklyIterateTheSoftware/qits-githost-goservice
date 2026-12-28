package browse_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// object writes a raw object of kind into repository id, unchecked, and
// returns its id: how a test builds a repository a disk fault left broken.
func (f *fixture) object(t *testing.T, id, kind, content string) string {
	t.Helper()
	out, err := testkit.Repo(t, f.Deps.Repos, id).Run(context.Background(), strings.NewReader(content),
		"hash-object", "-w", "--literally", "-t", kind, "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// rawGit runs git in repository id and fails the test on an error.
func (f *fixture) rawGit(t *testing.T, id string, stdin string, args ...string) string {
	t.Helper()
	out, err := testkit.Repo(t, f.Deps.Repos, id).Run(context.Background(), strings.NewReader(stdin), args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

const ident = "a <a@qits.test> 1767225600 +0000"

// commitOf writes a commit of tree with no parent.
func (f *fixture) commitOf(t *testing.T, id, tree string) string {
	t.Helper()
	return f.object(t, id, "commit", "tree "+tree+"\nauthor "+ident+"\ncommitter "+ident+"\n\nbroken\n")
}

// A repository whose objects are missing answers 500 on every read that
// needs them, never an empty answer or a 404.
func TestMissingObjectsAreA500(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-0000000000b1"
	f.create(t, id)
	noTree := f.commitOf(t, id, strings.Repeat("1", 40))
	f.rawGit(t, id, "", "update-ref", "refs/heads/no-tree", noTree)
	tree := f.rawGit(t, id, "100644 blob "+strings.Repeat("2", 40)+"\tx.txt\n", "mktree", "--missing")
	f.rawGit(t, id, "", "update-ref", "refs/heads/no-blob", f.commitOf(t, id, tree))

	for _, path := range []string{
		"/tree?rev=no-tree",
		"/file?rev=no-tree&path=x.txt",
		"/file?rev=no-blob&path=x.txt",
		"/raw?rev=no-blob&path=x.txt",
		"/loc?rev=no-tree",
	} {
		if res, body := f.get(t, api+id+path); res.StatusCode != 500 {
			t.Errorf("%s: %d %s, want 500", path, res.StatusCode, body)
		}
	}
}

// A packed-refs file git cannot parse makes every ref read fail: the reads
// that need a ref answer 500, a detached HEAD included (qits-3358: it was a
// 404, as if HEAD named nothing).
func TestUnreadableRefsAreA500(t *testing.T) {
	f := start(t, nil)
	symbolic := "00000000-0000-4000-8000-0000000000b2"
	detached := "00000000-0000-4000-8000-0000000000b3"
	for _, id := range []string{symbolic, detached} {
		f.create(t, id)
		f.pushToDisk(t, f.worktree(t), id, map[string]string{"a.txt": "a\n"})
	}
	tip := f.rawGit(t, detached, "", "rev-parse", "main")
	if err := os.WriteFile(filepath.Join(f.Deps.Repos.Path(detached), "HEAD"), []byte(tip+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{symbolic, detached} {
		if err := os.WriteFile(filepath.Join(f.Deps.Repos.Path(id), "packed-refs"), []byte("garbage\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The branch and tag lists fail, whether HEAD names a branch or is a
	// sha that resolves to nothing.
	for _, id := range []string{symbolic, detached} {
		for _, path := range []string{"", "/tags"} {
			if res, body := f.get(t, api+id+path); res.StatusCode != 500 {
				t.Errorf("%s %q: %d %s, want 500", id, path, res.StatusCode, body)
			}
		}
	}
	if res, body := f.get(t, api+detached+"/tree"); res.StatusCode != 500 {
		t.Errorf("detached tree: %d %s, want 500", res.StatusCode, body)
	}
}

// A git that cannot run at all is a 500 everywhere, the list included.
func TestAGitThatCannotRunIsA500(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-0000000000b4"
	f.create(t, id)
	f.pushToDisk(t, f.worktree(t), id, map[string]string{"a.txt": "a\n"})
	f.Deps.Repos.Git = filepath.Join(t.TempDir(), "no-git")
	for _, path := range []string{api + id, api + id + "/tree", api + id + "/tree?rev=main", "/githost/api/loc"} {
		if res, body := f.get(t, path); res.StatusCode != 500 {
			t.Errorf("%s: %d %s, want 500", path, res.StatusCode, body)
		}
	}
}

// A detached HEAD's default branch is its sha, as JGit's getFullBranch.
func TestADetachedHeadIsItsOwnDefaultBranch(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-0000000000b5"
	f.create(t, id)
	tip := f.pushToDisk(t, f.worktree(t), id, map[string]string{"a.txt": "a\n"})
	if err := os.WriteFile(filepath.Join(f.Deps.Repos.Path(id), "HEAD"), []byte(tip+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := f.getJSON(t, api+id, 200)["defaultBranch"]; got != tip {
		t.Fatalf("defaultBranch %v, want %s", got, tip)
	}
	if got := f.getJSON(t, api+id+"/tree", 200)["paths"]; len(got.([]any)) != 1 {
		t.Fatalf("paths %v", got)
	}
}

func TestBadQueriesAreA400(t *testing.T) {
	f := start(t, nil)
	s := f.seed(t)
	for _, path := range []string{
		api + "_bad/file?path=README.md",
		api + s.id + "/file?path=README.md&rev=-x",
		api + s.id + "/file?path=README.md&rev=a..b",
		api + "_bad/tags",
		api + s.id + "/tags?limit=0",
		api + s.id + "/tags?limit=x",
	} {
		f.wantError(t, path, 400, "")
	}
	f.wantError(t, api+"00000000-0000-4000-8000-0000000000ff/tags", 404, "no-such-repository")
}

// The tag list orders by clock, newest first; a tie goes to the name,
// descending, and a tag with no clock comes last. A tag of a tree, or an
// annotated tag of a blob, is left out.
func TestTagsOrderAndSkip(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-0000000000b6"
	f.create(t, id)
	tip := f.pushToDisk(t, f.worktree(t), id, map[string]string{"a.txt": "a\n"})
	tree := f.rawGit(t, id, "", "rev-parse", "main^{tree}")
	blob := f.rawGit(t, id, "", "rev-parse", "main:a.txt")
	f.rawGit(t, id, "", "update-ref", "refs/tags/same-a", tip)
	f.rawGit(t, id, "", "update-ref", "refs/tags/same-b", tip)
	f.rawGit(t, id, "", "update-ref", "refs/tags/of-a-tree", tree)
	ofBlob := f.object(t, id, "tag", "object "+blob+"\ntype blob\ntag of-a-blob\ntagger "+ident+"\n\nx\n")
	f.rawGit(t, id, "", "update-ref", "refs/tags/of-a-blob", ofBlob)
	noClock := f.object(t, id, "tag", "object "+tip+"\ntype commit\ntag no-clock\n\nx\n")
	f.rawGit(t, id, "", "update-ref", "refs/tags/no-clock", noClock)
	newer := f.object(t, id, "tag", "object "+tip+"\ntype commit\ntag newer\ntagger a <a@qits.test> 1893456000 +0000\n\nx\n")
	f.rawGit(t, id, "", "update-ref", "refs/tags/newer", newer)

	tags := f.getJSON(t, api+id+"/tags", 200)["tags"]
	if got := strings.Join(names(tags, "name"), " "); got != "newer same-b same-a no-clock" {
		t.Fatalf("order: %s", got)
	}
	last := tags.([]any)[3].(map[string]any)
	if last["taggedAt"] != nil || last["commitSha"] != tip {
		t.Fatalf("no-clock: %v", last)
	}
	if got := names(f.getJSON(t, api+id+"/tags?limit=2", 200)["tags"], "name"); len(got) != 2 {
		t.Fatalf("limit: %v", got)
	}

	// A tag whose object is gone cannot be peeled: a 500.
	gone := f.object(t, id, "tag", "object "+strings.Repeat("3", 40)+"\ntype commit\ntag gone\ntagger "+ident+"\n\nx\n")
	f.rawGit(t, id, "", "update-ref", "refs/tags/gone", gone)
	if res, body := f.get(t, api+id+"/tags"); res.StatusCode != 500 {
		t.Fatalf("gone: %d %s", res.StatusCode, body)
	}
}

// A raw file whose name needs escaping keeps its exact name in filename*;
// a name without an extension is an attachment.
func TestRawAttachmentNames(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-0000000000b7"
	f.create(t, id)
	f.pushToDisk(t, f.worktree(t), id, map[string]string{
		"Makefile":         "all:\n",
		"dir/ü \"x\"😀.bin": "x\n",
	})
	res, body := f.get(t, api+id+"/raw?path=Makefile")
	if res.StatusCode != 200 || body != "all:\n" {
		t.Fatalf("Makefile: %d %q", res.StatusCode, body)
	}
	if got := res.Header.Get("Content-Disposition"); got != `attachment; filename="Makefile"` {
		t.Fatalf("Makefile disposition %q", got)
	}
	res, _ = f.get(t, api+id+"/raw?path=dir/%C3%BC%20%22x%22%F0%9F%98%80.bin")
	want := `attachment; filename="_ _x___.bin"; filename*=UTF-8''%C3%BC%20%22x%22%F0%9F%98%80.bin`
	if got := res.Header.Get("Content-Disposition"); res.StatusCode != 200 || got != want {
		t.Fatalf("escaped: %d %q, want %q", res.StatusCode, got, want)
	}
}

// failingNewest is the real database, except the newest-count read fails.
type failingNewest struct{ app.DB }

func (d failingNewest) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "distinct on") {
		return nil, errGone
	}
	return d.DB.Query(ctx, sql, args...)
}

// The list reads strictly: a newest-count read that fails, or a stored
// payload that is not JSON, is a 500. A stored payload without languages
// answers an empty list.
func TestTheLocListReadsStrictly(t *testing.T) {
	f := start(t, nil)
	a := "00000000-0000-4000-8000-0000000000c1"
	b := "00000000-0000-4000-8000-0000000000c2"
	for _, id := range []string{a, b} {
		f.create(t, id)
	}
	tipA := f.pushToDisk(t, f.worktree(t), a, map[string]string{"a.go": "a\n"})
	tipB := f.pushToDisk(t, f.worktree(t), b, map[string]string{"b.go": "b\n"})
	ctx := context.Background()
	insert := func(id, sha, payload string) {
		t.Helper()
		if _, err := f.Deps.DB.Exec(ctx, "insert into repository_loc (repository_id, commit_sha, payload, computed_at) values ($1, $2, $3, now())", id, sha, payload); err != nil {
			t.Fatal(err)
		}
	}
	insert(a, tipA, `{"commitSha":"`+tipA+`"}`)
	insert(b, tipB, `{"commitSha":"`+tipB+`","languages":[]}`)
	l := f.locList(t, "")
	if len(l.Entries) != 2 || *l.Entries[0].CommitSHA != tipA || *l.Entries[1].CommitSHA != tipB {
		t.Fatalf("entries: %+v", l.Entries)
	}
	for _, e := range l.Entries {
		if e.Status != "COUNTED" || e.Languages == nil || len(e.Languages) != 0 {
			t.Fatalf("entry: %+v", e)
		}
	}

	if _, err := f.Deps.DB.Exec(ctx, "update repository_loc set payload = 'not json' where repository_id = $1", a); err != nil {
		t.Fatal(err)
	}
	if res, body := f.get(t, "/githost/api/loc"); res.StatusCode != 500 {
		t.Fatalf("not json: %d %s", res.StatusCode, body)
	}

	c := "00000000-0000-4000-8000-0000000000c3"
	f.create(t, c)
	f.pushToDisk(t, f.worktree(t), c, map[string]string{"c.go": "c\n"})
	f.Deps.DB = failingNewest{f.Deps.DB}
	if res, body := f.get(t, "/githost/api/loc?repositoryId="+c); res.StatusCode != 500 {
		t.Fatalf("newest: %d %s", res.StatusCode, body)
	}
}

// A rev that is not there is a 404; a commit that no longer inflates or a
// ref directory the service cannot read is a 500 (qits-3358: both were a
// 404, as if the rev were not there).
func TestAFaultBehindARevIsA500(t *testing.T) {
	f := start(t, nil)
	corrupt := "00000000-0000-4000-8000-0000000000c1"
	refs := "00000000-0000-4000-8000-0000000000c2"
	for _, id := range []string{corrupt, refs} {
		f.create(t, id)
	}
	tip := f.pushToDisk(t, f.worktree(t), corrupt, map[string]string{"a.txt": "a\n"})
	f.pushToDisk(t, f.worktree(t), refs, map[string]string{"a.txt": "a\n"})
	f.wantError(t, api+corrupt+"/tree?rev=nothing", 404, "no-such-rev")

	object := filepath.Join(f.Deps.Repos.Path(corrupt), "objects", tip[:2], tip[2:])
	_ = os.Chmod(object, 0o644)
	if err := os.WriteFile(object, []byte("not zlib"), 0o644); err != nil {
		t.Fatal(err)
	}
	heads := filepath.Join(f.Deps.Repos.Path(refs), "refs", "heads")
	if err := os.Chmod(heads, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(heads, 0o755) })
	for _, path := range []string{
		corrupt + "/tree?rev=main",
		corrupt + "/file?rev=" + tip + "&path=a.txt",
		refs + "/tree?rev=main",
		refs + "/raw?rev=main&path=a.txt",
	} {
		if res, body := f.get(t, api+path); res.StatusCode != 500 {
			t.Errorf("%s: %d %s, want 500", path, res.StatusCode, body)
		}
	}
}

// for-each-ref lists a refs directory it cannot read as no refs and exits
// 0, so the branch and tag lists answered 200 without the refs in it
// (qits-3420). They now answer 500; an empty repository still lists none.
// The branches sit in refs/heads/feature/ so main still reads: the lists
// would otherwise fail on the main branch before they list anything.
func TestUnreadableRefDirectoriesFailTheLists(t *testing.T) {
	f := start(t, nil)
	empty := "00000000-0000-4000-8000-0000000000d1"
	heads := "00000000-0000-4000-8000-0000000000d2"
	tags := "00000000-0000-4000-8000-0000000000d3"
	for _, id := range []string{empty, heads, tags} {
		f.create(t, id)
	}
	for _, id := range []string{heads, tags} {
		f.pushToDisk(t, f.worktree(t), id, map[string]string{"a.txt": "a\n"})
		f.rawGit(t, id, "", "tag", "v1", "main")
		f.rawGit(t, id, "", "branch", "feature/x", "main")
	}

	if got := f.getJSON(t, api+empty, 200)["branches"]; len(got.([]any)) != 0 {
		t.Errorf("empty describe: branches %v, want none", got)
	}
	if got := f.getJSON(t, api+empty+"/branches", 200)["branches"]; len(got.([]any)) != 0 {
		t.Errorf("empty branches: %v, want none", got)
	}
	if got := f.getJSON(t, api+empty+"/tags", 200)["tags"]; len(got.([]any)) != 0 {
		t.Errorf("empty tags: %v, want none", got)
	}

	for id, dir := range map[string]string{heads: "heads/feature", tags: "tags"} {
		path := filepath.Join(f.Deps.Repos.Path(id), "refs", dir)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	}
	for _, path := range []string{heads, heads + "/branches", tags + "/tags"} {
		if res, body := f.get(t, api+path); res.StatusCode != 500 {
			t.Errorf("%s: %d %s, want 500", path, res.StatusCode, body)
		}
	}
}
