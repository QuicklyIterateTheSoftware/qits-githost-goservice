package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// The schema itself holds the short slug to its form and to one row.
func TestTheSchemaGuardsTheShortSlug(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	for _, id := range []string{"r1", "r2"} {
		created, err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{ID: id, ProjectID: "p1"})
		if err != nil || !created {
			t.Fatalf("insert %s: %v %v", id, created, err)
		}
	}
	if created, err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{ID: "r1", ProjectID: "p1"}); err != nil || created {
		t.Fatalf("a second write of r1 is no insert: %v %v", created, err)
	}
	slug := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }
	if n, err := q.SetShortSlug(ctx, store.SetShortSlugParams{ID: "r1", ShortSlug: slug("qcis")}); err != nil || n != 1 {
		t.Fatalf("set: %d %v", n, err)
	}
	code := func(err error) string {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			return pgErr.Code
		}
		return ""
	}
	if _, err := q.SetShortSlug(ctx, store.SetShortSlugParams{ID: "r2", ShortSlug: slug("qcis")}); code(err) != "23505" {
		t.Fatalf("a taken slug: %v", err)
	}
	for _, bad := range []string{"QCIS", "qci", "q1is"} {
		if _, err := q.SetShortSlug(ctx, store.SetShortSlugParams{ID: "r2", ShortSlug: slug(bad)}); code(err) != "23514" {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if id, err := q.ShortSlugHolder(ctx, slug("qcis")); err != nil || id != "r1" {
		t.Fatalf("holder: %q %v", id, err)
	}
}
