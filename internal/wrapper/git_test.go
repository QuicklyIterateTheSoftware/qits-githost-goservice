package wrapper_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	. "qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// These tests move the branch between building a wrapper commit and moving
// the ref (Writer.BeforeUpdate, export_test.go).

const sub = "0123456789abcdef0123456789abcdef01234567"

func bare(t *testing.T, id string) (*gitrepo.Store, *gitrepo.Repo) {
	t.Helper()
	s, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Create(context.Background(), id, "main")
	if err != nil {
		t.Fatal(err)
	}
	return s, r
}

// wrapperRepo is a wrapper whose main declares one submodule.
func wrapperRepo(t *testing.T) *gitrepo.Repo {
	t.Helper()
	_, r := bare(t, "w")
	gm := "[submodule \"a\"]\n\tpath = components/a/a\n\turl = ../a.git\n"
	c := testkit.Commit(t, r, "", testkit.Text(map[string]string{GitmodulesPath: gm, "README.md": "# w\n"}), map[string]string{"components/a/a": sub},
		"chore(platform): start\n")
	testkit.SetRef(t, r, "refs/heads/main", c)
	return r
}

type bus struct{ events []eventstream.Event }

func (b *bus) Publish(_ context.Context, e eventstream.Event) (string, error) {
	b.events = append(b.events, e)
	return "1", nil
}

func add(name string) Change {
	return Change{
		Amend:    func(c string) (string, error) { return Add(c, name, "components/"+name) },
		Gitlinks: map[string]string{"components/" + name + "/" + name: sub},
		Message:  "chore(platform): add components/" + name + "/" + name + " to the project",
	}
}

