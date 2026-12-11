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
	for _, r := range []struct {
		id, project, twin string
		archived          bool
	}{
		{"r1", "p1", "https://b/1", false},
		{"r2", "p2", "https://b/2", false},
		{"r3", "p1", "", false},
		{"r4", "p1", "https://b/4", true},
	} {
		if _, err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{ID: r.id, ProjectID: r.project, Archived: r.archived}); err != nil {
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
	if ids, err := q.ProjectRepositoriesWithBackupTwin(ctx, "p1"); err != nil || !slices.Equal(ids, []string{"r1", "r4"}) {
		t.Fatalf("%v %v", ids, err)
	}
	at := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	if sha, err := q.LastBackupSha(ctx, "r1"); err != nil || sha.Valid {
		t.Fatalf("%v %v", sha, err)
	}
	if n, err := q.RecordBackupFailure(ctx, store.RecordBackupFailureParams{ID: "r1", LastBackupAt: at,
		LastBackupOutcome: txt("FAILED"), LastBackupDetail: txt("d")}); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if r, _ := q.GetRepository(ctx, "r1"); r.LastBackupOutcome.String != "FAILED" || r.LastBackupDetail.String != "d" ||
		r.LastBackupSucceededAt.Valid || r.LastBackupUnsynced.Valid {
		t.Fatalf("%+v", r)
	}
	// A success clears the detail and misses nothing; a failure after it
	// keeps when it was and what it pushed.
	if n, err := q.RecordBackupSuccess(ctx, store.RecordBackupSuccessParams{ID: "r1", LastBackupAt: at,
		LastBackupSha: txt("abc")}); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if r, _ := q.GetRepository(ctx, "r1"); r.LastBackupOutcome.String != "SUCCEEDED" || r.LastBackupDetail.Valid ||
		!r.LastBackupSucceededAt.Time.Equal(r.LastBackupAt.Time) || r.LastBackupUnsynced != (pgtype.Int4{Int32: 0, Valid: true}) {
		t.Fatalf("%+v", r)
	}
	later := pgtype.Timestamptz{Time: at.Time.Add(time.Hour), Valid: true}
	if _, err := q.RecordBackupFailure(ctx, store.RecordBackupFailureParams{ID: "r1", LastBackupAt: later,
		LastBackupOutcome: txt("UNREACHABLE"), LastBackupUnsynced: pgtype.Int4{Int32: 3, Valid: true}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := q.GetRepository(ctx, "r1"); r.LastBackupOutcome.String != "UNREACHABLE" || r.LastBackupUnsynced.Int32 != 3 ||
		!r.LastBackupSucceededAt.Time.Equal(at.Time.Truncate(time.Microsecond)) {
		t.Fatalf("%+v", r)
	}
	if sha, err := q.LastBackupSha(ctx, "r1"); err != nil || sha.String != "abc" {
		t.Fatalf("%v %v", sha, err)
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
	if _, err := q.RecordBackupFailure(ctx, store.RecordBackupFailureParams{ID: "r1"}); err == nil {
		t.Error("RecordBackupFailure")
	}
	if _, err := q.RecordBackupSuccess(ctx, store.RecordBackupSuccessParams{ID: "r1"}); err == nil {
		t.Error("RecordBackupSuccess")
	}
	if _, err := q.LastBackupSha(ctx, "r1"); err == nil {
		t.Error("LastBackupSha")
	}
	if err := q.InsertBackupReset(ctx, store.InsertBackupResetParams{ID: "x3"}); err == nil {
		t.Error("InsertBackupReset")
	}
	if _, err := q.ListBackupResets(ctx, "r1"); err == nil {
		t.Error("ListBackupResets")
	}
}

// A writer's statement of the last backup (the follow, PUT): a success says
// when and that nothing is missed, a failure keeps what the backups know, no
// backup clears it.
func TestUpsertStatesTheLastSuccess(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	upsert := func(outcome string, when time.Time) {
		t.Helper()
		p := store.UpsertRepositoryParams{ID: "r1", ProjectID: "p1"}
		if outcome != "" {
			p.LastBackupOutcome = txt(outcome)
			p.LastBackupAt = pgtype.Timestamptz{Time: when, Valid: true}
		}
		if _, err := q.UpsertRepository(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	want := func(succeeded *time.Time, unsynced *int32) {
		t.Helper()
		r, err := q.GetRepository(ctx, "r1")
		if err != nil {
			t.Fatal(err)
		}
		if (succeeded == nil) == r.LastBackupSucceededAt.Valid || succeeded != nil && !r.LastBackupSucceededAt.Time.Equal(*succeeded) ||
			(unsynced == nil) == r.LastBackupUnsynced.Valid || unsynced != nil && r.LastBackupUnsynced.Int32 != *unsynced {
			t.Fatalf("succeeded %+v, unsynced %+v", r.LastBackupSucceededAt, r.LastBackupUnsynced)
		}
	}
	zero, three := int32(0), int32(3)
	upsert("SUCCEEDED", at)
	want(&at, &zero)
	if _, err := q.RecordBackupFailure(ctx, store.RecordBackupFailureParams{ID: "r1", LastBackupAt: pgtype.Timestamptz{Time: at, Valid: true},
		LastBackupOutcome: txt("FAILED"), LastBackupUnsynced: pgtype.Int4{Int32: 3, Valid: true}}); err != nil {
		t.Fatal(err)
	}
	upsert("FAILED", at.Add(time.Hour))
	want(&at, &three)
	later := at.Add(2 * time.Hour)
	upsert("SUCCEEDED", later)
	want(&later, &zero)
	upsert("", time.Time{})
	want(nil, nil)
	upsert("FAILED", later)
	want(nil, nil)
}
