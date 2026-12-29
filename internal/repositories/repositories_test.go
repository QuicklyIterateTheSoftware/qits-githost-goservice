package repositories_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const origin = "https://githost.example.test"

func ptr(s string) *string { return &s }

func rows(t *testing.T) (*repositories.Rows, repositories.DB) {
	pool := testkit.Database(t)
	return &repositories.Rows{DB: pool, PublicURL: origin}, pool
}

// A whole row goes in and comes back as the APIs answer it.
func TestUpsertThenGetAnswersTheWholeRow(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 123_000_000, time.UTC)
	created, err := x.Upsert(ctx, "r1", repositories.Input{
		ProjectID: "p1", ProjectSlug: "qits", Name: ptr("qits-ci"), MainBranch: ptr("main"),
		Archetype: ptr("SERVICE"), Component: ptr("qits-ci"), BackupURL: ptr("https://backup/r1"),
		Archived: true, ConfigWarning: ptr("bad yaml"),
		LastBackup: &repositories.BackupInput{Outcome: "FAILED", At: &at, Detail: ptr("timeout")},
		Names:      []string{"qits-ci", "ci", "ci"}, NamesRevision: 3,
	})
	if err != nil || !created {
		t.Fatalf("upsert: %v %v", created, err)
	}
	r, err := x.Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r.ID != "r1" || r.ProjectID != "p1" || *r.ProjectSlug != "qits" || *r.Name != "qits-ci" ||
		*r.MainBranch != "main" || *r.Archetype != "SERVICE" || *r.Component != "qits-ci" ||
		*r.BackupURL != "https://backup/r1" || !r.Archived || *r.ConfigWarning != "bad yaml" ||
		r.ShortSlug != nil || r.NamesRevision != 3 || !slices.Equal(r.Names, []string{"ci", "qits-ci"}) {
		t.Fatalf("get: %+v", r)
	}
	if r.CloneURL == nil || *r.CloneURL != origin+"/git/qits/qits-ci" {
		t.Fatalf("clone url: %v", r.CloneURL)
	}
	if b := r.LastBackup; b == nil || b.Outcome != "FAILED" || b.At == nil || !strings.HasPrefix(*b.At, "2026-12-01T10:00:00.123") || *b.Detail != "timeout" {
		t.Fatalf("last backup: %+v", r.LastBackup)
	}

	// A second write replaces the row; an older name statement leaves the
	// names as they are; a backup with no time has none.
	created, err = x.Upsert(ctx, "r1", repositories.Input{
		ProjectID: "p1", ProjectSlug: "qits", Name: ptr("qits-ci"),
		LastBackup: &repositories.BackupInput{Outcome: "UNREACHABLE"},
		Names:      []string{"other"}, NamesRevision: 2,
	})
	if err != nil || created {
		t.Fatalf("second upsert: %v %v", created, err)
	}
	r, _ = x.Get(ctx, "r1")
	if r.Archived || r.MainBranch != nil || r.LastBackup.At != nil || r.LastBackup.Detail != nil ||
		r.LastBackup.Outcome != "UNREACHABLE" || !slices.Equal(r.Names, []string{"ci", "qits-ci"}) || r.NamesRevision != 3 {
		t.Fatalf("after the second write: %+v", r)
	}
}

// A row nobody stated names for answers an empty set at revision -1, no
// backup, and no clone URL while a part of it is missing.
func TestABareRowAnswersNoNamesAndNoCloneURL(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits"}); err != nil {
		t.Fatal(err)
	}
	r, err := x.Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Names == nil || len(r.Names) != 0 || r.NamesRevision != names.NoRevision || r.LastBackup != nil || r.CloneURL != nil || r.Name != nil {
		t.Fatalf("bare row: %+v", r)
	}
	// Without names in the input the project's slug is still recorded.
	if *r.ProjectSlug != "qits" {
		t.Fatalf("slug: %v", r.ProjectSlug)
	}
	x.PublicURL = ""
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("n")}); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.Get(ctx, "r1"); r.CloneURL != nil {
		t.Fatalf("no origin, still a clone url: %v", *r.CloneURL)
	}
}

func TestCloneURLNeedsEveryPart(t *testing.T) {
	for _, c := range []struct {
		origin     string
		slug, name *string
	}{
		{"", ptr("p"), ptr("n")}, {origin, nil, ptr("n")}, {origin, ptr(""), ptr("n")},
		{origin, ptr("p"), nil}, {origin, ptr("p"), ptr("")},
	} {
		if u := repositories.CloneURL(c.origin, c.slug, c.name); u != nil {
			t.Errorf("%q %v %v: %s", c.origin, c.slug, c.name, *u)
		}
	}
	if u := repositories.CloneURL(origin, ptr("p"), ptr("n")); u == nil || *u != origin+"/git/p/n" {
		t.Fatalf("whole: %v", u)
	}
}

