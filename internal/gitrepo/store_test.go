package gitrepo

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

var ident = []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x"}

// fakeGit writes a shell script that stands in for git and returns its path.
func fakeGit(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// seeded is a repository with one commit on main holding a.txt and dir/b.txt.
func seeded(t *testing.T) (*Store, *Repo, string) {
	t.Helper()
	ctx := context.Background()
	s, err := NewStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Git != "git" {
		t.Fatalf("default git %q", s.Git)
	}
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	blob := func(text string) string {
		out, err := repo.Run(ctx, strings.NewReader(text), "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index")}
	for path, text := range map[string]string{"a.txt": "alpha\n", "dir/b.txt": "beta\n"} {
		if _, err := repo.RunEnv(ctx, index, nil, "update-index", "--add", "--cacheinfo", "100644,"+blob(text)+","+path); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := repo.RunEnv(ctx, index, nil, "write-tree")
	if err != nil {
		t.Fatal(err)
	}
	out, err := repo.RunEnv(ctx, ident, nil, "commit-tree", strings.TrimSpace(string(tree)), "-m", "x")
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	if _, err := repo.Run(ctx, nil, "update-ref", "refs/heads/main", sha); err != nil {
		t.Fatal(err)
	}
	return s, repo, sha
}

func TestNewStoreFailsWhereNoDirectoryCanBe(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := NewStore(filepath.Join(file, "repos"), "git"); err == nil {
		t.Fatal("a store below a file")
	}
}

func TestCreateOpenListDelete(t *testing.T) {
	ctx := context.Background()
	s, _, _ := seeded(t)
	for _, id := range []string{"not an id", "absent"} {
		if repo, err := s.Open(id); repo != nil || err != nil {
			t.Fatalf("opened %q: %v %v", id, repo, err)
		}
	}
	if _, err := s.Create(ctx, "-bad", "main"); err == nil {
		t.Fatal("created a bad id")
	}
	if _, err := s.Create(ctx, "r1", "main"); !errors.Is(err, ErrExists) {
		t.Fatalf("second create: %v", err)
	}
	// List skips a directory with a bad id. A file named like a repository and
	// a directory with no HEAD are there and cannot be read.
	os.WriteFile(filepath.Join(s.Root, "file.git"), nil, 0o600)
	os.MkdirAll(filepath.Join(s.Root, "bad id.git"), 0o750)
	os.MkdirAll(filepath.Join(s.Root, "nohead.git"), 0o750)
	if _, err := s.Create(ctx, "r0", "trunk"); err != nil {
		t.Fatal(err)
	}
	ids, unreadable, err := s.List()
	if err != nil || strings.Join(ids, ",") != "file,nohead,r0,r1" {
		t.Fatalf("list %v %v", ids, err)
	}
	if len(unreadable) != 2 || !errors.Is(unreadable["file"], ErrUnreadable) || !errors.Is(unreadable["nohead"], ErrUnreadable) {
		t.Fatalf("unreadable %v", unreadable)
	}
	gone, err := s.Delete("r0")
	if !gone || err != nil {
		t.Fatalf("delete %v %v", gone, err)
	}
	if there, err := s.Exists("r0"); there || err != nil {
		t.Fatalf("deleted, and there: %v %v", there, err)
	}
	if gone, err := s.Delete("r0"); gone || err != nil {
		t.Fatalf("second delete %v %v", gone, err)
	}
	os.RemoveAll(s.Root)
	if _, _, err := s.List(); err == nil {
		t.Fatal("listed a missing root")
	}
}

// A repository deleted after List read the directory is absent, not
// unreadable. The HEAD of the first one is a pipe: List waits there until the
// second one is gone.
func TestListLeavesOutWhatIsDeletedMeanwhile(t *testing.T) {
	s, err := NewStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c"} {
		if _, err := s.Create(context.Background(), id, "main"); err != nil {
			t.Fatal(err)
		}
	}
	head := filepath.Join(s.Path("a"), "HEAD")
	if err := errors.Join(os.Remove(head), syscall.Mkfifo(head, 0o600)); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		ids        []string
		unreadable map[string]error
		err        error
	}
	listed := make(chan answer, 1)
	go func() {
		ids, unreadable, err := s.List()
		listed <- answer{ids, unreadable, err}
	}()
	pipe, err := os.OpenFile(head, os.O_WRONLY, 0) // returns once List reads it
	if err != nil {
		t.Fatal(err)
	}
	if gone, err := s.Delete("b"); !gone || err != nil {
		t.Fatalf("delete %v %v", gone, err)
	}
	pipe.WriteString("ref: refs/heads/main\n")
	pipe.Close()
	if got := <-listed; got.err != nil || strings.Join(got.ids, ",") != "a,c" || len(got.unreadable) != 0 {
		t.Fatalf("got %+v", got)
	}
}

