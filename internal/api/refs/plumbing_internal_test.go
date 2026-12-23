package refs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// newRepo is an empty bare repository in a store of its own.
func newRepo(t *testing.T, store *gitrepo.Store, id string) *gitrepo.Repo {
	t.Helper()
	repo, err := store.Create(context.Background(), id, "main")
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func newStore(t *testing.T) *gitrepo.Store {
	t.Helper()
	store, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// broken is a repository whose object store is gone: every git command in
// it fails.
func broken(t *testing.T) *odb {
	t.Helper()
	repo := newRepo(t, newStore(t), "broken")
	if err := os.RemoveAll(filepath.Join(repo.Dir, "objects")); err != nil {
		t.Fatal(err)
	}
	return &odb{repo: repo}
}

// rawObject writes an object unchecked and returns its id.
func rawObject(t *testing.T, o *odb, kind, content string) string {
	t.Helper()
	out, err := o.run(context.Background(), []byte(content), "hash-object", "-w", "--literally", "-t", kind, "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// Every plumbing step reports a repository git cannot read as an error,
// never as an answer.
func TestPlumbingFailsOnABrokenRepository(t *testing.T) {
	ctx := context.Background()
	o := broken(t)
	sha := strings.Repeat("1", 40)
	if _, err := hashObject(ctx, o, "blob", []byte("x")); err == nil {
		t.Error("hashObject")
	}
	if _, err := writeBlobs(ctx, o, map[string][]byte{"a": []byte("a")}); err == nil {
		t.Error("writeBlobs")
	}
	if _, err := editTree(ctx, o, emptyTree, nil, nil, nil); err == nil {
		t.Error("editTree")
	}
	if _, err := lookup(ctx, o, sha, "a"); err == nil {
		t.Error("lookup")
	}
	if _, err := mergeTree(ctx, o, "", sha, sha); err == nil {
		t.Error("mergeTree")
	}
	if _, err := isAncestor(ctx, o, sha, sha); err == nil {
		t.Error("isAncestor")
	}
	if _, err := treeOf(ctx, o, sha); err == nil {
		t.Error("treeOf")
	}
	if _, err := parentsOf(ctx, o, sha); err == nil {
		t.Error("parentsOf")
	}
	if _, err := exactRef(ctx, o.repo, "refs/heads/main"); err == nil {
		t.Error("exactRef")
	}
	if _, _, err := newScratch(o.repo); err == nil {
		t.Error("newScratch")
	}
	if _, ok, err := resolve(ctx, o, ""); err != nil || ok {
		t.Error("resolve of nothing")
	}
	if _, ok, err := resolve(ctx, o, "-x"); err != nil || ok {
		t.Error("resolve of an option")
	}
	if _, _, _, err := decideVersions(ctx, o, "pom.xml", nil, &entry{"100644", sha}, &entry{"100644", sha}); err == nil {
		t.Error("decideVersions")
	}
	if _, err := directedHead(ctx, o, person{"a", "b"}, sha, nil, nil, "x"); err == nil {
		t.Error("directedHead")
	}
	if _, err := sidesOf(ctx, o, mergeResult{}, sha, sha, []string{"a"}); err == nil {
		t.Error("sidesOf")
	}
	h := &handler{d: &app.Deps{Log: discard}}
	if _, err := h.conflict(ctx, o, "merge", "refs/heads/x", mergeResult{unmerged: []string{"a"}}, sha, sha, head{"x", sha}, nil, nil); err == nil {
		t.Error("conflict")
	}
	if _, err := containedInAnother(ctx, o, head{"a", sha}, []head{{"a", sha}, {"b", strings.Repeat("2", 40)}}); err == nil {
		t.Error("containedInAnother")
	}
}

// A temporary directory that cannot be made fails the write.
func TestPlumbingFailsWithoutATemporaryDirectory(t *testing.T) {
	ctx := context.Background()
	o := &odb{repo: newRepo(t, newStore(t), "r1")}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "gone"))
	if _, err := writeBlobs(ctx, o, map[string][]byte{"a": []byte("a")}); err == nil {
		t.Error("writeBlobs")
	}
	if _, err := editTree(ctx, o, emptyTree, nil, nil, nil); err == nil {
		t.Error("editTree")
	}
	blob, err := hashObject(ctx, o, "blob", []byte("a\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := decideVersions(ctx, o, "pom.xml", nil, &entry{"100644", blob}, &entry{"100644", blob}); err == nil {
		t.Error("decideVersions")
	}
}

// The tree edit refuses a blob the repository does not hold, and a lookup
// answers nil for a directory and for a path that is not there.
func TestEditTreeAndLookup(t *testing.T) {
	ctx := context.Background()
	o := &odb{repo: newRepo(t, newStore(t), "r1")}
	if _, err := editTree(ctx, o, emptyTree, map[string]string{"a": strings.Repeat("3", 40)}, nil, nil); err == nil {
		t.Fatal("a missing blob was written into a tree")
	}
	if _, err := editTree(ctx, o, emptyTree, nil, map[string]string{"a": "not-a-sha"}, nil); err == nil {
		t.Fatal("a malformed gitlink was written into a tree")
	}
	blobs, err := writeBlobs(ctx, o, map[string][]byte{"dir/a.txt": []byte("a\n")})
	if err != nil {
		t.Fatal(err)
	}
	tree, err := editTree(ctx, o, emptyTree, blobs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := writeCommit(ctx, o, tree, nil, person{"a", "a@b"}, "c")
	if err != nil {
		t.Fatal(err)
	}
	if e, err := lookup(ctx, o, commit, "dir"); err != nil || e != nil {
		t.Fatalf("directory: %v %v", e, err)
	}
	if e, err := lookup(ctx, o, commit, "nope"); err != nil || e != nil {
		t.Fatalf("absent: %v %v", e, err)
	}
	if e, err := lookup(ctx, o, commit, "dir/a.txt"); err != nil || !e.isFile() {
		t.Fatalf("file: %v %v", e, err)
	}
}

// migrate moves what the scratch made, keeps what the repository already
// has, and fails when the scratch or the repository cannot be written.
func TestScratchMigrate(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t, newStore(t), "r1")
	real := &odb{repo: repo}
	held, err := hashObject(ctx, real, "blob", []byte("held\n"))
	if err != nil {
		t.Fatal(err)
	}
	o, s, err := newScratch(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer s.discard()
	if _, err := hashObject(ctx, o, "blob", []byte("held\n")); err != nil {
		t.Fatal(err)
	}
	fresh, err := hashObject(ctx, o, "blob", []byte("fresh\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(); err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{held, fresh} {
		if _, err := real.run(ctx, nil, "cat-file", "-e", sha); err != nil {
			t.Fatalf("%s not in the repository: %v", sha, err)
		}
	}

	// A scratch that is gone cannot be walked.
	_, gone, err := newScratch(repo)
	if err != nil {
		t.Fatal(err)
	}
	gone.discard()
	if err := gone.migrate(); err == nil {
		t.Fatal("a removed scratch migrated")
	}

	// An object directory that cannot be made, or a file that cannot be
	// moved, fails the migration.
	o2, s2, err := newScratch(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.discard()
	other, err := hashObject(ctx, o2, "blob", []byte("other\n"))
	if err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(repo.Dir, "objects", other[:2])
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocked, []byte("in the way"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s2.migrate(); err == nil {
		t.Fatal("migrated past a file in the way")
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(blocked, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(blocked, 0o755)
	if err := s2.migrate(); err == nil {
		t.Fatal("migrated into a read-only directory")
	}
}

// A merge whose result names no tree is an error, not an empty merge.
func TestMergeTreeOfUnrelatedObjects(t *testing.T) {
	ctx := context.Background()
	o := &odb{repo: newRepo(t, newStore(t), "r1")}
	blob, err := hashObject(ctx, o, "blob", []byte("x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mergeTree(ctx, o, "", blob, blob); err == nil {
		t.Fatal("merged two blobs")
	}
	if _, err := parentsOf(ctx, o, emptyTree); err == nil {
		t.Fatal("a tree has parents")
	}
}

// The ident keeps only what git can store.
func TestPersonOf(t *testing.T) {
	h := &handler{d: &app.Deps{Config: config.Config{AuthorName: "qits", AuthorEmail: "qits@local"}}}
	name, email := " A <b>\nC ", "a@b>"
	if got := h.personOf(&apigen.Author{Name: name, Email: email}); got != (person{"A bC", "a@b"}) {
		t.Fatalf("named: %+v", got)
	}
	blank := " "
	if got := h.personOf(&apigen.Author{Name: name, Email: blank}); got != (person{"qits", "qits@local"}) {
		t.Fatalf("half: %+v", got)
	}
}

// The merge attributes can be switched off, and a state directory that
// cannot be written leaves the folds without them.
func TestMergeAttributes(t *testing.T) {
	d := &app.Deps{Config: config.Config{DataDir: t.TempDir()}, Log: discard}
	t.Setenv("QITS_GITHOST_MERGE_INFO_ATTRIBUTES", " ")
	if got := mergeAttributes(d); got != "" {
		t.Fatalf("empty rules: %q", got)
	}
	t.Setenv("QITS_GITHOST_MERGE_INFO_ATTRIBUTES", "*.md merge=union")
	path := mergeAttributes(d)
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "*.md merge=union\n" {
		t.Fatalf("written: %q %v", raw, err)
	}
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	d.Config.DataDir = file
	if got := mergeAttributes(d); got != "" {
		t.Fatalf("unwritable: %q", got)
	}
}

// A body that cannot be read is a 400.
func TestAnUnreadableBodyIsA400(t *testing.T) {
	read := func(int64) (apigen.TagRequest, error) { return apigen.TagRequest{}, &http.MaxBytesError{Limit: 1} }
	v, err := readBody(t.Context(), read)
	var r *app.Refusal
	if v != nil || !errors.As(err, &r) || r.Status != http.StatusBadRequest || !strings.Contains(r.Detail, "could not be read") {
		t.Fatalf("%v %v", v, err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// moveRef to where the ref already is moves and announces nothing.
func TestAMoveToTheSameShaIsNothing(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t, newStore(t), "r1")
	bus := &testkit.Bus{}
	h := &handler{d: &app.Deps{Announcer: &events.Announcer{Bus: bus, Log: discard}, Log: discard}}
	sha := strings.Repeat("4", 40)
	if refused, err := h.moveRef(ctx, repo, events.Address{RepoID: "r1"}, "refs/heads/x", sha, sha, "x"); refused != nil || err != nil {
		t.Fatalf("%v %v", refused, err)
	}
	if n := len(bus.Take()); n != 0 {
		t.Fatalf("%d events", n)
	}
}

// A path two formats claim is decided by neither.
func TestAPathTwoFormatsClaimHasNoFormat(t *testing.T) {
	saved := pinFormats
	t.Cleanup(func() { pinFormats = saved })
	pinFormats = append(append([]pinFormat{}, saved...), pinFormat{"twin", func(p string) bool { return basename(p) == "pom.xml" }, standalone})
	if formatFor("pom.xml") != nil {
		t.Fatal("pom.xml has a format")
	}
	if formatFor("package.json") == nil {
		t.Fatal("package.json lost its format")
	}
}

func TestShorterNumbersSortFirst(t *testing.T) {
	if compareNumbers("1.4.2", "1.4.10") != -1 || compareCalver("2026.930.1", "2026.0930.1") != 0 {
		t.Fatal("order")
	}
	if short("abc") != "abc" || short(strings.Repeat("a", 40)) != strings.Repeat("a", 10) {
		t.Fatal("short")
	}
}

// --- the gitlink-pin rule ------------------------------------------------------

// brokenDB is a database that answers nothing.
type brokenDB struct{}

var errGone = errors.New("database gone")

func (brokenDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errGone
}
func (brokenDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, errGone }
func (brokenDB) QueryRow(context.Context, string, ...any) pgx.Row        { return brokenRow{} }
func (brokenDB) Begin(context.Context) (pgx.Tx, error)                   { return nil, errGone }

type brokenRow struct{}

func (brokenRow) Scan(...any) error { return errGone }

type gitlinkWorld struct {
	d                      *app.Deps
	wrapper                *odb
	head, unparsable, none string
	ambiguous, big, empty  string
	// sibling commits: tagged 2026.930.1 (root), 2026.930.2 (its child),
	// 2026.0930.2 (another child: the same version), and one untagged.
	root, child, twin, untagged string
	// bad is tagged 2026.930.5 and its parent is missing.
	bad string
}

func newGitlinkWorld(t *testing.T) *gitlinkWorld {
	t.Helper()
	ctx := context.Background()
	store := newStore(t)
	pool := testkit.Database(t)
	w := &gitlinkWorld{d: &app.Deps{Repos: store, Names: &names.Index{DB: pool}, Log: discard}}
	wrapper := newRepo(t, store, "wrapper")
	w.wrapper = &odb{repo: wrapper}
	sib := newRepo(t, store, "sib")
	brk := newRepo(t, store, "brk")

	w.root = testkit.Commit(t, sib, "", testkit.Text(map[string]string{"a": "a"}), nil, "root")
	w.child = testkit.Commit(t, sib, w.root, testkit.Text(map[string]string{"b": "b"}), nil, "child")
	w.twin = testkit.Commit(t, sib, w.root, testkit.Text(map[string]string{"c": "c"}), nil, "twin")
	w.untagged = testkit.Commit(t, sib, w.child, testkit.Text(map[string]string{"d": "d"}), nil, "untagged")
	so := &odb{repo: sib}
	w.bad = rawObject(t, so, "commit", "tree "+emptyTree+"\nparent "+strings.Repeat("5", 40)+
		"\nauthor a <a> 1 +0000\ncommitter a <a> 1 +0000\n\nbad\n")
	for tag, sha := range map[string]string{"2026.930.1": w.root, "2026.930.2": w.child, "2026.0930.2": w.twin, "2026.930.5": w.bad, "2026.930.9": emptyTree} {
		testkit.SetRef(t, sib, "refs/tags/"+tag, sha)
	}
	if err := os.RemoveAll(filepath.Join(brk.Dir, "objects")); err != nil {
		t.Fatal(err)
	}

	modules := "[submodule \"sib\"]\n\tpath = sub\n[submodule \"ghost\"]\n\tpath = gone\n[submodule \"brk\"]\n\tpath = bro\n[submodule \"blank\"]\n\tpath = \n"
	commit := func(gitmodules string) string {
		files := map[string]string{"x": "x"}
		if gitmodules != "" {
			files[".gitmodules"] = gitmodules
		}
		return testkit.Commit(t, wrapper, "", testkit.Text(files), nil, "w")
	}
	w.head = commit(modules)
	w.unparsable = commit("[[[ not a config\n")
	w.none = commit("")
	w.ambiguous = commit("[submodule \"a\"]\n\tpath = sub\n[submodule \"b\"]\n\tpath = sub\n")
	w.empty = commit("[submodule \"a\"]\n\turl = ../a.git\n")
	w.big = commit("#" + strings.Repeat("x", maxGitmodulesBytes) + "\n")

	for repo, name := range map[string]string{"sib": "sib", "r-not-on-this-host": "ghost", "brk": "brk"} {
		if _, _, err := w.d.Names.Apply(ctx, repo, "proj", "slug-proj", []string{name}, 1); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func gitlink(sha string) *entry { return &entry{"160000", sha} }

func TestTheGitlinkRuleDeclinesWithAReason(t *testing.T) {
	ctx := context.Background()
	w := newGitlinkWorld(t)
	const lead = "the conflict at sub is not one this service can decide: "
	// olderGit is the reason git 2.39 (CI) gives instead: it reads a missing
	// parent as "not an ancestor" where newer git fails. Either way the rule
	// declines, never pins.
	olderGit := map[string]string{
		"history unreadable": "2026.930.5 of 'sib' is the later release but does not contain 2026.930.1, so pinning it would drop released work",
	}
	for _, c := range []struct {
		name         string
		path         string
		ours, theirs *entry
		head         string
		want         string
	}{
		{"a side without the submodule", "sub", &entry{"100644", w.root}, gitlink(w.child), w.head,
			"one side does not have the submodule at all, which is a person's call"},
		{"the same pin", "sub", gitlink(w.root), gitlink(w.root), w.head,
			"both sides pin the same commit, so there is nothing to decide"},
		{"unparsable", "sub", gitlink(w.root), gitlink(w.child), w.unparsable,
			"the submodule declarations at h could not be parsed"},
		{"no .gitmodules", "sub", gitlink(w.root), gitlink(w.child), w.none,
			"no submodule is declared there at h"},
		{"no path declared", "sub", gitlink(w.root), gitlink(w.child), w.empty,
			"no submodule is declared there at h"},
		{"two declarations", "sub", gitlink(w.root), gitlink(w.child), w.ambiguous,
			"two submodules are declared there at h"},
		{"not on this host", "gone", gitlink(w.root), gitlink(w.child), w.head,
			"'ghost' names no repository this host holds"},
		{"ours untagged", "sub", gitlink(w.untagged), gitlink(w.child), w.head,
			short(w.untagged) + " is not a release tag of 'sib'"},
		{"the same version", "sub", gitlink(w.twin), gitlink(w.child), w.head,
			"both releases of 'sib' carry the same version"},
		// A missing parent is an error to newer git; git 2.39 (CI) reads it as
		// "not an ancestor". Either way the rule must decline, never pin.
		{"history unreadable", "sub", gitlink(w.root), gitlink(w.bad), w.head,
			"the rule could not read what it needs: "},
		{"sibling unreadable", "bro", gitlink(w.root), gitlink(w.child), w.head,
			"the rule could not read what it needs: "},
		{"declarations too large", "sub", gitlink(w.root), gitlink(w.child), w.big,
			"the rule could not read what it needs: .gitmodules is larger than 1048576 bytes"},
	} {
		rule := newGitlinkRule(w.d, w.wrapper, "proj")
		decided, why := rule.decide(ctx, c.path, c.ours, c.theirs, c.head, "h")
		want := strings.Replace(lead, "sub", c.path, 1) + c.want
		alt, hasAlt := olderGit[c.name]
		ok := strings.HasPrefix(why, want) || hasAlt && why == strings.Replace(lead, "sub", c.path, 1)+alt
		if decided != nil || !ok {
			t.Errorf("%s: %v %q, want %q", c.name, decided, why, want)
		}
	}

	// Decided: the newer release contains the older one.
	rule := newGitlinkRule(w.d, w.wrapper, "proj")
	decided, why := rule.decide(ctx, "sub", gitlink(w.child), gitlink(w.root), w.head, "h")
	if decided == nil || decided.To != w.child || decided.Tag != "2026.930.2" {
		t.Fatalf("decided: %v %q", decided, why)
	}

	// The name index is down: the path stands as a conflict and says so.
	w.d.Names = &names.Index{DB: brokenDB{}}
	rule = newGitlinkRule(w.d, w.wrapper, "proj")
	if _, why := rule.decide(ctx, "sub", gitlink(w.child), gitlink(w.root), w.head, "h"); !strings.Contains(why, "could not be looked up") {
		t.Fatalf("outage: %q", why)
	}
	// A wrapper git cannot read cannot say what it declares.
	rule = newGitlinkRule(w.d, broken(t), "proj")
	if _, why := rule.decide(ctx, "sub", gitlink(w.child), gitlink(w.root), w.head, "h"); !strings.Contains(why, "could not read what it needs") {
		t.Fatalf("broken wrapper: %q", why)
	}
}

// One declaration file is read once per fold, and a blank path declares
// nothing.
func TestDeclarationsAreReadOnce(t *testing.T) {
	ctx := context.Background()
	w := newGitlinkWorld(t)
	rule := newGitlinkRule(w.d, w.wrapper, "proj")
	first, err := rule.declarationsAt(ctx, w.head)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 3 || first["sub"] != "sib" || first["gone"] != "ghost" || first["bro"] != "brk" {
		t.Fatalf("declared %v", first)
	}
	first["sub"] = "changed"
	if again, _ := rule.declarationsAt(ctx, w.head); again["sub"] != "changed" {
		t.Fatal("declarations were read twice")
	}
}

// A line or a side with a NUL in it is never a version bump.
func TestABinarySideIsNoManifest(t *testing.T) {
	ctx := context.Background()
	o := &odb{repo: newRepo(t, newStore(t), "r1")}
	if _, _, ok := choose(formatFor("pom.xml"), "pom.xml", 1, "<v>1.0</v>\x00", "<v>1.1</v>"); ok {
		t.Fatal("a line with a NUL was decided")
	}
	text, err := hashObject(ctx, o, "blob", []byte("<v>1.0</v>\n"))
	if err != nil {
		t.Fatal(err)
	}
	bin, err := hashObject(ctx, o, "blob", []byte("<v>1.1</v>\x00\n"))
	if err != nil {
		t.Fatal(err)
	}
	content, versions, ok, err := decideVersions(ctx, o, "pom.xml", nil, &entry{"100644", text}, &entry{"100644", bin})
	if ok || err != nil || content != nil || versions != nil {
		t.Fatalf("binary: %q %v %v %v", content, versions, ok, err)
	}
}
