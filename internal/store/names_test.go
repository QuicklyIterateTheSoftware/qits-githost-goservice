package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// The name queries the names service uses, read back on a real database.
func TestNameQueriesReadWhatTheyWrite(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))

	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	must("upsert", q.UpsertProject(ctx, store.UpsertProjectParams{ProjectID: "p1", Slug: "one"}))
	must("upsert again", q.UpsertProject(ctx, store.UpsertProjectParams{ProjectID: "p1", Slug: "uno"}))
	if slug, err := q.ProjectSlug(ctx, "p1"); err != nil || slug != "uno" {
		t.Fatalf("the upsert does not rename the slug: %q %v", slug, err)
	}
	must("insert a", q.InsertName(ctx, store.InsertNameParams{ProjectID: "p1", Name: "b", RepositoryID: "r1"}))
	must("insert b", q.InsertName(ctx, store.InsertNameParams{ProjectID: "p1", Name: "a", RepositoryID: "r1"}))
	names, err := q.NamesOfRepository(ctx, "r1")
	if err != nil || len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Fatalf("names, in name order: %v %v", names, err)
	}
	if id, err := q.ResolveByProjectID(ctx, store.ResolveByProjectIDParams{ProjectID: "p1", Name: "a"}); err != nil || id != "r1" {
		t.Fatalf("resolve by project id: %q %v", id, err)
	}
	if id, err := q.ResolveBySlug(ctx, store.ResolveBySlugParams{Slug: "uno", Name: "b"}); err != nil || id != "r1" {
		t.Fatalf("resolve by slug: %q %v", id, err)
	}
	if _, err := q.ResolveBySlug(ctx, store.ResolveBySlugParams{Slug: "one", Name: "b"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the old slug still resolves: %v", err)
	}

	must("delete one name", q.DeleteProjectNames(ctx, store.DeleteProjectNamesParams{ProjectID: "p1", Names: []string{"b"}}))
	if names, _ := q.NamesOfRepository(ctx, "r1"); len(names) != 1 || names[0] != "a" {
		t.Fatalf("after deleting b: %v", names)
	}
	must("delete names", q.DeleteNamesOfRepository(ctx, "r1"))
	if names, _ := q.NamesOfRepository(ctx, "r1"); len(names) != 0 {
		t.Fatalf("after deleting all: %v", names)
	}

	// The revision row: created at -1, kept by a second ensure, set, locked, deleted.
	must("ensure", q.EnsureNamesRevision(ctx, store.EnsureNamesRevisionParams{RepositoryID: "r1", ProjectID: "p1"}))
	if rev, err := q.GetNamesRevision(ctx, "r1"); err != nil || rev.Revision != -1 || rev.ProjectID != "p1" {
		t.Fatalf("a new revision: %+v %v", rev, err)
	}
	must("set", q.SetNamesRevision(ctx, store.SetNamesRevisionParams{RepositoryID: "r1", ProjectID: "p2", Revision: 7}))
	must("ensure again", q.EnsureNamesRevision(ctx, store.EnsureNamesRevisionParams{RepositoryID: "r1", ProjectID: "p1"}))
	if rev, err := q.LockNamesRevision(ctx, "r1"); err != nil || rev.Revision != 7 || rev.ProjectID != "p2" {
		t.Fatalf("a second ensure overwrote the revision: %+v %v", rev, err)
	}
	must("delete revision", q.DeleteNamesRevision(ctx, "r1"))
	if _, err := q.GetNamesRevision(ctx, "r1"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the revision outlived its delete: %v", err)
	}

	// ReleaseSlug frees a slug held by another project only.
	must("p2", q.UpsertProject(ctx, store.UpsertProjectParams{ProjectID: "p2", Slug: "two"}))
	must("release own", q.ReleaseSlug(ctx, store.ReleaseSlugParams{Slug: "two", ProjectID: "p2"}))
	if slug, err := q.ProjectSlug(ctx, "p2"); err != nil || slug != "two" {
		t.Fatalf("a project released its own slug: %q %v", slug, err)
	}
	must("release other", q.ReleaseSlug(ctx, store.ReleaseSlugParams{Slug: "two", ProjectID: "p1"}))
	if _, err := q.ProjectSlug(ctx, "p2"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the slug was not released: %v", err)
	}
}

// DeleteLoc and DeleteProtection remove a repository's rows and no other.
func TestRepositoryDeletesRemoveOnlyThatRepository(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	for _, r := range []string{"r1", "r2"} {
		if _, err := q.InsertLoc(ctx, store.InsertLocParams{RepositoryID: r, CommitSha: "c", Payload: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, "insert into repository_protection (repository_id, protect_default_branch, updated_at) values ('r1', true, now()), ('r2', true, now())"); err != nil {
		t.Fatal(err)
	}
	if err := q.DeleteLoc(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if err := q.DeleteProtection(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.FindLoc(ctx, store.FindLocParams{RepositoryID: "r1", CommitSha: "c"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("r1's loc survived: %v", err)
	}
	if _, err := q.FindLoc(ctx, store.FindLocParams{RepositoryID: "r2", CommitSha: "c"}); err != nil {
		t.Fatalf("r2's loc went too: %v", err)
	}
	if _, err := q.ProtectionOverride(ctx, "r1"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("r1's protection survived: %v", err)
	}
	if on, err := q.ProtectionOverride(ctx, "r2"); err != nil || !on {
		t.Fatalf("r2's protection went too: %v %v", on, err)
	}
}

// A database whose rows fail to scan, or fail after the last row.
type brokenRows struct {
	pgx.Rows
	scanErr, err error
	left         int
}

func (r *brokenRows) Next() bool                    { r.left--; return r.left >= 0 }
func (r *brokenRows) Scan(...any) error             { return r.scanErr }
func (r *brokenRows) Err() error                    { return r.err }
func (r *brokenRows) Close()                        {}
func (r *brokenRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }

type brokenDB struct{ rows func() *brokenRows }

func (b brokenDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (b brokenDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return b.rows(), nil }
func (b brokenDB) QueryRow(context.Context, string, ...any) pgx.Row        { return nil }

// Every list query reports a row it cannot scan, and an error after the rows.
func TestListQueriesReportBrokenRows(t *testing.T) {
	ctx := context.Background()
	scan, after := errors.New("scan"), errors.New("after")
	lists := map[string]func(*store.Queries) error{
		"FindLocs": func(q *store.Queries) error {
			_, err := q.FindLocs(ctx, store.FindLocsParams{})
			return err
		},
		"NewestLocs": func(q *store.Queries) error {
			_, err := q.NewestLocs(ctx, nil)
			return err
		},
		"NamesOfRepository": func(q *store.Queries) error {
			_, err := q.NamesOfRepository(ctx, "r")
			return err
		},
		"ProtectionOverrides": func(q *store.Queries) error {
			_, err := q.ProtectionOverrides(ctx)
			return err
		},
	}
	for name, list := range lists {
		q := store.New(brokenDB{rows: func() *brokenRows { return &brokenRows{scanErr: scan, left: 1} }})
		if err := list(q); !errors.Is(err, scan) {
			t.Errorf("%s with a row that does not scan: %v", name, err)
		}
		q = store.New(brokenDB{rows: func() *brokenRows { return &brokenRows{err: after} }})
		if err := list(q); !errors.Is(err, after) {
			t.Errorf("%s with an error after the rows: %v", name, err)
		}
	}
}
