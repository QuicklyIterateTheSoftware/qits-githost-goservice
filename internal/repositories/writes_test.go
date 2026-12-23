package repositories_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

func TestMember(t *testing.T) {
	for a, want := range map[string]bool{"SERVICE": true, "IMAGE": true, "PROJECT": false, "FORK": false, "SERVICE_TEMPLATE": false, "AGENT_CONFIG": false} {
		if repositories.Member(ptr(a)) != want {
			t.Errorf("%s", a)
		}
	}
	if !repositories.Member(nil) {
		t.Error("no archetype is judged a member")
	}
}

func TestProjectByIDOrSlug(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	if _, err := x.Upsert(ctx, "w", repositories.Input{ProjectID: "p1", ProjectSlug: "qits"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"p1", "qits"} {
		if got, err := x.Project(ctx, p); err != nil || got != (repositories.Project{ID: "p1", Slug: "qits"}) {
			t.Fatalf("%s: %+v %v", p, got, err)
		}
	}
	if _, err := x.Project(ctx, "nobody"); !errors.Is(err, repositories.ErrNoProject) {
		t.Fatal(err)
	}
}

// A created row answers to its name alone, revision 0, with a short slug;
// a taken name and an existing row are refused.
func TestCreate(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	in := repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("qits-release-service"), MainBranch: ptr("main"),
		Archetype: ptr("SERVICE"), Component: ptr("qits-release"), BackupURL: ptr("https://forge/qits-release-service.git"), Names: []string{"ignored"}}
	if err := x.Create(ctx, "r1", in); err != nil {
		t.Fatal(err)
	}
	r, _ := x.Get(ctx, "r1")
	if *r.Name != "qits-release-service" || !slices.Equal(r.Names, []string{"qits-release-service"}) || r.NamesRevision != 0 ||
		*r.ShortSlug != "qrels" || *r.Component != "qits-release" || *r.BackupURL != "https://forge/qits-release-service.git" {
		t.Fatalf("%+v", r)
	}
	if err := x.Create(ctx, "r2", in); !errors.Is(err, repositories.ErrNameTaken) {
		t.Fatalf("taken: %v", err)
	}
	in.Name = ptr("other")
	if err := x.Create(ctx, "r1", in); !errors.Is(err, repositories.ErrExists) {
		t.Fatalf("exists: %v", err)
	}
	// The same plain slug is taken: the next one is proposed.
	in.ProjectID = "p2"
	in.Name = ptr("qits-release-service")
	if err := x.Create(ctx, "r3", in); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.Get(ctx, "r3"); *r.ShortSlug == "qrels" {
		t.Fatalf("slug %v", *r.ShortSlug)
	}
	// A name no slug can be proposed for gets none.
	if err := x.Create(ctx, "r4", repositories.Input{ProjectID: "p3", ProjectSlug: "123", Name: ptr("x")}); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.Get(ctx, "r4"); r.ShortSlug != nil {
		t.Fatalf("slug %v", *r.ShortSlug)
	}
	// Names a writer stated before go one revision on.
	if _, err := x.Upsert(ctx, "r5", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Names: []string{"old"}, NamesRevision: 7}); err != nil {
		t.Fatal(err)
	}
	if err := x.Delete(ctx, "r5"); err != nil {
		t.Fatal(err)
	}
	if err := x.Create(ctx, "r5", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("new")}); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.Get(ctx, "r5"); r.NamesRevision != 8 || !slices.Equal(r.Names, []string{"new"}) {
		t.Fatalf("%+v", r)
	}
	// Its own name is no conflict.
	if err := x.Delete(ctx, "r5"); err != nil {
		t.Fatal(err)
	}
	if err := x.Create(ctx, "r5", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("new")}); err != nil {
		t.Fatal(err)
	}
}

// A name with no component takes its component letters from the project's slug.
func TestCreateWithNoComponent(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	in := repositories.Input{ProjectID: "p9", ProjectSlug: "names-proof", Name: ptr("names-proof-goservice")}
	if err := x.Create(ctx, "r1", in); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.Get(ctx, "r1"); r.ShortSlug == nil || *r.ShortSlug != "nnams" {
		t.Fatalf("%+v", r)
	}
}