func show(t *testing.T, r *gitrepo.Repo, args ...string) string {
	t.Helper()
	out, err := r.Run(context.Background(), nil, args...)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestCommitAddsTheEntryAndTheGitlink(t *testing.T) {
	ctx := context.Background()
	r := wrapperRepo(t)
	before, _ := Tip(ctx, r, "main")
	b := &bus{}
	w := &Writer{Ident: Ident{Name: "qits <x>", Email: "qits@local"}, Announcer: &events.Announcer{Bus: b}}
	sha, changed, err := w.Commit(ctx, r, events.Address{RepoID: "w", ProjectID: "p", RepoName: "qits-qits"}, "main", add("b"))
	if err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	if tip, _ := Tip(ctx, r, "main"); tip != sha {
		t.Fatalf("main is at %s, not %s", tip, sha)
	}
	if parents := strings.Fields(show(t, r, "rev-list", "--parents", "-n", "1", sha)); len(parents) != 2 || parents[1] != before {
		t.Fatalf("parents %v", parents)
	}
	if msg := show(t, r, "log", "-1", "--format=%s|%an|%ae", sha); msg != "chore(platform): add components/b/b to the project|qits x|qits@local\n" {
		t.Fatalf("%q", msg)
	}
	if link, _ := GitlinkAt(ctx, r, sha, "components/b/b"); link != sub {
		t.Fatalf("gitlink %q", link)
	}
	gm, _, err := Gitmodules(ctx, r, "main")
	if err != nil || !strings.HasSuffix(gm, "[submodule \"b\"]\n\tpath = components/b/b\n\turl = ../b.git\n\tbranch = main\n\tignore = all\n\tupdate = merge\n") {
		t.Fatalf("%q %v", gm, err)
	}
	if len(b.events) != 1 || b.events[0].Name != events.PublishCommit {
		t.Fatalf("events %+v", b.events)
	}

	// The same change again makes no commit.
	again, changed, err := w.Commit(ctx, r, events.Address{RepoID: "w"}, "main", add("b"))
	if err != nil || changed || again != sha || len(b.events) != 1 {
		t.Fatalf("again: %s %v %v", again, changed, err)
	}

	// A removal takes the entry and the gitlink out; no announcer is fine.
	w.Announcer = nil
	gone, changed, err := w.Commit(ctx, r, events.Address{RepoID: "w"}, "main", Change{
		Amend:    func(c string) (string, error) { return Remove(c, "b") },
		Removals: []string{"components/b/b"},
		Message:  "chore(platform): remove components/b/b from the project",
	})
	if err != nil || !changed {
		t.Fatal(err)
	}
	if link, _ := GitlinkAt(ctx, r, gone, "components/b/b"); link != "" {
		t.Fatal("the gitlink stayed")
	}
	if link, _ := GitlinkAt(ctx, r, gone, "components/a/a"); link != sub {
		t.Fatal("the other gitlink went")
	}
}

// Another writer moving main between the read and the ref update loses this
// commit nothing: it is built again on the new tip, and both changes land.
func TestCommitRidesOutAMovedMain(t *testing.T) {
	ctx := context.Background()
	r := wrapperRepo(t)
	w := &Writer{Ident: Ident{Name: "qits", Email: "qits@local"}}
	w.BeforeUpdate(func(attempt int) {
		if attempt == 1 {
			w.BeforeUpdate(nil)
			if _, _, err := (&Writer{Ident: w.Ident}).Commit(ctx, r, events.Address{RepoID: "w"}, "main", add("other")); err != nil {
				t.Fatal(err)
			}
		}
	})
	sha, changed, err := w.Commit(ctx, r, events.Address{RepoID: "w"}, "main", add("b"))
	if err != nil || !changed {
		t.Fatal(err)
	}
	gm, _, _ := Gitmodules(ctx, r, "main")
	entries, _ := Parse(gm)
	if len(entries) != 3 || entries[1].Name != "other" || entries[2].Name != "b" {
		t.Fatalf("%+v", entries)
	}
	if subject := show(t, r, "log", "-1", "--format=%s", sha+"^"); subject != "chore(platform): add components/other/other to the project\n" {
		t.Fatalf("parent %q", subject)
	}
}

// A main that moves on every attempt is ErrMoved, and the branch keeps what
// the other writer put there.
func TestCommitGivesUpWhenMainKeepsMoving(t *testing.T) {
	ctx := context.Background()
	r := wrapperRepo(t)
	w := &Writer{Ident: Ident{Name: "qits", Email: "qits@local"}, Attempts: 2}
	n := 0
	w.BeforeUpdate(func(int) {
		n++
		other := testkit.Commit(t, r, "", testkit.Text(map[string]string{"x": strings.Repeat("x", n)}), nil, "chore(platform): elsewhere\n")
		testkit.SetRef(t, r, "refs/heads/main", other)
	})
	_, _, err := w.Commit(ctx, r, events.Address{RepoID: "w"}, "main", add("b"))
	if !errors.Is(err, ErrMoved) || n != 2 {
		t.Fatalf("%v after %d", err, n)
	}
}

func TestCommitRefusals(t *testing.T) {
	ctx := context.Background()
	r := wrapperRepo(t)
	w := &Writer{Ident: Ident{Name: "qits", Email: "qits@local"}}
	addr := events.Address{RepoID: "w"}
	if _, _, err := w.Commit(ctx, r, addr, "nothing", add("b")); !errors.Is(err, ErrNoBranch) {
		t.Fatalf("no branch: %v", err)
	}
	bad := add("b")
	bad.Message = "add b"
	if _, _, err := w.Commit(ctx, r, addr, "main", bad); err == nil {
		t.Fatal("a message in no accepted form")
	}
	taken := add("b")
	taken.Amend = func(c string) (string, error) { return Add(c, "a", "components/elsewhere") }
	if _, _, err := w.Commit(ctx, r, addr, "main", taken); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("taken: %v", err)
	}
	// A ref git cannot lock fails the commit without a retry.
	lock := filepath.Join(r.Dir, "refs", "heads", "main.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Commit(ctx, r, addr, "main", add("b")); err == nil || errors.Is(err, ErrMoved) {
		t.Fatalf("locked: %v", err)
	}
	_ = os.Remove(lock)
	// A gitlink at the .gitmodules path makes the file unreadable.
	odd := testkit.Commit(t, r, "", nil, map[string]string{GitmodulesPath: sub}, "chore(platform): odd\n")
	testkit.SetRef(t, r, "refs/heads/odd", odd)
	if _, _, err := w.Commit(ctx, r, addr, "odd", add("b")); !errors.Is(err, ErrNotAFile) {
		t.Fatalf("not a file: %v", err)
	}
	if _, _, err := Gitmodules(ctx, r, "odd"); !errors.Is(err, ErrNotAFile) {
		t.Fatalf("read: %v", err)
	}
	for _, unsafe := range []Change{
		{Amend: add("b").Amend, Removals: []string{"../x"}, Message: add("b").Message},
		{Amend: add("b").Amend, Gitlinks: map[string]string{"components/../x": sub}, Message: add("b").Message},
	} {
		if _, _, err := w.Commit(ctx, r, addr, "main", unsafe); !errors.Is(err, ErrPath) {
			t.Fatalf("unsafe path: %v", err)
		}
	}
	// A pin that is no sha fails in git.
	broken := add("b")
	broken.Gitlinks = map[string]string{"components/b/b": "not-a-sha"}
	if _, _, err := w.Commit(ctx, r, addr, "main", broken); err == nil {
		t.Fatal("a broken gitlink")
	}
}