// Only a store that is there and does not hold the repository says that there
// is none. Each fault here fails for root too.
func TestAnUnreadableRepositoryIsNotAbsent(t *testing.T) {
	ctx := context.Background()
	remove := func(part string) func(*testing.T, *Store, *Repo) {
		return func(t *testing.T, _ *Store, r *Repo) {
			if err := os.RemoveAll(filepath.Join(r.Dir, part)); err != nil {
				t.Fatal(err)
			}
		}
	}
	replace := func(path func(*Store, *Repo) string, with func(path string) error) func(*testing.T, *Store, *Repo) {
		return func(t *testing.T, s *Store, r *Repo) {
			if err := os.RemoveAll(path(s, r)); err != nil {
				t.Fatal(err)
			}
			if err := with(path(s, r)); err != nil {
				t.Fatal(err)
			}
		}
	}
	dir := func(_ *Store, r *Repo) string { return r.Dir }
	head := func(_ *Store, r *Repo) string { return filepath.Join(r.Dir, "HEAD") }
	root := func(s *Store, _ *Repo) string { return s.Root }
	loop := func(path string) error { return os.Symlink(path, path) }
	text := func(content string) func(string) error {
		return func(path string) error { return os.WriteFile(path, []byte(content), 0o644) }
	}
	for name, broken := range map[string]func(*testing.T, *Store, *Repo){
		"the directory cannot be read": replace(dir, loop),
		"the directory is a file":      replace(dir, text("")),
		"the directory is elsewhere":   replace(dir, func(path string) error { return os.Symlink("/no/such/volume", path) }),
		"the directory is empty":       replace(dir, func(path string) error { return os.Mkdir(path, 0o750) }),
		"no HEAD":                      remove("HEAD"),
		"HEAD cannot be read":          replace(head, func(path string) error { return os.Mkdir(path, 0o750) }),
		"HEAD is empty":                replace(head, text("")),
		"HEAD is garbage":              replace(head, text("garbage\n")),
		"no objects":                   remove("objects"),
		"no refs":                      remove("refs"),
		"the store is not there":       replace(root, func(string) error { return nil }),
		"the store cannot be read":     replace(root, loop),
		"the store is a file":          replace(root, text("")),
	} {
		t.Run(name, func(t *testing.T) {
			s, r, _ := seeded(t)
			broken(t, s, r)
			repo, err := s.Open("r1")
			if repo != nil || !errors.Is(err, ErrUnreadable) || !strings.Contains(err.Error(), "repository r1 cannot be read: ") {
				t.Fatalf("open: %v %v", repo, err)
			}
			if there, err := s.Exists("r1"); there || !errors.Is(err, ErrUnreadable) {
				t.Fatalf("exists: %v %v", there, err)
			}
			if gone, err := s.Delete("r1"); gone || !errors.Is(err, ErrUnreadable) {
				t.Fatalf("delete: %v %v", gone, err)
			}
			if _, err := s.Create(ctx, "r1", "main"); !errors.Is(err, ErrUnreadable) {
				t.Fatalf("create: %v", err)
			}
		})
	}
}

func TestCreateFailures(t *testing.T) {
	ctx := context.Background()
	// git init fails.
	s, _ := NewStore(t.TempDir(), fakeGit(t, "echo broken >&2; exit 3"))
	if _, err := s.Create(ctx, "r1", "main"); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("init: %v", err)
	}
	// Something that is not a repository sits where it goes.
	s, _ = NewStore(t.TempDir(), "git")
	os.MkdirAll(filepath.Join(s.Path("r1"), "junk"), 0o750)
	if _, err := s.Create(ctx, "r1", "main"); err == nil || errors.Is(err, ErrExists) {
		t.Fatalf("placing: %v", err)
	}
	// Another create lands while this one runs: the loser says it exists.
	root := t.TempDir()
	racer := fakeGit(t, `git "$@" && git init -q --bare "`+filepath.Join(root, "r1.git")+`"`)
	s, _ = NewStore(root, racer)
	if _, err := s.Create(ctx, "r1", "main"); !errors.Is(err, ErrExists) {
		t.Fatalf("race: %v", err)
	}
}

