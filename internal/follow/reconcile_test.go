package follow_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"qits.wohlben.eu/qits-githost-goservice/internal/follow"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

var errDown = errors.New("injected: the database is down")

// breakable is the rows' database with the statements whose sql contains
// broken made to fail, in or out of a transaction. "begin" fails Begin.
type breakable struct {
	repositories.DB
	broken atomic.Value
	// skip is how many matching statements still go through before they fail.
	skip atomic.Int32
	err  error // what a broken statement answers; errDown when nil
}

func (b *breakable) fails(sql string) error {
	s, _ := b.broken.Load().(string)
	if s == "" || !strings.Contains(sql, s) || b.skip.Add(-1) >= 0 {
		return nil
	}
	if b.err != nil {
		return b.err
	}
	return errDown
}

func (b *breakable) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := b.fails(sql); err != nil {
		return pgconn.CommandTag{}, err
	}
	return b.DB.Exec(ctx, sql, args...)
}

func (b *breakable) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := b.fails(sql); err != nil {
		return nil, err
	}
	return b.DB.Query(ctx, sql, args...)
}

func (b *breakable) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := b.fails(sql); err != nil {
		return errRow{err}
	}
	return b.DB.QueryRow(ctx, sql, args...)
}

func (b *breakable) Begin(ctx context.Context) (pgx.Tx, error) {
	if err := b.fails("begin"); err != nil {
		return nil, err
	}
	tx, err := b.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &breakableTx{Tx: tx, b: b}, nil
}

type breakableTx struct {
	pgx.Tx
	b *breakable
}

