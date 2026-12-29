package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func txt(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

// The repository row queries, read back on a real database: the joins bring
// the project slug and the names revision, the lists keep their order.
func TestRepositoryQueriesReadWhatTheyWrite(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	write := func(p store.UpsertRepositoryParams) {
		t.Helper()
		if _, err := q.UpsertRepository(ctx, p); err != nil {
			t.Fatalf("upsert %s: %v", p.ID, err)
		}
	}
	write(store.UpsertRepositoryParams{ID: "r1", ProjectID: "p1", Name: txt("zeta"), MainBranch: txt("main"),
		Archetype: txt("SERVICE"), Component: txt("c"), Archived: true, ConfigWarning: txt("w"),
		BackupUrl: txt("https://b"), LastBackupAt: pgtype.Timestamptz{Time: at, Valid: true},
		LastBackupOutcome: txt("SUCCEEDED"), LastBackupDetail: txt("ok")})
	write(store.UpsertRepositoryParams{ID: "r2", ProjectID: "p1", Name: txt("alpha")})
	write(store.UpsertRepositoryParams{ID: "r3", ProjectID: "p1"}) // no name: last
	write(store.UpsertRepositoryParams{ID: "r0", ProjectID: "p0", Name: txt("omega")})
	must("project", q.UpsertProject(ctx, store.UpsertProjectParams{ProjectID: "p1", Slug: "one"}))
	must("ensure", q.EnsureNamesRevision(ctx, store.EnsureNamesRevisionParams{RepositoryID: "r1", ProjectID: "p1"}))
	must("revision", q.SetNamesRevision(ctx, store.SetNamesRevisionParams{RepositoryID: "r1", ProjectID: "p1", Revision: 4}))

	r, err := q.GetRepository(ctx, "r1")
	must("get", err)
	if r.ProjectSlug.String != "one" || r.Name.String != "zeta" || r.MainBranch.String != "main" ||
		r.Archetype.String != "SERVICE" || r.Component.String != "c" || !r.Archived ||
		r.ConfigWarning.String != "w" || r.BackupUrl.String != "https://b" || !r.LastBackupAt.Time.Equal(at) ||
		r.LastBackupOutcome.String != "SUCCEEDED" || r.LastBackupDetail.String != "ok" ||
		!r.NamesRevision.Valid || r.NamesRevision.Int64 != 4 {
		t.Fatalf("get: %+v", r)
	}
	r0, err := q.GetRepository(ctx, "r0")
	must("get r0", err)
	if r0.ProjectSlug.Valid || r0.NamesRevision.Valid {
		t.Fatalf("a row with no project and no revision reads them as null: %+v", r0)
	}
	if _, err := q.GetRepository(ctx, "nope"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown id: %v", err)
	}

	all, err := q.ListRepositories(ctx)
	must("list", err)
	if got := ids(all, func(r store.ListRepositoriesRow) string { return r.ID }); got != "r2 r1 r3 r0" {
		t.Fatalf("list order (project slug, name, nulls last): %s", got)
	}
	inP1, err := q.ListProjectRepositories(ctx, "p1")
	must("list project", err)
	if got := ids(inP1, func(r store.ListProjectRepositoriesRow) string { return r.ID }); got != "r2 r1 r3" {
		t.Fatalf("project list order: %s", got)
	}
	if none, err := q.ListProjectRepositories(ctx, "p9"); err != nil || len(none) != 0 {
		t.Fatalf("a project with no rows: %v %v", none, err)
	}

	must("name b", q.InsertName(ctx, store.InsertNameParams{ProjectID: "p1", Name: "b", RepositoryID: "r1"}))
	must("name a", q.InsertName(ctx, store.InsertNameParams{ProjectID: "p1", Name: "a", RepositoryID: "r1"}))
	must("name c", q.InsertName(ctx, store.InsertNameParams{ProjectID: "p1", Name: "c", RepositoryID: "r2"}))
	held, err := q.NamesOfRepositories(ctx, []string{"r2", "r1", "r3"})
	must("names", err)
	if len(held) != 3 || held[0] != (store.NamesOfRepositoriesRow{RepositoryID: "r1", Name: "a"}) ||
		held[1].Name != "b" || held[2] != (store.NamesOfRepositoriesRow{RepositoryID: "r2", Name: "c"}) {
		t.Fatalf("names by repository, then name: %+v", held)
	}

	if ok, err := q.ProjectExists(ctx, "p1"); err != nil || !ok {
		t.Fatalf("p1 exists: %v %v", ok, err)
	}
	if ok, err := q.ProjectExists(ctx, "one"); err != nil || ok {
		t.Fatalf("a slug is no project id: %v %v", ok, err)
	}
	if id, err := q.ProjectIDBySlug(ctx, "one"); err != nil || id != "p1" {
		t.Fatalf("by slug: %q %v", id, err)
	}
	if _, err := q.ProjectIDBySlug(ctx, "nope"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown slug: %v", err)
	}

	// A second write replaces every column but keeps the short slug.
	if n, err := q.SetShortSlug(ctx, store.SetShortSlugParams{ID: "r1", ShortSlug: txt("qcis")}); err != nil || n != 1 {
		t.Fatalf("slug: %d %v", n, err)
	}
	write(store.UpsertRepositoryParams{ID: "r1", ProjectID: "p1", Name: txt("zeta")})
	r, _ = q.GetRepository(ctx, "r1")
	if r.ShortSlug.String != "qcis" || r.Archived || r.MainBranch.Valid || r.LastBackupOutcome.Valid {
		t.Fatalf("after the second write: %+v", r)
	}
	if n, err := q.SetShortSlug(ctx, store.SetShortSlugParams{ID: "nope", ShortSlug: txt("abcd")}); err != nil || n != 0 {
		t.Fatalf("slug of an unknown row: %d %v", n, err)
	}

	if n, err := q.DeleteRepository(ctx, "r1"); err != nil || n != 1 {
		t.Fatalf("delete: %d %v", n, err)
	}
	if n, err := q.DeleteRepository(ctx, "r1"); err != nil || n != 0 {
		t.Fatalf("a second delete: %d %v", n, err)
	}
	if _, err := q.ShortSlugHolder(ctx, txt("qcis")); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the deleted row still holds its slug: %v", err)
	}
}

// The repository row queries report a database that cannot answer.
func TestRepositoryQueriesReportAClosedDatabase(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	pool.Close()
	q := store.New(pool)
	if _, err := q.ListRepositories(ctx); err == nil {
		t.Error("ListRepositories")
	}
	if _, err := q.ListProjectRepositories(ctx, "p"); err == nil {
		t.Error("ListProjectRepositories")
	}
	if _, err := q.NamesOfRepositories(ctx, []string{"r"}); err == nil {
		t.Error("NamesOfRepositories")
	}
	if _, err := q.DeleteRepository(ctx, "r"); err == nil {
		t.Error("DeleteRepository")
	}
	if _, err := q.SetShortSlug(ctx, store.SetShortSlugParams{ID: "r", ShortSlug: txt("abcd")}); err == nil {
		t.Error("SetShortSlug")
	}
}

func ids[R any](rows []R, id func(R) string) string {
	s := ""
	for i, r := range rows {
		if i > 0 {
			s += " "
		}
		s += id(r)
	}
	return s
}
