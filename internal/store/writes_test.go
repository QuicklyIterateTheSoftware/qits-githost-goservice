package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// The queries the githost's own repository writes use, read back.
func TestRepositoryWriteQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	for _, id := range []string{"r1", "r2"} {
		if _, err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{ID: id, ProjectID: "p1"}); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.New(tx).LockProjectRepositories(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)

	count := func(what string, n int64, err error) {
		t.Helper()
		if err != nil || n != 1 {
			t.Fatalf("%s: %d %v", what, n, err)
		}
	}
	n, err := q.SetRepositoryName(ctx, store.SetRepositoryNameParams{ID: "r1", Name: txt("a")})
	count("name", n, err)
	n, err = q.SetRepositoryMainBranch(ctx, store.SetRepositoryMainBranchParams{ID: "r1", MainBranch: txt("trunk")})
	count("main branch", n, err)
	n, err = q.SetRepositoryCatalog(ctx, store.SetRepositoryCatalogParams{ID: "r1", Component: txt("c"), Archetype: txt("DAEMON"),
		BackupUrl: txt("https://b"), ConfigWarning: txt("w")})
	count("catalog", n, err)
	r, _ := q.GetRepository(ctx, "r1")
	if r.Name.String != "a" || r.MainBranch.String != "trunk" || r.Component.String != "c" || r.Archetype.String != "DAEMON" ||
		r.Archived || r.ArchivedAt.Valid || r.BackupUrl.String != "https://b" || r.ConfigWarning.String != "w" {
		t.Fatalf("%+v", r)
	}
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	n, err = q.SetRepositoryArchiveState(ctx, store.SetRepositoryArchiveStateParams{
		ID: "r1", Archived: true, ArchivedAt: pgtype.Timestamptz{Time: at, Valid: true},
		Name: txt("archived_a"), BackupUrl: txt("https://github.com/org/archived_a.git"),
	})
	count("archive state", n, err)
	r, _ = q.GetRepository(ctx, "r1")
	if !r.Archived || !r.ArchivedAt.Valid || !r.ArchivedAt.Time.Equal(at) || r.Name.String != "archived_a" ||
		r.BackupUrl.String != "https://github.com/org/archived_a.git" {
		t.Fatalf("after archive state: %+v", r)
	}
	for _, s := range []struct{ id, slug string }{{"r1", "qzzz"}, {"r2", "qaaa"}} {
		if _, err := q.SetShortSlug(ctx, store.SetShortSlugParams{ID: s.id, ShortSlug: txt(s.slug)}); err != nil {
			t.Fatal(err)
		}
	}
	if held, err := q.HeldShortSlugs(ctx); err != nil || !slices.Equal(held, []string{"qaaa", "qzzz"}) {
		t.Fatalf("%v %v", held, err)
	}

	pool.Close()
	if _, err := q.HeldShortSlugs(ctx); err == nil {
		t.Error("HeldShortSlugs")
	}
	if err := q.LockProjectRepositories(ctx, "p1"); err == nil {
		t.Error("LockProjectRepositories")
	}
	if _, err := q.SetRepositoryName(ctx, store.SetRepositoryNameParams{ID: "r1"}); err == nil {
		t.Error("SetRepositoryName")
	}
	if _, err := q.SetRepositoryMainBranch(ctx, store.SetRepositoryMainBranchParams{ID: "r1"}); err == nil {
		t.Error("SetRepositoryMainBranch")
	}
	if _, err := q.SetRepositoryCatalog(ctx, store.SetRepositoryCatalogParams{ID: "r1"}); err == nil {
		t.Error("SetRepositoryCatalog")
	}
}