func TestDeleteFailsWhenTheRootIsReadOnly(t *testing.T) {
	s, _, _ := seeded(t)
	os.Chmod(s.Root, 0o500)
	defer os.Chmod(s.Root, 0o750)
	if gone, err := s.Delete("r1"); gone || err == nil {
		t.Fatalf("delete %v %v", gone, err)
	}
}

func TestVersion(t *testing.T) {
	major, minor, err := Version("git")
	if err != nil || major < 2 || minor < 0 {
		t.Fatalf("%d.%d %v", major, minor, err)
	}
	for body, want := range map[string]string{
		"exit 1":                          "exit status 1",
		"echo git version":                "git version said",
		"echo git version 2":              "git version said",
		"echo git version x.1":            "invalid syntax",
		"echo git version 2.39.5.windows": "",
	} {
		_, _, err := Version(fakeGit(t, body))
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", body, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", body, err, want)
		}
	}
	if PackReuse(2, 44) != "multi" || PackReuse(3, 0) != "multi" || PackReuse(2, 39) != "true" {
		t.Fatal("pack reuse")
	}
}

func TestHeadAndResolve(t *testing.T) {
	ctx := context.Background()
	_, repo, sha := seeded(t)
	if b, err := repo.DefaultBranch(ctx); b != "main" || err != nil {
		t.Fatalf("default branch %q %v", b, err)
	}
	for _, rev := range []string{"", "-x", "nothing"} {
		if _, ok, err := repo.ResolveCommit(ctx, rev); ok || err != nil {
			t.Errorf("%q: %v %v", rev, ok, err)
		}
	}
	if got, ok, err := repo.Resolve(ctx, "main"); got != sha || !ok || err != nil {
		t.Fatalf("resolve %q %v %v", got, ok, err)
	}
	if got, err := repo.RefSHA(ctx, "refs/heads/none"); got != "" || err != nil {
		t.Fatalf("absent ref %q %v", got, err)
	}
	// A detached HEAD names no branch.
	os.WriteFile(filepath.Join(repo.Dir, "HEAD"), []byte(sha+"\n"), 0o644)
	if _, err := repo.DefaultBranch(ctx); err == nil || ExitCode(err) != 1 {
		t.Fatalf("detached: %v", err)
	}
	if ExitCode(errors.New("plain")) != -1 {
		t.Fatal("exit code of a plain error")
	}
	if !strings.Contains((&Error{Args: []string{"x"}, Code: 2, Stderr: "boom\n"}).Error(), "git x: exit 2: boom") {
		t.Fatal("error text")
	}
	// A git that cannot run is an error, never a miss.
	broken := &Repo{ID: "r1", Dir: repo.Dir, git: filepath.Join(t.TempDir(), "none")}
	if _, _, err := broken.ResolveCommit(ctx, "main"); err == nil {
		t.Fatal("resolve with no git")
	}
	if _, err := broken.RefSHA(ctx, "refs/heads/main"); err == nil {
		t.Fatal("ref sha with no git")
	}
	if _, err := broken.List(ctx, sha, false); err == nil {
		t.Fatal("list with no git")
	}
}

