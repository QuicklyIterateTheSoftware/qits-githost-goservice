package store_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The queries the services use, read back on a real database.
func TestQueriesReadWhatTheyWrite(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	for _, sha := range []string{"c1", "c2", "c3"} {
		n, err := q.InsertLoc(ctx, store.InsertLocParams{RepositoryID: "r1", CommitSha: sha, Payload: "{" + sha + "}"})
		if err != nil || n != 1 {
			t.Fatalf("insert %s: %d %v", sha, n, err)
		}
	}
	if n, err := q.InsertLoc(ctx, store.InsertLocParams{RepositoryID: "r1", CommitSha: "c1", Payload: "x"}); err != nil || n != 0 {
		t.Fatalf("a second insert of one commit: %d %v", n, err)
	}
	if p, err := q.FindLoc(ctx, store.FindLocParams{RepositoryID: "r1", CommitSha: "c2"}); err != nil || p != "{c2}" {
		t.Fatalf("find: %q %v", p, err)
	}
	rows, err := q.FindLocs(ctx, store.FindLocsParams{RepositoryIds: []string{"r1"}, CommitShas: []string{"c1", "c3", "nope"}})
	if err != nil || len(rows) != 2 {
		t.Fatalf("find many: %v %v", rows, err)
	}
	newest, err := q.NewestLocs(ctx, []string{"r1", "r2"})
	if err != nil || len(newest) != 1 || newest[0].RepositoryID != "r1" {
		t.Fatalf("newest: %v %v", newest, err)
	}
	if err := q.PruneLoc(ctx, store.PruneLocParams{RepositoryID: "r1", Kept: 1}); err != nil {
		t.Fatal(err)
	}
	if rows, _ := q.FindLocs(ctx, store.FindLocsParams{RepositoryIds: []string{"r1"}, CommitShas: []string{"c1", "c2", "c3"}}); len(rows) != 1 {
		t.Fatalf("prune kept %d", len(rows))
	}

	if _, err := pool.Exec(ctx, "insert into repository_protection (repository_id, protect_default_branch, updated_at) values ('r1', false, now()), ('r2', true, now())"); err != nil {
		t.Fatal(err)
	}
	overrides, err := q.ProtectionOverrides(ctx)
	if err != nil || len(overrides) != 2 {
		t.Fatalf("overrides: %v %v", overrides, err)
	}
	if on, err := q.ProtectionOverride(ctx, "r2"); err != nil || !on {
		t.Fatalf("override: %v %v", on, err)
	}
}

// WithTx runs the queries inside the transaction: a rollback undoes them.
func TestWithTxRunsInTheTransaction(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q := store.New(pool).WithTx(tx)
	if _, err := q.InsertLoc(ctx, store.InsertLocParams{RepositoryID: "r1", CommitSha: "c1", Payload: "{}"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.FindLoc(ctx, store.FindLocParams{RepositoryID: "r1", CommitSha: "c1"}); err != nil {
		t.Fatalf("the transaction does not see its own row: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(pool).FindLoc(ctx, store.FindLocParams{RepositoryID: "r1", CommitSha: "c1"}); err == nil {
		t.Fatal("the row outlived the rollback")
	}
}

// Every list query, and the counted insert, reports a database that cannot answer.
func TestListQueriesReportAClosedDatabase(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	pool.Close()
	q := store.New(pool)
	if _, err := q.FindLocs(ctx, store.FindLocsParams{RepositoryIds: []string{"r"}, CommitShas: []string{"c"}}); err == nil {
		t.Error("FindLocs")
	}
	if _, err := q.NewestLocs(ctx, []string{"r"}); err == nil {
		t.Error("NewestLocs")
	}
	if _, err := q.NamesOfRepository(ctx, "r"); err == nil {
		t.Error("NamesOfRepository")
	}
	if _, err := q.ProtectionOverrides(ctx); err == nil {
		t.Error("ProtectionOverrides")
	}
	if _, err := q.InsertLoc(ctx, store.InsertLocParams{RepositoryID: "r", CommitSha: "c", Payload: "{}"}); err == nil {
		t.Error("InsertLoc")
	}
}