func (t *breakableTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := t.b.fails(sql); err != nil {
		return pgconn.CommandTag{}, err
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func (t *breakableTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := t.b.fails(sql); err != nil {
		return nil, err
	}
	return t.Tx.Query(ctx, sql, args...)
}

func (t *breakableTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := t.b.fails(sql); err != nil {
		return errRow{err}
	}
	return t.Tx.QueryRow(ctx, sql, args...)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// breakableKit is a kit whose follower writes through a breakable database.
func breakableKit(t *testing.T) (*kit, *breakable) {
	k := start(t)
	db := &breakable{DB: k.env.Deps.DB}
	k.rows = &repositories.Rows{DB: db}
	return k, db
}

// A database fault at any stage of a reconcile fails it with an error that
// says which stage, and the status records it. Once the database answers,
// the next reconcile goes through.
func TestADatabaseFaultFailsTheReconcile(t *testing.T) {
	for _, c := range []struct {
		broken string
		skip   int32
		says   string
	}{
		{"begin", 0, "take the follow lock"},
		{"pg_advisory_xact_lock", 0, "take the follow lock"},
		{"name: ListRepositories", 0, "the database is down"},
		{"name: ListRepositories", 1, "the database is down"}, // the read before the short slugs
		{"name: UpsertRepository", 0, "write repository " + repo1},
		{"name: DeleteRepository", 0, "delete repository " + repo2},
		{"name: SetShortSlug", 0, "set the short slug of " + repo3},
	} {
		t.Run(c.broken, func(t *testing.T) {
			k, db := breakableKit(t)
			src := estate()
			f := k.follower(src)
			k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
			// repo1 is renamed, repo2 leaves qits-projects, repo3 arrives
			// without a slug.
			src.set(func(f *fake) {
				f.repos[projectA][0].Repository.Name = ptr("qits-ci-goservice")
				f.repos[projectA] = []follow.Entry{f.repos[projectA][0], entry(repo3, projectA, "qits-ci-daemon", "DAEMON", "qits-ci")}
			})
			db.skip.Store(c.skip)
			db.broken.Store(c.broken)
			_, err := f.Reconcile(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.says) || !errors.Is(err, errDown) {
				t.Fatalf("%v", err)
			}
			if st := f.Status(); !strings.Contains(st.LastError, c.says) {
				t.Fatalf("status: %+v", st)
			}
			db.broken.Store("")
			if _, err := f.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if r := k.get(t, repo3); r.ShortSlug == nil || str(k.get(t, repo1).Name) != "qits-ci-goservice" {
				t.Fatalf("after the fault: %+v", r)
			}
		})
	}
}

// A slug another writer takes between the follow's read and its write is
// skipped; the next reconcile gives the row one.
func TestASlugTakenMeanwhileIsGivenNextTime(t *testing.T) {
	k, db := breakableKit(t)
	db.err = &pgconn.PgError{Code: "23505"}
	db.broken.Store("name: SetShortSlug")
	f := k.follower(estate())
	k.reconcile(t, f, follow.Counts{Created: 2})
	if r := k.get(t, repo1); r.ShortSlug != nil {
		t.Fatalf("%+v", r)
	}
	db.broken.Store("")
	k.reconcile(t, f, follow.Counts{Unchanged: 2, ShortSlugs: 2})
}

// What qits-projects lists that this host cannot store or does not know is
// dropped, never written as it came.
func TestTheFollowDropsWhatItCannotStore(t *testing.T) {
	k := start(t)
	src := estate()
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	src.repos[projectA] = append(src.repos[projectA],
		entry("not a storage id", projectA, "bad-id-service", "SERVICE", "bad"),
		follow.Entry{Repository: follow.Repository{ID: repo3, ProjectID: projectA, Archetype: ptr("WIDGET"),
			LastBackup: &follow.LastBackup{Outcome: "MAYBE", At: &at}}})
	src.repos[projectA][0].Repository.LastBackup = &follow.LastBackup{Outcome: "SUCCEEDED"}
	f := k.follower(src)
	// repo3 has no name: it gets no short slug.
	k.reconcile(t, f, follow.Counts{Created: 3, ShortSlugs: 2})
	if r := k.get(t, repo3); r.Archetype != nil || r.LastBackup != nil || r.ShortSlug != nil || r.Name != nil {
		t.Fatalf("repo3: %+v", r)
	}
	if b := k.get(t, repo1).LastBackup; b == nil || b.Outcome != "SUCCEEDED" || b.At != nil {
		t.Fatalf("a backup with no time: %+v", b)
	}
	list, _ := k.rows.List(context.Background())
	if len(list) != 3 {
		t.Fatalf("%d rows", len(list))
	}
	// A backup with no time compares equal to the stored one.
	k.reconcile(t, f, follow.Counts{Unchanged: 3})
}

// A repository listed twice is a qits-projects answer the follow cannot
// trust: no row changes.
func TestARepositoryListedTwiceChangesNothing(t *testing.T) {
	k := start(t)
	src := estate()
	src.projects = append(src.projects, follow.Project{ID: projectB, Slug: "other"})
	src.repos[projectB] = []follow.Entry{entry(repo1, projectB, "other-ci-service", "SERVICE", "ci")}
	if _, err := k.follower(src).Reconcile(context.Background()); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("%v", err)
	}
	if list, _ := k.rows.List(context.Background()); len(list) != 0 {
		t.Fatalf("%d rows", len(list))
	}
}

// Projects go by slug whatever order qits-projects lists them in: when two
// propose the same short slug, the first slug wins.
func TestProjectsGiveSlugsInSlugOrder(t *testing.T) {
	k := start(t)
	const pa, pb = "0190a5b0-0000-7000-8000-0000000000a1", "0190a5b0-0000-7000-8000-0000000000b1"
	src := &fake{
		projects: []follow.Project{{ID: pb, Slug: "qb"}, {ID: pa, Slug: "qa"}},
		repos: map[string][]follow.Entry{
			pb: {entry(repo2, pb, "qb-ci-service", "SERVICE", "ci")},
			pa: {entry(repo1, pa, "qa-ci-service", "SERVICE", "ci")},
		},
	}
	k.reconcile(t, k.follower(src), follow.Counts{Created: 2, ShortSlugs: 2})
	a, b := str(k.get(t, repo1).ShortSlug), str(k.get(t, repo2).ShortSlug)
	if a != "qcis" || b == "qcis" || b == "<nil>" {
		t.Fatalf("qa %s, qb %s", a, b)
	}
}

// When qits-projects lists nothing, rows it no longer has keep their state:
// a held row without a slug is not given one either.
func TestAnEmptyListGivesNoSlugs(t *testing.T) {
	k := start(t)
	ctx := context.Background()
	if _, err := k.rows.Upsert(ctx, repo1, repositories.Input{ProjectID: projectA, ProjectSlug: "qits", Name: ptr("qits-ci-service")}); err != nil {
		t.Fatal(err)
	}
	k.reconcile(t, k.follower(&fake{}), follow.Counts{})
	if r := k.get(t, repo1); r.ShortSlug != nil {
		t.Fatalf("%+v", r)
	}
}

// Trigger and Nudge on a follow that is off do nothing, and its status is
// empty.
func TestAFollowThatIsOff(t *testing.T) {
	var f *follow.Follower
	f.Trigger()
	f.Nudge()
	if st := f.Status(); st != (follow.Status{}) {
		t.Fatalf("%+v", st)
	}
}

// counting is a qits-projects that counts its reads and can hang until the
// caller gives up.
type counting struct {
	*fake
	reads atomic.Int32
	hang  atomic.Bool
}

func (c *counting) Projects(ctx context.Context) ([]follow.Project, error) {
	c.reads.Add(1)
	if c.hang.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.fake.Projects(ctx)
}

// A Nudge with no delays set reconciles after a second; Triggers while one
// is owed collapse into it.
func TestANudgeReconcilesShortly(t *testing.T) {
	k := start(t)
	src := &counting{fake: estate()}
	f := k.follower(src)
	run(t, f)
	eventually(t, "the first run", func() bool { return src.reads.Load() == 1 && !f.Status().LastSuccess.IsZero() })
	f.Nudge()
	time.Sleep(500 * time.Millisecond)
	if n := src.reads.Load(); n != 1 {
		t.Fatalf("a nudge ran at once: %d reads", n)
	}
	eventually(t, "the nudged run", func() bool { return src.reads.Load() >= 2 })
}

// A qits-projects that does not answer is cut off at the timeout; the loop
// logs the failure and goes on.
func TestAHungReconcileIsCutOff(t *testing.T) {
	k := start(t)
	src := &counting{fake: estate()}
	src.hang.Store(true)
	var logs syncBuffer
	f := k.follower(src)
	f.Log = slog.New(slog.NewTextHandler(&logs, nil))
	f.Timeout = 50 * time.Millisecond
	run(t, f)
	eventually(t, "the failed run", func() bool { return strings.Contains(f.Status().LastError, "deadline exceeded") })
	eventually(t, "the log", func() bool { return strings.Contains(logs.String(), "the reconcile failed") })
	src.hang.Store(false)
	f.Trigger()
	eventually(t, "the next run", func() bool { return !f.Status().LastSuccess.IsZero() })
	eventually(t, "the log", func() bool { return strings.Contains(logs.String(), "reconciled") })
}

// Stopping the loop during a reconcile ends it at once and logs no
// failure: the cut is the stop, not qits-projects.
func TestAStopDuringAReconcileIsNoFailure(t *testing.T) {
	k := start(t)
	src := &counting{fake: estate()}
	src.hang.Store(true)
	var logs syncBuffer
	f := k.follower(src)
	f.Log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.Run(ctx); close(done) }()
	eventually(t, "the hung read", func() bool { return src.reads.Load() == 1 })
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop did not stop")
	}
	if strings.Contains(logs.String(), "the reconcile failed") {
		t.Fatalf("a stop was logged as a failure: %s", logs.String())
	}
}

// A follower with no logger logs to the default one; the default timeout
// lets a quick reconcile through.
func TestTheDefaults(t *testing.T) {
	k := start(t)
	var logs syncBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	f := &follow.Follower{Source: estate(), Rows: k.rows, Interval: time.Hour}
	run(t, f)
	eventually(t, "the log", func() bool { return strings.Contains(logs.String(), "repository follow: reconciled") })
}

// The gauge is absent until a reconcile went through, then is its time.
func TestTheLastSuccessGauge(t *testing.T) {
	k := start(t)
	reader := sdkmetric.NewManualReader()
	old := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(old) })
	f := k.follower(estate())
	if err := follow.Metrics(f); err != nil {
		t.Fatal(err)
	}
	gauge := func() []metricdata.DataPoint[int64] {
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name == "qits.githost.follow.last_success" {
					return m.Data.(metricdata.Gauge[int64]).DataPoints
				}
			}
		}
		return nil
	}
	if p := gauge(); len(p) != 0 {
		t.Fatalf("before a reconcile: %+v", p)
	}
	k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
	if p := gauge(); len(p) != 1 || p[0].Value != f.Status().LastSuccess.Unix() {
		t.Fatalf("after a reconcile: %+v", p)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
