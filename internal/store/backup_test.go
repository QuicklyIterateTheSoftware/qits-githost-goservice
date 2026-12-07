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

// The queries the backups use, read back, and each failing on a closed pool.
func TestBackupQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	for _, r := range []struct{ id, project, twin string }{{"r1", "p1", "https://b/1"}, {"r2", "p2", "https://b/2"}, {"r3", "p1", ""}} {
		if _, err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{ID: r.id, ProjectID: r.project}); err != nil {
			t.Fatal(err)
		}
		if r.twin != "" {
			if _, err := q.SetRepositoryCatalog(ctx, store.SetRepositoryCatalogParams{ID: r.id, BackupUrl: txt(r.twin)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ids, err := q.RepositoriesWithBackupTwin(ctx); err != nil || !slices.Equal(ids, []string{"r1", "r2"}) {
		t.Fatalf("%v %v", ids, err)
	}
	if ids, err := q.ProjectRepositoriesWithBackupTwin(ctx, "p1"); err != nil || !slices.Equal(ids, []string{"r1"}) {
		t.Fatalf("%v %v", ids, err)
	}
	at := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	if n, err := q.RecordBackupOutcome(ctx, store.RecordBackupOutcomeParams{ID: "r1", LastBackupAt: at,
		LastBackupOutcome: txt("FAILED"), LastBackupDetail: txt("d")}); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if r, _ := q.GetRepository(ctx, "r1"); r.LastBackupOutcome.String != "FAILED" || r.LastBackupDetail.String != "d" {
		t.Fatalf("%+v", r)
	}
	for i, id := range []string{"x1", "x2"} {
		p := store.InsertBackupResetParams{ID: id, RepositoryID: "r1", Kind: "FAST_FORWARD", PushedSha: "abc", DecidedBy: "me",
			DecidedAt: pgtype.Timestamptz{Time: time.Now().Add(time.Duration(i) * time.Second), Valid: true}, Reason: "why"}
		if err := q.InsertBackupReset(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err := q.InsertBackupReset(ctx, p); err != nil {
			t.Fatal("a repeated id is not ignored:", err)
		}
	}
	if list, err := q.ListBackupResets(ctx, "r1"); err != nil || len(list) != 2 || list[0].ID != "x2" {
		t.Fatalf("%+v %v", list, err)
	}

	pool.Close()
	if _, err := q.RepositoriesWithBackupTwin(ctx); err == nil {
		t.Error("RepositoriesWithBackupTwin")
	}
	if _, err := q.ProjectRepositoriesWithBackupTwin(ctx, "p1"); err == nil {
		t.Error("ProjectRepositoriesWithBackupTwin")
	}
	if _, err := q.RecordBackupOutcome(ctx, store.RecordBackupOutcomeParams{ID: "r1"}); err == nil {
		t.Error("RecordBackupOutcome")
	}
	if err := q.InsertBackupReset(ctx, store.InsertBackupResetParams{ID: "x3"}); err == nil {
		t.Error("InsertBackupReset")
	}
	if _, err := q.ListBackupResets(ctx, "r1"); err == nil {
		t.Error("ListBackupResets")
	}
}
