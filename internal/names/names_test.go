package names_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

var errFault = errors.New("injected database fault")

// faulty is the real database with one step made to fail: step n of
// Begin, each statement and Commit, counted from 1. Zero fails nothing.
type faulty struct {
	names.DB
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
		return errRow{}
	}
	return f.DB.QueryRow(ctx, sql, args...)
}

type errRow struct{}

func (errRow) Scan(...any) error { return errFault }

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
		return errRow{}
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

// everyFault runs op with each of its steps failing in turn, checking each
// failure with check, until a run passes no fault. It returns how many
// steps op takes.
func everyFault(t *testing.T, db names.DB, op func(*names.Index) error, check func(step int, err error)) int {
	t.Helper()
	for n := 1; n < 100; n++ {
		f := &faulty{DB: db, fail: n}
		err := op(&names.Index{DB: f})
		if f.step < n {
			if err != nil {
				t.Fatalf("no fault at step %d, still %v", n, err)
			}
			return n - 1
		}
		check(n, err)
	}
	t.Fatal("op never finished")
	return 0
}

func TestApplyStatesAndMovesNames(t *testing.T) {
	ctx := context.Background()
	x := &names.Index{DB: testkit.Database(t)}

	if s, err := x.Of(ctx, "r1"); err != nil || s.Revision != names.NoRevision || len(s.Names) != 0 || s.ProjectID != nil {
		t.Fatalf("unknown repository: %+v %v", s, err)
	}
	s, applied, err := x.Apply(ctx, "r1", "p1", "one", []string{"b", "a", "b"}, 1)
	if err != nil || !applied || !slices.Equal(s.Names, []string{"a", "b"}) || *s.ProjectSlug != "one" || s.Revision != 1 {
		t.Fatalf("apply: %+v %v %v", s, applied, err)
	}
	// Not newer: nothing changes, the held set comes back.
	s, applied, err = x.Apply(ctx, "r1", "p1", "one", []string{"c"}, 1)
	if err != nil || applied || !slices.Equal(s.Names, []string{"a", "b"}) || *s.ProjectID != "p1" || *s.ProjectSlug != "one" {
		t.Fatalf("stale apply: %+v %v %v", s, applied, err)
	}
	// A name another repository of the project holds moves; a slug another
	// project holds moves to this project.
	if _, _, err := x.Apply(ctx, "r2", "p2", "one", []string{"b"}, 1); err != nil {
		t.Fatal(err)
	}
	if id, ok, err := x.Resolve(ctx, "one", "b"); err != nil || !ok || id != "r2" {
		t.Fatalf("slug moved: %s %v %v", id, ok, err)
	}
	if _, _, err := x.Apply(ctx, "r3", "p1", "uno", []string{"a"}, 1); err != nil {
		t.Fatal(err)
	}
	if id, ok, err := x.Resolve(ctx, "p1", "a"); err != nil || !ok || id != "r3" {
		t.Fatalf("by id: %s %v %v", id, ok, err)
	}
	// Names are per project: r1 keeps b of p1 (r2's b is p2's) and lost a.
	if s, err := x.Of(ctx, "r1"); err != nil || !slices.Equal(s.Names, []string{"b"}) || s.Revision != 1 {
		t.Fatalf("r1 after the move: %+v %v", s, err)
	}
	// An empty set is stated as such; p1 lost its slug to p2, so its held
	// state has none.
	s, applied, err = x.Apply(ctx, "r3", "p1", "uno", nil, 2)
	if err != nil || !applied || s.Names == nil || len(s.Names) != 0 {
		t.Fatalf("empty set: %+v %v %v", s, applied, err)
	}
	if s, err := x.Of(ctx, "r3"); err != nil || s.Names == nil || len(s.Names) != 0 || s.Revision != 2 {
		t.Fatalf("empty set read back: %+v %v", s, err)
	}
	if _, _, err := x.Apply(ctx, "r4", "p4", "four", []string{"x"}, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.Apply(ctx, "r5", "p5", "four", []string{"y"}, 1); err != nil {
		t.Fatal(err)
	}
	if s, err := x.Of(ctx, "r4"); err != nil || s.ProjectSlug != nil || !slices.Equal(s.Names, []string{"x"}) {
		t.Fatalf("lost slug: %+v %v", s, err)
	}
	if _, ok, err := x.Resolve(ctx, "nobody", "x"); err != nil || ok {
		t.Fatalf("unknown name: %v %v", ok, err)
	}
	// Archived names carrying an underscore are valid and resolve cleanly.
	const archived = "archived_qits-foo-service"
	if !names.Valid(archived) {
		t.Fatalf("names.Valid(%q) = false", archived)
	}
	if _, applied, err := x.Apply(ctx, "r6", "p6", "six", []string{archived}, 1); err != nil || !applied {
		t.Fatalf("apply archived name: %v %v", applied, err)
	}
	if id, ok, err := x.Resolve(ctx, "six", archived); err != nil || !ok || id != "r6" {
		t.Fatalf("resolve archived name: %s %v %v", id, ok, err)
	}
}

func TestArchivedAndRestoredNames(t *testing.T) {
	got, err := names.ArchivedNameFor("qits-foo-service")
	if err != nil || got != "archived_qits-foo-service" {
		t.Fatalf("ArchivedNameFor: %q %v", got, err)
	}
	for _, bad := range []string{"", "   ", "archived_already", "has_underscore", "-leading-dash", "a/b", string(make([]byte, 65))} {
		if _, err := names.ArchivedNameFor(bad); err == nil {
			t.Errorf("ArchivedNameFor(%q) succeeded, want error", bad)
		}
	}
	restored, err := names.RestoredNameFrom("archived_qits-foo-service")
	if err != nil || restored != "qits-foo-service" {
		t.Fatalf("RestoredNameFrom: %q %v", restored, err)
	}
	for _, bad := range []string{"", "qits-foo-service", "archived_", "archived_-dash", "archived_has_under", "archived_a/b"} {
		if _, err := names.RestoredNameFrom(bad); err == nil {
			t.Errorf("RestoredNameFrom(%q) succeeded, want error", bad)
		}
	}
}

func TestPurgeForgetsARepository(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	x := &names.Index{DB: pool}
	if _, _, err := x.Apply(ctx, "r1", "p1", "one", []string{"a"}, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "insert into repository_protection (repository_id, protect_default_branch, updated_at) values ('r1', false, now())"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "insert into repository_loc (repository_id, commit_sha, payload, computed_at) values ('r1', 'c', '{}', now())"); err != nil {
		t.Fatal(err)
	}
	if err := x.Purge(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if s, err := x.Of(ctx, "r1"); err != nil || s.Revision != names.NoRevision {
		t.Fatalf("%+v %v", s, err)
	}
	var left int
	pool.QueryRow(ctx, "select (select count(*) from repository_protection) + (select count(*) from repository_loc)").Scan(&left)
	if left != 0 {
		t.Fatalf("%d rows left", left)
	}
}

// A failing step anywhere in Apply fails it and leaves the held set as it
// was.
func TestApplyRollsBackOnEveryFault(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	x := &names.Index{DB: pool}
	if _, _, err := x.Apply(ctx, "r1", "p1", "one", []string{"a"}, 1); err != nil {
		t.Fatal(err)
	}
	steps := everyFault(t, pool, func(f *names.Index) error {
		_, _, err := f.Apply(ctx, "r1", "p1", "one", []string{"b"}, 2)
		return err
	}, func(step int, err error) {
		if !errors.Is(err, errFault) {
			t.Fatalf("step %d: %v", step, err)
		}
		if s, _ := x.Of(ctx, "r1"); s.Revision != 1 || !slices.Equal(s.Names, []string{"a"}) {
			t.Fatalf("step %d changed the set: %+v", step, s)
		}
	})
	if s, _ := x.Of(ctx, "r1"); s.Revision != 2 {
		t.Fatalf("the clean run did not apply (%d steps): %+v", steps, s)
	}
	// A stale statement reads the held set; each of its reads can fail too.
	everyFault(t, pool, func(f *names.Index) error {
		_, _, err := f.Apply(ctx, "r1", "p1", "one", []string{"c"}, 1)
		return err
	}, func(step int, err error) {
		if !errors.Is(err, errFault) {
			t.Fatalf("stale step %d: %v", step, err)
		}
	})
}

func TestPurgeRollsBackOnEveryFault(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	x := &names.Index{DB: pool}
	if _, _, err := x.Apply(ctx, "r1", "p1", "one", []string{"a"}, 1); err != nil {
		t.Fatal(err)
	}
	everyFault(t, pool, func(f *names.Index) error { return f.Purge(ctx, "r1") }, func(step int, err error) {
		if !errors.Is(err, errFault) {
			t.Fatalf("step %d: %v", step, err)
		}
		if s, _ := x.Of(ctx, "r1"); s.Revision != 1 {
			t.Fatalf("step %d purged: %+v", step, s)
		}
	})
}

// A lookup the database cannot answer is ErrUnavailable, never a miss.
// SlugOf names a project by the slug held for it (qits-3499); a slug or an
// unknown id has none.
func TestSlugOfIsTheHeldSlug(t *testing.T) {
	ctx := context.Background()
	x := &names.Index{DB: testkit.Database(t)}
	if _, _, err := x.Apply(ctx, "r1", "p1", "one", []string{"a"}, 1); err != nil {
		t.Fatal(err)
	}
	if slug, ok, err := x.SlugOf(ctx, "p1"); err != nil || !ok || slug != "one" {
		t.Fatalf("by id: %q %v %v", slug, ok, err)
	}
	for _, project := range []string{"one", "p2"} {
		if slug, ok, err := x.SlugOf(ctx, project); err != nil || ok || slug != "" {
			t.Fatalf("%s: %q %v %v", project, slug, ok, err)
		}
	}
}

func TestReadsReportAFailingDatabase(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	x := &names.Index{DB: pool}
	if _, _, err := x.Apply(ctx, "r1", "p1", "one", []string{"a"}, 1); err != nil {
		t.Fatal(err)
	}
	everyFault(t, pool, func(f *names.Index) error {
		_, _, err := f.Resolve(ctx, "one", "a") // misses by id, finds by slug
		return err
	}, func(step int, err error) {
		if !errors.Is(err, names.ErrUnavailable) || !errors.Is(err, errFault) {
			t.Fatalf("resolve step %d: %v", step, err)
		}
	})
	everyFault(t, pool, func(f *names.Index) error {
		_, _, err := f.SlugOf(ctx, "p1")
		return err
	}, func(step int, err error) {
		if !errors.Is(err, names.ErrUnavailable) || !errors.Is(err, errFault) {
			t.Fatalf("slug step %d: %v", step, err)
		}
	})
	everyFault(t, pool, func(f *names.Index) error {
		_, err := f.Of(ctx, "r1")
		return err
	}, func(step int, err error) {
		if !errors.Is(err, errFault) {
			t.Fatalf("of step %d: %v", step, err)
		}
	})
}