func TestRenameAndRestore(t *testing.T) {
	ctx := context.Background()
	x, pool := rows(t)
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("a"), Names: []string{"a", "alias"}, NamesRevision: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Upsert(ctx, "r2", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("b"), Names: []string{"b"}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Rename(ctx, "r1", "b"); !errors.Is(err, repositories.ErrNameTaken) {
		t.Fatalf("taken: %v", err)
	}
	was, err := x.Rename(ctx, "r1", "c")
	if err != nil || !was.Changed || *was.Previous != "a" || !slices.Equal(was.Names, []string{"a", "alias"}) {
		t.Fatalf("%+v %v", was, err)
	}
	if r, _ := x.Get(ctx, "r1"); *r.Name != "c" || !slices.Equal(r.Names, []string{"c"}) || r.NamesRevision != 4 {
		t.Fatalf("%+v", r)
	}
	if again, err := x.Rename(ctx, "r1", "c"); err != nil || again.Changed {
		t.Fatalf("again %+v %v", again, err)
	}
	if err := x.Restore(ctx, "r1", was); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.Get(ctx, "r1"); *r.Name != "a" || !slices.Equal(r.Names, []string{"a", "alias"}) {
		t.Fatalf("restored %+v", r)
	}
	if _, err := x.Rename(ctx, "nothing", "c"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatal(err)
	}
	if err := x.Restore(ctx, "nothing", was); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatal(err)
	}
	// A row whose project this host no longer knows cannot be renamed.
	if _, err := pool.Exec(ctx, "delete from project"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Rename(ctx, "r1", "d"); !errors.Is(err, repositories.ErrNoProject) {
		t.Fatal(err)
	}
	if err := x.Restore(ctx, "r1", was); !errors.Is(err, repositories.ErrNoProject) {
		t.Fatal(err)
	}
}

func TestMainBranchAndCatalog(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("a"), Archived: true}); err != nil {
		t.Fatal(err)
	}
	if err := x.SetMainBranch(ctx, "r1", "trunk"); err != nil {
		t.Fatal(err)
	}
	c := repositories.Catalog{Component: ptr("qits-a"), Archetype: ptr("DAEMON"), BackupURL: ptr("https://f/a.git"), ConfigWarning: ptr("w")}
	if err := x.SetCatalog(ctx, "r1", c); err != nil {
		t.Fatal(err)
	}
	r, _ := x.Get(ctx, "r1")
	if *r.MainBranch != "trunk" || *r.Component != "qits-a" || *r.Archetype != "DAEMON" || !r.Archived || *r.BackupURL != "https://f/a.git" || *r.ConfigWarning != "w" {
		t.Fatalf("%+v", r)
	}
	if err := x.SetMainBranch(ctx, "nothing", "x"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatal(err)
	}
	if err := x.SetCatalog(ctx, "nothing", c); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatal(err)
	}
}

// Every database step of the writes that fails makes the write fail.
func TestEveryDatabaseFaultOfAWriteIsReported(t *testing.T) {
	ctx := context.Background()
	x, pool := rows(t)
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("a"), Names: []string{"a"}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	reset := func() {
		for _, sql := range []string{"delete from repository where id <> 'r1'", "delete from repository_name where repository_id <> 'r1'",
			"delete from repository_names_revision where repository_id <> 'r1'"} {
			if _, err := pool.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("a"), Names: []string{"a"}, NamesRevision: 100}); err != nil {
			t.Fatal(err)
		}
	}
	ops := map[string]func(*repositories.Rows) error{
		"project": func(r *repositories.Rows) error { _, err := r.Project(ctx, "qits"); return err },
		"create": func(r *repositories.Rows) error {
			return r.Create(ctx, "r9", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("qits-ci-service")})
		},
		"rename": func(r *repositories.Rows) error { _, err := r.Rename(ctx, "r1", "b"); return err },
		"restore": func(r *repositories.Rows) error {
			return r.Restore(ctx, "r1", repositories.Renamed{Previous: ptr("a"), Names: []string{"a"}})
		},
		"main":    func(r *repositories.Rows) error { return r.SetMainBranch(ctx, "r1", "x") },
		"catalog": func(r *repositories.Rows) error { return r.SetCatalog(ctx, "r1", repositories.Catalog{}) },
	}
	for name, op := range ops {
		steps := 0
		for n := 1; n < 100; n++ {
			reset()
			f := &faulty{DB: pool, fail: n}
			err := op(&repositories.Rows{DB: f, PublicURL: origin})
			if f.step < n {
				if err != nil {
					t.Fatalf("%s: no fault at step %d, still %v", name, n, err)
				}
				steps = n - 1
				break
			}
			if !errors.Is(err, errFault) {
				t.Errorf("%s: fault at step %d: %v", name, n, err)
			}
		}
		if steps == 0 {
			t.Fatalf("%s took no steps", name)
		}
	}
}

// A row id is a version 7 UUID, and no two are alike.
func TestNewID(t *testing.T) {
	a, b := repositories.NewID(), repositories.NewID()
	if len(a) != 36 || a[14] != '7' || !strings.ContainsAny(a[19:20], "89ab") || a == b {
		t.Fatalf("%s %s", a, b)
	}
}

func TestArchiveAndUnarchiveRow(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	if _, err := x.Upsert(ctx, "r1", repositories.Input{
		ProjectID: "p1", ProjectSlug: "qits", Name: ptr("svc-a"),
		BackupURL: ptr("https://github.com/org/svc-a.git"), Names: []string{"svc-a"}, NamesRevision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Upsert(ctx, "r2", repositories.Input{
		ProjectID: "p1", ProjectSlug: "qits", Name: ptr("archived_taken"),
		Names: []string{"archived_taken"}, NamesRevision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	if err := x.Archive(ctx, "r1", "archived_taken", nil, at); !errors.Is(err, repositories.ErrNameTaken) {
		t.Fatalf("expected ErrNameTaken, got %v", err)
	}
	if err := x.Archive(ctx, "r1", "archived_svc-a", ptr("https://github.com/org/archived_svc-a.git"), at); err != nil {
		t.Fatal(err)
	}
	r, err := x.Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Archived || r.ArchivedAt == nil || *r.ArchivedAt != "2026-12-12T09:00:00Z" ||
		*r.Name != "archived_svc-a" || !slices.Equal(r.Names, []string{"archived_svc-a"}) ||
		*r.BackupURL != "https://github.com/org/archived_svc-a.git" {
		t.Fatalf("archived row: %+v", r)
	}
	if err := x.Unarchive(ctx, "r1", "svc-a", ptr("https://github.com/org/svc-a.git")); err != nil {
		t.Fatal(err)
	}
	r, err = x.Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Archived || r.ArchivedAt != nil || *r.Name != "svc-a" || !slices.Equal(r.Names, []string{"svc-a"}) ||
		*r.BackupURL != "https://github.com/org/svc-a.git" {
		t.Fatalf("unarchived row: %+v", r)
	}
}