func TestGetAndDeleteRefuseAnUnknownRow(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	if _, err := x.Get(ctx, "nope"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if err := x.Delete(ctx, "nope"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("delete: %v", err)
	}
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Names: []string{"a"}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := x.Delete(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Get(ctx, "r1"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	// The names stay with the name index.
	if id, ok, err := (&names.Index{DB: x.DB}).Resolve(ctx, "qits", "a"); err != nil || !ok || id != "r1" {
		t.Fatalf("names after delete: %q %v %v", id, ok, err)
	}
}

// The lists are ordered and carry each row's own names; a project is found
// by id or slug, and an unknown one lists nothing.
func TestListsAndProjectLists(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	write := func(id, project, slug, name string, n []string) {
		t.Helper()
		if _, err := x.Upsert(ctx, id, repositories.Input{ProjectID: project, ProjectSlug: slug, Name: ptr(name), Names: n, NamesRevision: 1}); err != nil {
			t.Fatal(err)
		}
	}
	write("r1", "p1", "one", "b", []string{"b", "bee"})
	write("r2", "p1", "one", "a", []string{"a"})
	write("r3", "p2", "two", "c", nil)

	if empty, err := x.List(ctx); err != nil || len(empty) != 3 {
		t.Fatalf("list: %v %v", empty, err)
	}
	all, _ := x.List(ctx)
	if all[0].ID != "r2" || all[1].ID != "r1" || all[2].ID != "r3" {
		t.Fatalf("order: %s %s %s", all[0].ID, all[1].ID, all[2].ID)
	}
	if !slices.Equal(all[1].Names, []string{"b", "bee"}) || !slices.Equal(all[0].Names, []string{"a"}) {
		t.Fatalf("names: %v %v", all[1].Names, all[0].Names)
	}
	for _, project := range []string{"p1", "one"} {
		got, err := x.ListProject(ctx, project)
		if err != nil || len(got) != 2 || got[0].ID != "r2" || got[1].ID != "r1" {
			t.Fatalf("%s: %+v %v", project, got, err)
		}
	}
	if got, err := x.ListProject(ctx, "nobody"); err != nil || len(got) != 0 {
		t.Fatalf("unknown project: %+v %v", got, err)
	}
	// An id wins over a slug: project "two" by id is not p2 by slug.
	write("r4", "two", "deux", "d", nil)
	if got, _ := x.ListProject(ctx, "two"); len(got) != 1 || got[0].ID != "r4" {
		t.Fatalf("id over slug: %+v", got)
	}
}

// List orders by project slug, then repository name, with missing slugs or
// names sorted last and storage id breaking ties — independent of project id order.
func TestListOrdersByProjectSlugThenNameNullsLast(t *testing.T) {
	ctx := context.Background()
	x, pool := rows(t)
	upsert := func(id, project, slug string, name *string) {
		t.Helper()
		if _, err := x.Upsert(ctx, id, repositories.Input{ProjectID: project, ProjectSlug: slug, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	// Project IDs are in reverse order of their slugs: p1 -> "zeta", p2 -> "alpha".
	upsert("r1", "p1", "zeta", ptr("beta"))
	upsert("r2", "p2", "alpha", ptr("zeta"))
	upsert("r3", "p2", "alpha", ptr("alpha"))
	upsert("r4", "p2", "alpha", nil) // nameless in "alpha"
	upsert("r5", "p2", "alpha", nil) // tie-break by id with r4
	// Rows whose project has no slug row in the project table sort last, by name then id.
	if _, err := pool.Exec(ctx, `insert into repository (id, project_id, name, created_at, updated_at) values
		('r6', 'p0', 'aaa', now(), now()),
		('r8', 'p0', null, now(), now()),
		('r7', 'p0', null, now(), now())`); err != nil {
		t.Fatal(err)
	}

	all, err := x.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(all))
	for i, r := range all {
		got[i] = r.ID
	}
	want := []string{"r3", "r2", "r4", "r5", "r1", "r6", "r7", "r8"}
	if !slices.Equal(got, want) {
		t.Fatalf("order: got %v, want %v", got, want)
	}
}

func TestEmptyListsAreEmpty(t *testing.T) {
	x, _ := rows(t)
	if got, err := x.List(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestResolveFindsTheRowOfAName(t *testing.T) {
	ctx := context.Background()
	x, pool := rows(t)
	index := &names.Index{DB: pool}
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("a"), Names: []string{"a", "alias"}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"qits", "alias"}, {"p1", "a"}} {
		if r, err := x.Resolve(ctx, index, c[0], c[1]); err != nil || r.ID != "r1" {
			t.Fatalf("%v: %+v %v", c, r, err)
		}
	}
	if _, err := x.Resolve(ctx, index, "qits", "nope"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("unknown name: %v", err)
	}
	// Names held by the index whose row is gone are no row either.
	if _, _, err := index.Apply(ctx, "ghost", "p1", "qits", []string{"g"}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Resolve(ctx, index, "qits", "g"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("a name without a row: %v", err)
	}
	pool.(interface{ Close() }).Close()
	if _, err := x.Resolve(ctx, index, "qits", "a"); !errors.Is(err, names.ErrUnavailable) {
		t.Fatalf("a closed index: %v", err)
	}
}

func TestSetShortSlug(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	for _, id := range []string{"r1", "r2"} {
		if _, err := x.Upsert(ctx, id, repositories.Input{ProjectID: "p1", ProjectSlug: "qits"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"", "abc", "abcdefg", "ABCD", "ab1d", "ab-d"} {
		if err := x.SetShortSlug(ctx, "r1", bad); !errors.Is(err, repositories.ErrMalformedSlug) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if err := x.SetShortSlug(ctx, "nope", "abcd"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("unknown row: %v", err)
	}
	if err := x.SetShortSlug(ctx, "r1", "qcis"); err != nil {
		t.Fatal(err)
	}
	if err := x.SetShortSlug(ctx, "r1", "qcis"); err != nil {
		t.Fatalf("setting the held slug again: %v", err)
	}
	if err := x.SetShortSlug(ctx, "r2", "qcis"); !errors.Is(err, repositories.ErrSlugTaken) {
		t.Fatalf("taken: %v", err)
	}
	if err := x.SetShortSlug(ctx, "r1", "qcisx"); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.Get(ctx, "r1"); r.ShortSlug == nil || *r.ShortSlug != "qcisx" {
		t.Fatalf("slug: %v", r.ShortSlug)
	}
	// The old slug is free again.
	if err := x.SetShortSlug(ctx, "r2", "qcis"); err != nil {
		t.Fatalf("freed slug: %v", err)
	}
	// An upsert keeps the slug.
	if _, err := x.Upsert(ctx, "r2", repositories.Input{ProjectID: "p1", ProjectSlug: "qits"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.Get(ctx, "r2"); r.ShortSlug == nil || *r.ShortSlug != "qcis" {
		t.Fatalf("slug after upsert: %v", r.ShortSlug)
	}
}

// Another writer takes the slug between the read and the write: the
// unique constraint answers, and the caller hears ErrSlugTaken.
func TestSetShortSlugLosesTheRace(t *testing.T) {
	ctx := context.Background()
	x, pool := rows(t)
	for _, id := range []string{"r1", "r2"} {
		if _, err := x.Upsert(ctx, id, repositories.Input{ProjectID: "p1", ProjectSlug: "qits"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.SetShortSlug(ctx, "r1", "qcis"); err != nil {
		t.Fatal(err)
	}
	x.DB = &blindHolder{DB: pool}
	if err := x.SetShortSlug(ctx, "r2", "qcis"); !errors.Is(err, repositories.ErrSlugTaken) {
		t.Fatalf("race: %v", err)
	}
}

// Another writer deletes the row between the read and the write: the
// caller hears ErrNotFound, not success.
func TestSetShortSlugOnARowDeletedMeanwhile(t *testing.T) {
	ctx := context.Background()
	x, pool := rows(t)
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits"}); err != nil {
		t.Fatal(err)
	}
	x.DB = &deletingHolder{DB: pool}
	if err := x.SetShortSlug(ctx, "r1", "qcis"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("deleted meanwhile: %v", err)
	}
}

// deletingHolder deletes every row when asked who holds a short slug.
type deletingHolder struct{ repositories.DB }

func (d *deletingHolder) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "name: ShortSlugHolder") {
		if _, err := d.DB.Exec(ctx, "delete from repository"); err != nil {
			return errRow{err}
		}
	}
	return d.DB.QueryRow(ctx, sql, args...)
}

// blindHolder answers that nobody holds any short slug.
type blindHolder struct{ repositories.DB }

func (b *blindHolder) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "name: ShortSlugHolder") {
		return errRow{pgx.ErrNoRows}
	}
	return b.DB.QueryRow(ctx, sql, args...)
}

// A value the table refuses fails the write and leaves no row.
func TestUpsertReportsARefusedRow(t *testing.T) {
	ctx := context.Background()
	x, _ := rows(t)
	long := strings.Repeat("x", 300)
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: &long}); err == nil {
		t.Fatal("a 300 character name was taken")
	}
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Names: []string{long}, NamesRevision: 1}); err == nil {
		t.Fatal("a 300 character name set was taken")
	}
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: long}); err == nil {
		t.Fatal("a 300 character project slug was taken")
	}
	if _, err := x.Get(ctx, "r1"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("a failed write left a row: %v", err)
	}
}

func TestValidArchetypeAndBackupOutcome(t *testing.T) {
	for _, a := range repositories.Archetypes {
		if !repositories.ValidArchetype(a) {
			t.Errorf("archetype %s", a)
		}
	}
	for _, o := range repositories.BackupOutcomes {
		if !repositories.ValidBackupOutcome(o) {
			t.Errorf("outcome %s", o)
		}
	}
	for _, bad := range []string{"", "service", "SUCCESS", "LIB"} {
		if repositories.ValidArchetype(bad) || repositories.ValidBackupOutcome(bad) {
			t.Errorf("%q is valid", bad)
		}
	}
}

// Every database step that fails makes the operation fail with that error,
// and a failed write leaves the rows as they were.
func TestEveryDatabaseFaultIsReported(t *testing.T) {
	ctx := context.Background()
	x, pool := rows(t)
	if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("a"), Names: []string{"a"}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	ops := map[string]func(*repositories.Rows) error{
		"get":          func(r *repositories.Rows) error { _, err := r.Get(ctx, "r1"); return err },
		"list":         func(r *repositories.Rows) error { _, err := r.List(ctx); return err },
		"list by slug": func(r *repositories.Rows) error { _, err := r.ListProject(ctx, "qits"); return err },
		"list by id":   func(r *repositories.Rows) error { _, err := r.ListProject(ctx, "p1"); return err },
		"upsert": func(r *repositories.Rows) error {
			_, err := r.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("b"), Names: []string{"b"}, NamesRevision: 9})
			return err
		},
		"upsert without names": func(r *repositories.Rows) error {
			_, err := r.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("b")})
			return err
		},
		"set slug": func(r *repositories.Rows) error { return r.SetShortSlug(ctx, "r1", "abcd") },
		"delete":   func(r *repositories.Rows) error { return r.Delete(ctx, "r1") },
	}
	for name, op := range ops {
		steps := 0
		for n := 1; n < 100; n++ {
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
			if r, err := x.Get(ctx, "r1"); err != nil || *r.Name != "a" || r.ShortSlug != nil {
				t.Fatalf("%s: fault at step %d changed the row: %+v %v", name, n, r, err)
			}
		}
		if steps == 0 {
			t.Fatalf("%s took no steps", name)
		}
		// Undo a successful write so the next op starts from the same row.
		if _, err := x.Upsert(ctx, "r1", repositories.Input{ProjectID: "p1", ProjectSlug: "qits", Name: ptr("a")}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "update repository set short_slug = null"); err != nil {
			t.Fatal(err)
		}
	}
}