func TestLookupListAndCat(t *testing.T) {
	ctx := context.Background()
	_, repo, sha := seeded(t)
	root, ok, err := repo.Lookup(ctx, sha, "")
	if !ok || err != nil || root.Type != "tree" || root.Name() != "" {
		t.Fatalf("root %+v %v %v", root, ok, err)
	}
	if _, ok, err := repo.Lookup(ctx, strings.Repeat("0", 40), ""); ok || err != nil {
		t.Fatalf("root of nothing: %v %v", ok, err)
	}
	if _, _, err := repo.Lookup(ctx, strings.Repeat("0", 40), "a.txt"); err == nil {
		t.Fatal("lookup in a missing commit")
	}
	if _, ok, err := repo.Lookup(ctx, sha, "dir/none"); ok || err != nil {
		t.Fatalf("missing path: %v %v", ok, err)
	}
	b, ok, err := repo.Lookup(ctx, sha, "dir/b.txt")
	if !ok || err != nil || b.Name() != "b.txt" || b.Size != 5 || !b.IsFile() {
		t.Fatalf("b %+v %v %v", b, ok, err)
	}
	all, err := repo.List(ctx, sha, true)
	if err != nil || len(all) != 2 || all[1].Path != "dir/b.txt" {
		t.Fatalf("recursive %+v %v", all, err)
	}
	top, err := repo.List(ctx, sha, false)
	if err != nil || len(top) != 2 || top[1].Type != "tree" || top[1].Size != -1 {
		t.Fatalf("top %+v %v", top, err)
	}
	if data, big, err := repo.Cat(ctx, b.SHA, b.Size, 0); string(data) != "beta\n" || big || err != nil {
		t.Fatalf("cat %q %v %v", data, big, err)
	}
	if data, big, err := repo.Cat(ctx, b.SHA, b.Size, 4); data != nil || !big || err != nil {
		t.Fatalf("too big %q %v %v", data, big, err)
	}
	if _, _, err := repo.Cat(ctx, strings.Repeat("1", 40), 1, 10); err == nil {
		t.Fatal("cat of a missing object")
	}
	// parseTree drops records it cannot read.
	got := parseTree([]byte("100644 blob abc 3\tok\x00no tab here\x00100644 blob\tshort\x00\x00"))
	if len(got) != 1 || got[0].Path != "ok" || got[0].Size != 3 {
		t.Fatalf("parse %+v", got)
	}
}

func TestEachBlob(t *testing.T) {
	ctx := context.Background()
	_, repo, sha := seeded(t)
	if err := repo.EachBlob(ctx, nil, func(string, []byte) error { t.Fatal("called"); return nil }); err != nil {
		t.Fatal(err)
	}
	entries, _ := repo.List(ctx, sha, true)
	var shas []string
	for _, e := range entries {
		shas = append(shas, e.SHA)
	}
	var texts []string
	if err := repo.EachBlob(ctx, shas, func(_ string, data []byte) error {
		texts = append(texts, string(data))
		return nil
	}); err != nil || strings.Join(texts, "") != "alpha\nbeta\n" {
		t.Fatalf("%q %v", texts, err)
	}
	stop := errors.New("stop")
	if err := repo.EachBlob(ctx, shas, func(string, []byte) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("stop: %v", err)
	}
	if err := repo.EachBlob(ctx, []string{strings.Repeat("2", 40)}, func(string, []byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing: %v", err)
	}
	if err := repo.EachBlobUpTo(ctx, 5, shas, func(string, []byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "6 bytes, more than 5") {
		t.Fatalf("too large: %v", err)
	}
	noGit := &Repo{ID: "r1", Dir: repo.Dir, git: filepath.Join(t.TempDir(), "none")}
	if err := noGit.EachBlob(ctx, shas, func(string, []byte) error { return nil }); err == nil {
		t.Fatal("no git")
	}
	// git answers everything and then fails.
	failing := &Repo{ID: "r1", Dir: repo.Dir, git: fakeGit(t, `cat >/dev/null; printf 'abc blob 1\nx\n'; echo late >&2; exit 2`)}
	if err := failing.EachBlob(ctx, []string{"abc"}, func(string, []byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "late") {
		t.Fatalf("late failure: %v", err)
	}
}

func TestReadBatchRefusesWhatGitWouldNeverSay(t *testing.T) {
	for in, want := range map[string]string{
		"":                      "reading the header",
		"abc blob\n":            "bad header",
		"abc blob x\n":          "bad size",
		"abc blob -1\n":         "bad size",
		"abc blob 3\nabc\n":     "more than 2",
		"abc blob 2\na":         "reading abc",
		"abc blob 2\nabX":       "no newline",
		"abc blob 2\nab":        "no newline",
		"abc missing\n":         "missing",
		"abc blob 1\na\nnext\n": "",
	} {
		err := readBatch(bufio.NewReader(strings.NewReader(in)), 2, []string{"abc"}, func(string, []byte) error { return nil })
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", in, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
}
