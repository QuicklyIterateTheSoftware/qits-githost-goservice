package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/migrations"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
)

func addRows(t *testing.T, rows *repositories.Rows, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := rows.Create(context.Background(), id, repositories.Input{ProjectID: "p1", ProjectSlug: "one", Name: &id}); err != nil {
			t.Fatal(err)
		}
	}
}

// The start check: rows need one repository that opens (qits-4759).
func TestCheckStorage(t *testing.T) {
	create := func(t *testing.T, s *gitrepo.Store, id string) {
		if _, err := s.Create(context.Background(), id, "main"); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name       string
		rows       []string
		set        func(t *testing.T, s *gitrepo.Store)
		refused    bool
		unreadable string
	}{
		{name: "no rows, empty storage"},
		{name: "rows, empty storage", rows: []string{"r-a", "r-b"}, refused: true, unreadable: "0"},
		{name: "rows, no storage root", rows: []string{"r-a", "r-b"}, refused: true, unreadable: "2",
			set: func(t *testing.T, s *gitrepo.Store) {
				if err := os.Remove(s.Root); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "rows, only a repository no row has", rows: []string{"r-a", "r-b"}, refused: true, unreadable: "0",
			set: func(t *testing.T, s *gitrepo.Store) { create(t, s, "r-other") }},
		{name: "the first is missing", rows: []string{"r-a", "r-b"},
			set: func(t *testing.T, s *gitrepo.Store) { create(t, s, "r-b") }},
		{name: "one unreadable, one missing", rows: []string{"r-a", "r-b"}, refused: true, unreadable: "1",
			set: func(t *testing.T, s *gitrepo.Store) { testkit.Unreadable(t, s, "r-a") }},
		{name: "one unreadable, one there", rows: []string{"r-a", "r-b"},
			set: func(t *testing.T, s *gitrepo.Store) {
				testkit.Unreadable(t, s, "r-a")
				create(t, s, "r-b")
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store, err := gitrepo.NewStore(filepath.Join(t.TempDir(), "repositories"), "git")
			if err != nil {
				t.Fatal(err)
			}
			rows := &repositories.Rows{DB: testkit.Database(t)}
			addRows(t, rows, c.rows...)
			if c.set != nil {
				c.set(t, store)
			}
			var logged bytes.Buffer
			err = checkStorage(context.Background(), rows, store, slog.New(slog.NewTextHandler(&logged, nil)))
			if !c.refused {
				if err != nil || logged.Len() > 0 {
					t.Fatalf("refused: %v, logged %s", err, logged.String())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "none of the 2 repositories") || !strings.Contains(err.Error(), store.Root) {
				t.Fatalf("got %v", err)
			}
			if want := c.unreadable != "0"; errors.Is(err, gitrepo.ErrUnreadable) != want {
				t.Fatalf("unreadable is not %v: %v", want, err)
			}
			for _, want := range []string{"level=ERROR", "storage=" + store.Root, "rows=2", "unreadable=" + c.unreadable} {
				if !strings.Contains(logged.String(), want) {
					t.Fatalf("no %q in %s", want, logged.String())
				}
			}
		})
	}
	t.Run("rows that cannot be read", func(t *testing.T) {
		pool := testkit.Database(t)
		pool.Close()
		if err := checkStorage(context.Background(), &repositories.Rows{DB: pool}, &gitrepo.Store{Root: t.TempDir()}, slog.Default()); err == nil {
			t.Fatal("it started")
		}
	})
}

// The whole service: a database with rows and an empty volume does not
// listen, and says why on stderr. The restore README.md describes, a bare
// clone of a twin at the row's id, lets it start; the repository not restored
// is a 404.
func TestRunWithRowsAndEmptyStorage(t *testing.T) {
	idp, _ := environment(t)
	ctx := context.Background()
	pool, err := db.OpenFromEnv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	addRows(t, &repositories.Rows{DB: pool}, "r-a", "r-b")

	root := filepath.Join(os.Getenv("QITS_GITHOST_DATA_DIR"), "repositories")
	if err := run(ctx, func(_, _ net.Addr) { t.Error("it listened") }); err == nil {
		t.Fatal("run ended without an error")
	}
	var stderr bytes.Buffer
	if code := start([]string{"qits-githost-goservice"}, nil, &stderr, nil); code != 1 ||
		!strings.Contains(stderr.String(), "none of the 2 repositories") || !strings.Contains(stderr.String(), root) {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	twin := filepath.Join(t.TempDir(), "twin.git")
	work := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", work},
		{"-C", work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "one"},
		{"clone", "-q", "--bare", work, twin},
		{"clone", "-q", "--bare", twin, filepath.Join(root, "r-b.git")},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	url, stop := serve(t)
	system := idp.Mint(t, []string{auth.RoleSystem}, nil)
	if code, body := call(t, "GET", url+"/git/r-b/info/refs?service=git-upload-pack", system, ""); code != http.StatusOK {
		t.Errorf("the restored repository: %d %s", code, body)
	}
	if code, body := call(t, "GET", url+"/git/r-a", system, ""); code != http.StatusNotFound {
		t.Errorf("the missing repository: %d %s", code, body)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}