// A repository whose files are gone fails every read with git's error.
func TestGitFaultsAreErrors(t *testing.T) {
	ctx := context.Background()
	r := wrapperRepo(t)
	tip, _ := Tip(ctx, r, "main")
	if err := os.RemoveAll(filepath.Join(r.Dir, "objects")); err != nil {
		t.Fatal(err)
	}
	w := &Writer{Ident: Ident{Name: "qits", Email: "qits@local"}}
	if _, _, err := w.Commit(ctx, r, events.Address{RepoID: "w"}, "main", add("b")); err == nil {
		t.Fatal("commit")
	}
	if _, _, err := ReadFile(ctx, r, tip, GitmodulesPath); err == nil {
		t.Fatal("read file")
	}
	if _, err := GitlinkAt(ctx, r, tip, "components/a/a"); err == nil {
		t.Fatal("gitlink")
	}
	if _, err := w.Seed(ctx, r, events.Address{RepoID: "w"}, "next", Template(RepositoryTemplate), SeedMessage); err == nil {
		t.Fatal("seed")
	}
	if err := os.RemoveAll(filepath.Join(r.Dir, "refs")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Commit(ctx, r, events.Address{RepoID: "w"}, "main", add("b")); err == nil {
		t.Fatal("commit without refs")
	}
}

func TestReadFileRefusesWhatIsNoSmallFile(t *testing.T) {
	ctx := context.Background()
	_, r := bare(t, "r")
	c := testkit.Commit(t, r, "", map[string][]byte{"big": make([]byte, MaxFileBytes+1), "dir/x": []byte("x")}, nil, "chore(platform): files\n")
	if _, _, err := ReadFile(ctx, r, c, "big"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("big: %v", err)
	}
	if _, _, err := ReadFile(ctx, r, c, "dir"); !errors.Is(err, ErrNotAFile) {
		t.Fatalf("dir: %v", err)
	}
	if raw, ok, err := ReadFile(ctx, r, c, "dir/x"); err != nil || !ok || string(raw) != "x" {
		t.Fatalf("x: %q %v %v", raw, ok, err)
	}
	if _, ok, err := ReadFile(ctx, r, c, "absent"); ok || err != nil {
		t.Fatal("absent")
	}
	if gm, commit, err := Gitmodules(ctx, r, "main"); gm != "" || commit != "" || err != nil {
		t.Fatal("no branch, no catalog")
	}
}

func TestSeedMakesTheFirstCommit(t *testing.T) {
	ctx := context.Background()
	_, r := bare(t, "r")
	b := &bus{}
	w := &Writer{Ident: Ident{Name: "qits", Email: "qits@local"}, Announcer: &events.Announcer{Bus: b}}
	sha, err := w.Seed(ctx, r, events.Address{RepoID: "r", ProjectID: "p", RepoName: "x"}, "main", Template(RepositoryTemplate), SeedMessage)
	if err != nil {
		t.Fatal(err)
	}
	if tree := show(t, r, "ls-tree", "-r", "--name-only", sha); tree != ".config/qits/repository.yml\n.gitignore\nREADME.md\n" {
		t.Fatalf("%q", tree)
	}
	if subject := show(t, r, "log", "--format=%s %P", "main"); subject != SeedMessage+" \n" {
		t.Fatalf("%q", subject)
	}
	if len(b.events) != 1 {
		t.Fatalf("%+v", b.events)
	}
	// The branch exists now: a second seed does not move it.
	if _, err := w.Seed(ctx, r, events.Address{RepoID: "r"}, "main", Template(RepositoryTemplate), SeedMessage); err == nil {
		t.Fatal("a second seed")
	}
	if _, err := w.Seed(ctx, r, events.Address{RepoID: "r"}, "other", Template(RepositoryTemplate), "seed it"); err == nil {
		t.Fatal("a message in no accepted form")
	}
	if _, err := w.Seed(ctx, r, events.Address{RepoID: "r"}, "other", Tree{Files: map[string][]byte{"../x": nil}}, SeedMessage); !errors.Is(err, ErrPath) {
		t.Fatal("a path git refuses")
	}
	if _, err := w.Seed(ctx, r, events.Address{RepoID: "r"}, "other", Tree{Links: map[string]string{"x": ""}}, SeedMessage); !errors.Is(err, ErrPath) {
		t.Fatal("a link to nothing")
	}
	// A link is committed as mode 120000 holding its target.
	sha, err = w.Seed(ctx, r, events.Address{RepoID: "r"}, "project", Template(ProjectTemplate), ProjectSeedMessage)
	if err != nil {
		t.Fatal(err)
	}
	if got := show(t, r, "ls-tree", sha, "CLAUDE.md"); !strings.HasPrefix(got, "120000 blob ") {
		t.Fatalf("%q", got)
	}
	if got := show(t, r, "cat-file", "-p", sha+":CLAUDE.md"); got != "AGENTS.md" {
		t.Fatalf("%q", got)
	}
}

// CommitFile writes one file on top of a tip and moves the ref from that
// tip, announced; an unchanged file makes no commit; a moved ref is
// ErrMoved. MoveRef creates and moves refs the same way.
func TestCommitFileAndMoveRef(t *testing.T) {
	ctx := context.Background()
	r := wrapperRepo(t)
	tip, _ := Tip(ctx, r, "main")
	b := &bus{}
	w := &Writer{Ident: Ident{Name: "qits", Email: "qits@local"}, Announcer: &events.Announcer{Bus: b}}
	addr := events.Address{RepoID: "w"}
	const ref = "refs/heads/archive/w"
	if err := w.MoveRef(ctx, r, addr, ref, "", tip, "chore(platform): start archive/w"); err != nil {
		t.Fatal(err)
	}
	if err := w.MoveRef(ctx, r, addr, ref, "", tip, "chore(platform): start archive/w"); !errors.Is(err, ErrMoved) {
		t.Fatalf("a second create: %v", err)
	}
	sha, changed, err := w.CommitFile(ctx, r, addr, ref, tip, ConfigPath, []byte("repository:\n  archived: true\n"), "chore(platform): archive w")
	if err != nil || !changed {
		t.Fatal(err)
	}
	if got, _, _ := ReadFile(ctx, r, sha, ConfigPath); string(got) != "repository:\n  archived: true\n" {
		t.Fatalf("%q", got)
	}
	if again, changed, err := w.CommitFile(ctx, r, addr, ref, sha, ConfigPath, []byte("repository:\n  archived: true\n"), "chore(platform): archive w"); err != nil || changed || again != sha {
		t.Fatalf("an unchanged file: %s %v %v", again, changed, err)
	}
	if _, _, err := w.CommitFile(ctx, r, addr, ref, tip, "README.md", []byte("y\n"), "chore(platform): archive w"); !errors.Is(err, ErrMoved) {
		t.Fatalf("from a stale tip: %v", err)
	}
	if len(b.events) == 0 {
		t.Fatal("nothing announced")
	}
	for _, c := range []struct{ path, msg string }{{"../x", "chore(platform): archive w"}, {"a", "not a form"}} {
		if _, _, err := w.CommitFile(ctx, r, addr, ref, sha, c.path, []byte("x"), c.msg); err == nil {
			t.Fatalf("%q %q written", c.path, c.msg)
		}
	}
	if _, _, err := w.CommitFile(ctx, r, addr, ref, sub, "a", []byte("x"), "chore(platform): archive w"); err == nil {
		t.Fatal("onto a missing commit")
	}
	if err := w.MoveRef(ctx, r, addr, "refs/heads/x", "", sub, "chore(platform): x"); err == nil || errors.Is(err, ErrMoved) {
		t.Fatalf("to a missing commit: %v", err)
	}
}
