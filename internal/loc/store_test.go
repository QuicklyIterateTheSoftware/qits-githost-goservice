package loc

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func newStore(t *testing.T) (*Store, interface{ Close() }) {
	t.Helper()
	pool := testkit.Database(t)
	return &Store{Deps: &app.Deps{DB: pool, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}}, pool
}

func TestTheStoreKeepsTheNewestCounts(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	if _, ok := s.Find(ctx, "r1", "a"); ok {
		t.Fatal("found a count never stored")
	}
	for _, keys := range [][]Key{nil, {}} {
		if got, err := s.FindAll(ctx, keys); err != nil || len(got) != 0 {
			t.Fatalf("no keys: %v %v", got, err)
		}
	}
	if got, err := s.Newest(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no ids: %v %v", got, err)
	}
	for i := 0; i <= KeptPerRepository; i++ {
		s.SaveQuietly(ctx, "r1", fmt.Sprintf("c%02d", i), fmt.Sprintf(`{"n":%d}`, i))
	}
	// A second save of a stored commit keeps the first payload.
	s.SaveQuietly(ctx, "r1", "c20", `{"n":"other"}`)
	if p, ok := s.Find(ctx, "r1", "c20"); !ok || p != `{"n":20}` {
		t.Fatalf("c20: %q %v", p, ok)
	}
	got, err := s.FindAll(ctx, []Key{{"r1", "c00"}, {"r1", "c01"}, {"r1", "c20"}, {"r2", "c01"}})
	if err != nil || len(got) != 2 || got[Key{"r1", "c01"}] != `{"n":1}` {
		t.Fatalf("find all (c00 is pruned): %v %v", got, err)
	}
	newest, err := s.Newest(ctx, []string{"r1", "r2"})
	if err != nil || len(newest) != 1 || newest["r1"].Payload == "" {
		t.Fatalf("newest %v %v", newest, err)
	}
	// A key the table cannot hold is not stored, and not an error.
	long := strings.Repeat("x", 65)
	s.SaveQuietly(ctx, long, "c", "{}")
	if _, ok := s.Find(ctx, long, "c"); ok {
		t.Fatal("stored an id too long for the table")
	}
}

// A prune that fails takes its insert back.
func TestAFailedPruneStoresNothing(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	for _, stmt := range []string{
		`create function refuse() returns trigger language plpgsql as $$ begin raise exception 'refused'; end $$`,
		`create trigger refuse before delete on repository_loc for each statement execute function refuse()`,
	} {
		if _, err := s.Deps.DB.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.save(ctx, "r1", "c", "{}"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("save: %v", err)
	}
	if _, ok := s.Find(ctx, "r1", "c"); ok {
		t.Fatal("the insert stayed")
	}
}

// Without its database the single reads miss and the bulk reads fail.
func TestTheStoreWithoutItsDatabase(t *testing.T) {
	ctx := context.Background()
	s, pool := newStore(t)
	pool.Close()
	if _, ok := s.Find(ctx, "r1", "c"); ok {
		t.Fatal("found")
	}
	if _, err := s.FindAll(ctx, []Key{{"r1", "c"}}); err == nil {
		t.Fatal("find all")
	}
	if _, err := s.Newest(ctx, []string{"r1"}); err == nil {
		t.Fatal("newest")
	}
	s.SaveQuietly(ctx, "r1", "c", "{}") // logged, not returned
}

func TestCategoryOfPanicsOnAnUnknownLanguage(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "Klingon") {
			t.Fatalf("recovered %v", r)
		}
	}()
	CategoryOf("Klingon")
}

func scanRepo(t *testing.T, git string) (*gitrepo.Repo, string) {
	t.Helper()
	s, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(context.Background(), "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	commit := testkit.Commit(t, repo, "", testkit.Text(map[string]string{".gitattributes": "x.go linguist-generated\n", "a.go": "package a\n"}), nil, "x")
	s.Git = git
	return testkit.Repo(t, s, "r1"), commit
}

func TestScanFaults(t *testing.T) {
	ctx := context.Background()
	// A blob a disk fault lost.
	repo, commit := scanRepo(t, "git")
	e, _, _ := repo.Lookup(ctx, commit, "a.go")
	os.Remove(filepath.Join(repo.Dir, "objects", e.SHA[:2], e.SHA[2:]))
	if _, err := Count(ctx, repo, commit); err == nil {
		t.Fatal("counted a lost blob")
	}
	// No scratch directory for the attributes.
	repo, commit = scanRepo(t, "git")
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "none"))
	if _, err := Scan(ctx, repo, commit); err == nil {
		t.Fatal("scanned without a scratch directory")
	}
	t.Setenv("TMPDIR", t.TempDir())
	// git cannot read the attributes, or the tree into the index.
	for _, op := range []string{"check-attr", "read-tree"} {
		script := filepath.Join(t.TempDir(), "git")
		os.WriteFile(script, []byte("#!/bin/sh\ncase \"$*\" in *"+op+"*) exit 1;; esac\nexec git \"$@\"\n"), 0o755)
		repo, commit = scanRepo(t, script)
		if _, err := Scan(ctx, repo, commit); err == nil {
			t.Errorf("scanned with a failing %s", op)
		}
	}
	// A commit git does not hold.
	if _, err := Scan(ctx, repo, strings.Repeat("0", 40)); err == nil {
		t.Fatal("scanned a missing commit")
	}
}

// The indexer counts what it is handed, in order, and skips what it
// cannot count: a commit or repository not there, a lost blob.
func TestTheIndexerCountsInTheBackground(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	repos, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := repos.Create(ctx, "r1", "main")
	good := testkit.Commit(t, repo, "", testkit.Text(map[string]string{"a.go": "package a\n"}), nil, "x")
	lost := testkit.Commit(t, repo, good, testkit.Text(map[string]string{"b.go": "package b\n"}), nil, "y")
	e, _, _ := repo.Lookup(ctx, lost, "b.go")
	os.Remove(filepath.Join(repo.Dir, "objects", e.SHA[:2], e.SHA[2:]))
	s.SaveQuietly(ctx, "r1", "stored", "{}")
	ix := &Indexer{Repos: repos, Store: s, Log: s.Deps.Log}
	ix.Enqueue("r1", "stored")
	ix.Enqueue("gone", good)
	ix.Enqueue("r1", strings.Repeat("0", 40))
	ix.Enqueue("r1", lost)
	ix.Enqueue("r1", good)
	deadline := time.Now().Add(20 * time.Second)
	for {
		if p, ok := s.Find(ctx, "r1", good); ok {
			if !strings.Contains(p, `"language":"Go","category":"CODE","mainLines":1`) {
				t.Fatalf("payload %s", p)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never counted")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, ok := s.Find(ctx, "r1", lost); ok {
		t.Fatal("counted a commit with a lost blob")
	}
	if _, ok := s.Find(ctx, "gone", good); ok {
		t.Fatal("counted for a repository not there")
	}
}