var errFault = errors.New("injected database fault")

// faulty is the real database with one step made to fail: step n of
// Begin, each statement and Commit, counted from 1 (as in names_test).
type faulty struct {
	repositories.DB
	fail, step int
}

func (f *faulty) next() bool { f.step++; return f.step == f.fail }

func (f *faulty) Begin(ctx context.Context) (pgx.Tx, error) {
	if f.next() {
		return nil, errFault
	}
	tx, err := f.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &faultyTx{Tx: tx, f: f}, nil
}

func (f *faulty) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if f.next() {
		return pgconn.CommandTag{}, errFault
	}
	return f.DB.Exec(ctx, sql, args...)
}

func (f *faulty) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if f.next() {
		return nil, errFault
	}
	return f.DB.Query(ctx, sql, args...)
}

func (f *faulty) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.next() {
		return errRow{errFault}
	}
	return f.DB.QueryRow(ctx, sql, args...)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

type faultyTx struct {
	pgx.Tx
	f *faulty
}

func (t *faultyTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if t.f.next() {
		return pgconn.CommandTag{}, errFault
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func (t *faultyTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if t.f.next() {
		return nil, errFault
	}
	return t.Tx.Query(ctx, sql, args...)
}

func (t *faultyTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if t.f.next() {
		return errRow{errFault}
	}
	return t.Tx.QueryRow(ctx, sql, args...)
}

func (t *faultyTx) Commit(ctx context.Context) error {
	if t.f.next() {
		_ = t.Tx.Rollback(ctx)
		return errFault
	}
	return t.Tx.Commit(ctx)
}
