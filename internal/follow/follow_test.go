package follow_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/follow"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	projectA = "0190a5b0-0000-7000-8000-0000000000aa"
	projectB = "0190a5b0-0000-7000-8000-0000000000bb"
	repo1    = "0190a5b0-0000-7000-8000-000000000001"
	repo2    = "0190a5b0-0000-7000-8000-000000000002"
	repo3    = "0190a5b0-0000-7000-8000-000000000003"
)

// fake is qits-projects in memory.
type fake struct {
	mu       sync.Mutex
	projects []follow.Project
	repos    map[string][]follow.Entry // by project id
	down     error
}

func (f *fake) Projects(context.Context) ([]follow.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down != nil {
		return nil, f.down
	}
	return append([]follow.Project{}, f.projects...), nil
}

func (f *fake) Repositories(_ context.Context, id string) ([]follow.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down != nil {
		return nil, f.down
	}
	return append([]follow.Entry{}, f.repos[id]...), nil
}

func (f *fake) set(fn func(f *fake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func ptr(s string) *string { return &s }

func entry(id, project, name, archetype, component string) follow.Entry {
	return follow.Entry{Declared: true, Repository: follow.Repository{
		ID: id, Name: ptr(name), MainBranch: ptr("main"), Archetype: ptr(archetype), Component: ptr(component), ProjectID: project,
	}}
}

// estate is project qits (slug qits) with qits-ci-service and
// qits-ci-frontend.
func estate() *fake {
	return &fake{
		projects: []follow.Project{{ID: projectA, Slug: "qits"}},
		repos: map[string][]follow.Entry{projectA: {
			entry(repo1, projectA, "qits-ci-service", "SERVICE", "qits-ci"),
			entry(repo2, projectA, "qits-ci-frontend", "FRONTEND", "qits-ci"),
		}},
	}
}

type kit struct {
	env  *testkit.Env
	rows *repositories.Rows
}

func start(t *testing.T) *kit {
	env := testkit.Start(t, testkit.Options{Routes: []server.Routes{}})
	return &kit{env: env, rows: &repositories.Rows{DB: env.Deps.DB, PublicURL: testkit.PublicURL}}
}

func (k *kit) follower(src follow.Source) *follow.Follower {
	return &follow.Follower{Source: src, Rows: k.rows, Interval: time.Hour, Log: k.env.Deps.Log}
}

func (k *kit) reconcile(t *testing.T, f *follow.Follower, want follow.Counts) {
	t.Helper()
	got, err := f.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("counts %+v, want %+v", got, want)
	}
}

func (k *kit) get(t *testing.T, id string) repositories.Repository {
	t.Helper()
	r, err := k.rows.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return r
}

func str(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// A repository created, renamed or deleted in qits-projects is the same
// here after a reconcile; a row nothing changed is left alone.
func TestCreateRenameDelete(t *testing.T) {
	k := start(t)
	src := estate()
	f := k.follower(src)
	k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
	r := k.get(t, repo1)
	if str(r.Name) != "qits-ci-service" || str(r.ProjectSlug) != "qits" || str(r.Archetype) != "SERVICE" ||
		str(r.Component) != "qits-ci" || str(r.MainBranch) != "main" || str(r.ShortSlug) != "qcis" ||
		str(r.CloneURL) != testkit.PublicURL+"/git/qits/qits-ci-service" {
		t.Fatalf("%+v", r)
	}
	if s := str(k.get(t, repo2).ShortSlug); s != "qcif" {
		t.Fatalf("frontend slug %s", s)
	}
	k.reconcile(t, f, follow.Counts{Unchanged: 2})

	at := time.Date(2026, 12, 7, 10, 0, 0, 123456789, time.UTC)
	src.set(func(f *fake) {
		e := &f.repos[projectA][0]
		e.Repository.Name = ptr("qits-ci-goservice")
		e.Repository.LastBackup = &follow.LastBackup{Outcome: "FAILED", At: &at, Detail: ptr("the forge refused the push")}
		f.repos[projectA] = append(f.repos[projectA], entry(repo3, projectA, "qits-ci-daemon", "DAEMON", "qits-ci"))
	})
	k.reconcile(t, f, follow.Counts{Created: 1, Changed: 1, Unchanged: 1, ShortSlugs: 1})
	r = k.get(t, repo1)
	if str(r.Name) != "qits-ci-goservice" || str(r.ShortSlug) != "qcis" || r.LastBackup == nil ||
		r.LastBackup.Outcome != "FAILED" || str(r.LastBackup.At) != "2026-12-07T10:00:00.123456Z" {
		t.Fatalf("renamed: %+v %+v", r, r.LastBackup)
	}
	// The stored backup time equals qits-projects' to the microsecond: no
	// change is seen again.
	k.reconcile(t, f, follow.Counts{Unchanged: 3})

	src.set(func(f *fake) { f.repos[projectA] = f.repos[projectA][1:] })
	k.reconcile(t, f, follow.Counts{Deleted: 1, Unchanged: 2})
	if _, err := k.rows.Get(context.Background(), repo1); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("the deleted row: %v", err)
	}
}

// A project's new slug reaches every row of the project, and the short
// slugs stay.
func TestAProjectSlugChange(t *testing.T) {
	k := start(t)
	src := estate()
	f := k.follower(src)
	k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
	src.set(func(f *fake) { f.projects[0].Slug = "quits" })
	k.reconcile(t, f, follow.Counts{Changed: 2})
	r := k.get(t, repo1)
	if str(r.ProjectSlug) != "quits" || str(r.CloneURL) != testkit.PublicURL+"/git/quits/qits-ci-service" || str(r.ShortSlug) != "qcis" {
		t.Fatalf("%+v", r)
	}
	list, err := k.rows.ListProject(context.Background(), "quits")
	if err != nil || len(list) != 2 {
		t.Fatalf("by the new slug: %d %v", len(list), err)
	}
}

// A project qits-projects deleted takes its rows with it.
func TestADeletedProject(t *testing.T) {
	k := start(t)
	src := estate()
	src.projects = append(src.projects, follow.Project{ID: projectB, Slug: "other"})
	src.repos[projectB] = []follow.Entry{entry(repo3, projectB, "other-billing-service", "SERVICE", "billing")}
	f := k.follower(src)
	k.reconcile(t, f, follow.Counts{Created: 3, ShortSlugs: 3})
	if s := str(k.get(t, repo3).ShortSlug); s != "obils" {
		t.Fatalf("other's slug %s", s)
	}
	src.set(func(f *fake) { f.projects = f.projects[:1] })
	k.reconcile(t, f, follow.Counts{Deleted: 1, Unchanged: 2})
}

// When qits-projects cannot be read, every row stays as it is, and the
// status says so.
func TestAnUnreachableProviderLeavesTheRows(t *testing.T) {
	k := start(t)
	src := estate()
	f := k.follower(src)
	k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
	ok := f.Status().LastSuccess
	src.set(func(f *fake) { f.down = errors.New("connection refused") })
	if _, err := f.Reconcile(context.Background()); err == nil {
		t.Fatal("a reconcile without qits-projects went through")
	}
	st := f.Status()
	if !st.LastSuccess.Equal(ok) || !strings.Contains(st.LastError, "connection refused") || st.LastAttempt.Before(ok) {
		t.Fatalf("%+v", st)
	}
	list, err := k.rows.List(context.Background())
	if err != nil || len(list) != 2 {
		t.Fatalf("%d rows, %v", len(list), err)
	}

	// The real client, against a qits-projects that answers 503.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	f = k.follower(&follow.ProjectsClient{URL: srv.URL})
	if _, err := f.Reconcile(context.Background()); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("%v", err)
	}
	if list, _ := k.rows.List(context.Background()); len(list) != 2 {
		t.Fatalf("%d rows", len(list))
	}
}

// A qits-projects that lists no repository at all deletes nothing: it is a
// wrong address or an empty database, never the platform.
func TestAnEmptyListDeletesNothing(t *testing.T) {
	k := start(t)
	src := estate()
	f := k.follower(src)
	k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
	src.set(func(f *fake) { f.repos = map[string][]follow.Entry{} })
	k.reconcile(t, f, follow.Counts{})
	if list, _ := k.rows.List(context.Background()); len(list) != 2 {
		t.Fatalf("%d rows", len(list))
	}
}

// What this host owns stays: a short slug set by the admin API and the
// configuration warning. Archived comes from qits-projects.
func TestTheFollowKeepsWhatTheHostOwns(t *testing.T) {
	k := start(t)
	src := estate()
	f := k.follower(src)
	k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
	ctx := context.Background()
	if err := k.rows.SetShortSlug(ctx, repo1, "qcisx"); err != nil {
		t.Fatal(err)
	}
	r := k.get(t, repo2)
	in := repositories.Input{ProjectID: projectA, ProjectSlug: "qits", Name: r.Name, MainBranch: r.MainBranch,
		Archetype: r.Archetype, Component: r.Component, Archived: true, ConfigWarning: ptr("bad yaml")}
	if _, err := k.rows.Upsert(ctx, repo2, in); err != nil {
		t.Fatal(err)
	}
	src.set(func(f *fake) {
		f.repos[projectA][1].Repository.MainBranch = ptr("trunk")
		f.repos[projectA][1].Repository.Archived = true
	})
	k.reconcile(t, f, follow.Counts{Changed: 1, Unchanged: 1})
	if s := str(k.get(t, repo1).ShortSlug); s != "qcisx" {
		t.Fatalf("the admin's slug: %s", s)
	}
	r = k.get(t, repo2)
	if !r.Archived || str(r.ConfigWarning) != "bad yaml" || str(r.MainBranch) != "trunk" || str(r.ShortSlug) != "qcif" {
		t.Fatalf("%+v", r)
	}
	// Toggling archived in qits-projects updates the row and keeps the warning.
	src.set(func(f *fake) { f.repos[projectA][1].Repository.Archived = false })
	k.reconcile(t, f, follow.Counts{Changed: 1, Unchanged: 1})
	r = k.get(t, repo2)
	if r.Archived || str(r.ConfigWarning) != "bad yaml" {
		t.Fatalf("unarchived: %+v", r)
	}
	k.reconcile(t, f, follow.Counts{Unchanged: 2})
}

// Archived is synced from qits-projects, and omitting it in JSON (an older
// qits-projects during rolling deploy) defaults to false.
func TestProjectsClientReadsArchived(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/projects/api/projects":
			fmt.Fprintf(w, `{"entries":[{"project":{"id":%q,"slug":"qits"}}]}`, projectA)
		case "/projects/api/projects/" + projectA + "/repositories":
			fmt.Fprintf(w, `{"entries":[`+
				`{"declared":true,"repository":{"id":%q,"name":"archived_qits-ci-service","mainBranch":"main","archetype":"SERVICE","component":"qits-ci","projectId":%q,"archived":true}},`+
				`{"declared":true,"repository":{"id":%q,"name":"qits-ci-frontend","mainBranch":"main","archetype":"FRONTEND","component":"qits-ci","projectId":%q}}`+
				`]}`, repo1, projectA, repo2, projectA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	k := start(t)
	f := k.follower(&follow.ProjectsClient{URL: srv.URL})
	k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
	if r := k.get(t, repo1); !r.Archived || str(r.Name) != "archived_qits-ci-service" {
		t.Fatalf("archived row: %+v", r)
	}
	if r := k.get(t, repo2); r.Archived {
		t.Fatalf("omitted archived defaulted to true: %+v", r)
	}
}

// A row's slug is given once: a rename, a new repository whose proposal
// would be the held slug, and further reconciles change none.
func TestShortSlugsAreStable(t *testing.T) {
	k := start(t)
	src := estate()
	f := k.follower(src)
	k.reconcile(t, f, follow.Counts{Created: 2, ShortSlugs: 2})
	src.set(func(f *fake) {
		f.repos[projectA][0].Repository.Name = ptr("qits-ci-runner-service")
		f.repos[projectA] = append(f.repos[projectA], entry(repo3, projectA, "qits-ci-service", "SERVICE", "qits-ci"))
	})
	k.reconcile(t, f, follow.Counts{Created: 1, Changed: 1, Unchanged: 1, ShortSlugs: 1})
	if s := str(k.get(t, repo1).ShortSlug); s != "qcis" {
		t.Fatalf("the renamed row's slug moved: %s", s)
	}
	if s := str(k.get(t, repo3).ShortSlug); s == "qcis" || s == "<nil>" {
		t.Fatalf("the new row: %s", s)
	}
	k.reconcile(t, f, follow.Counts{Unchanged: 3})
}

// The first run over the real repository list gives the slugs realSlugs
// pins: declared rows first, then the rest.
func TestTheRealListsSlugs(t *testing.T) {
	k := start(t)
	src := &fake{projects: []follow.Project{{ID: projectA, Slug: "qits"}}, repos: map[string][]follow.Entry{}}
	for i, r := range realList {
		e := entry(fmt.Sprintf("0190a5b0-0000-7000-8000-%012d", i+1), projectA, r.name, "SERVICE", "c")
		e.Declared = r.declared
		src.repos[projectA] = append(src.repos[projectA], e)
	}
	k.reconcile(t, k.follower(src), follow.Counts{Created: len(realList), ShortSlugs: len(realList)})
	list, err := k.rows.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if want := realSlugs[str(r.Name)]; str(r.ShortSlug) != want {
			t.Errorf("%s: %s, want %s", str(r.Name), str(r.ShortSlug), want)
		}
	}
}

// Two processes reconciling at once (a start-first deploy) end in the same
// rows, with no error and no slug given twice.
func TestTwoConcurrentReconciles(t *testing.T) {
	k := start(t)
	src := &fake{projects: []follow.Project{{ID: projectA, Slug: "qits"}}, repos: map[string][]follow.Entry{}}
	for i, r := range realList {
		src.repos[projectA] = append(src.repos[projectA],
			entry(fmt.Sprintf("0190a5b0-0000-7000-8000-%012d", i+1), projectA, r.name, "SERVICE", "c"))
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	counts := make([]follow.Counts, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			counts[i], errs[i] = k.follower(src).Reconcile(context.Background())
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("%v %v", errs[0], errs[1])
	}
	if counts[0].Created+counts[1].Created != len(realList) || counts[0].ShortSlugs+counts[1].ShortSlugs != len(realList) {
		t.Fatalf("%+v %+v", counts[0], counts[1])
	}
	list, _ := k.rows.List(context.Background())
	seen := map[string]bool{}
	for _, r := range list {
		if r.ShortSlug == nil || seen[*r.ShortSlug] {
			t.Fatalf("%s: %s", str(r.Name), str(r.ShortSlug))
		}
		seen[*r.ShortSlug] = true
	}
}

// run starts the follower's loop for the test.
func run(t *testing.T, f *follow.Follower) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 10s: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// An event qits-projects publishes about a repository or a project makes a
// reconcile at once.
func TestTheListenerReconciles(t *testing.T) {
	k := start(t)
	src := estate()
	f := k.follower(src)
	l := f.Listener()
	wantNames := "RepositoryRenamed,RepositoryArchived,RepositoryUnarchived,RepositoryDeleted,ProjectCreated,ProjectChanged,ProjectDeleted"
	if l.ConsumerID != follow.ListenerID || strings.Join(l.Names, ",") != wantNames {
		t.Fatalf("%+v", l)
	}
	run(t, f)
	eventually(t, "the first copy", func() bool { _, err := k.rows.Get(context.Background(), repo1); return err == nil })

	src.set(func(f *fake) { f.repos[projectA][0].Repository.Name = ptr("qits-ci-goservice") })
	frame := eventstream.Frame{ID: "e1", Name: follow.RepositoryRenamed, Payload: `{"repositoryId":"` + repo1 + `"}`}
	if err := l.Handle(context.Background(), nil, frame); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the rename", func() bool { return str(k.get(t, repo1).Name) == "qits-ci-goservice" })

	src.set(func(f *fake) {
		f.repos[projectA][0].Repository.Name = ptr("archived_qits-ci-goservice")
		f.repos[projectA][0].Repository.Archived = true
	})
	frame = eventstream.Frame{ID: "e2", Name: follow.RepositoryArchived, Payload: `{"repositoryId":"` + repo1 + `"}`}
	if err := l.Handle(context.Background(), nil, frame); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the archive", func() bool {
		r := k.get(t, repo1)
		return r.Archived && str(r.Name) == "archived_qits-ci-goservice"
	})

	src.set(func(f *fake) {
		f.repos[projectA][0].Repository.Name = ptr("qits-ci-goservice")
		f.repos[projectA][0].Repository.Archived = false
	})
	frame = eventstream.Frame{ID: "e3", Name: follow.RepositoryUnarchived, Payload: `{"repositoryId":"` + repo1 + `"}`}
	if err := l.Handle(context.Background(), nil, frame); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the unarchive", func() bool {
		r := k.get(t, repo1)
		return !r.Archived && str(r.Name) == "qits-ci-goservice"
	})

	src.set(func(f *fake) { f.repos[projectA] = f.repos[projectA][1:] })
	frame = eventstream.Frame{ID: "e4", Name: follow.RepositoryDeleted, Payload: `{"repositoryId":"` + repo1 + `"}`}
	if err := l.Handle(context.Background(), nil, frame); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the delete", func() bool {
		_, err := k.rows.Get(context.Background(), repo1)
		return errors.Is(err, repositories.ErrNotFound)
	})
}

// qits-projects' writes on the storage scheme nudge the follow: a create,
// an applied name set and a delete each bring a reconcile within seconds.
func TestStorageWritesNudgeTheFollow(t *testing.T) {
	k := start(t)
	src := estate()
	f := k.follower(src)
	f.NudgeDelays = []time.Duration{10 * time.Millisecond}
	k.env.Deps.Follow = f
	run(t, f)
	eventually(t, "the first copy", func() bool { _, err := k.rows.Get(context.Background(), repo2); return err == nil })
	storage := k.env.Idp.Mint(t, []string{"qits:system"}, nil)
	call := func(method, path, body string, want int) {
		t.Helper()
		if res, raw := k.env.Request(t, method, path, storage, body); res.StatusCode != want {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, raw)
		}
	}

	src.set(func(f *fake) {
		f.repos[projectA] = append(f.repos[projectA], entry(repo3, projectA, "qits-ci-daemon", "DAEMON", "qits-ci"))
	})
	call(http.MethodPut, "/git/"+repo3, `{"defaultBranch":"main"}`, http.StatusCreated)
	eventually(t, "the create", func() bool { _, err := k.rows.Get(context.Background(), repo3); return err == nil })

	src.set(func(f *fake) { f.repos[projectA][2].Repository.Name = ptr("qits-ci-runner-daemon") })
	call(http.MethodPut, "/git/"+repo3+"/names",
		`{"projectId":"`+projectA+`","projectSlug":"qits","names":["qits-ci-runner-daemon"],"revision":1}`, http.StatusOK)
	eventually(t, "the rename", func() bool { return str(k.get(t, repo3).Name) == "qits-ci-runner-daemon" })

	src.set(func(f *fake) { f.repos[projectA] = f.repos[projectA][:2] })
	call(http.MethodDelete, "/git/"+repo3, "", http.StatusNoContent)
	eventually(t, "the delete", func() bool {
		_, err := k.rows.Get(context.Background(), repo3)
		return errors.Is(err, repositories.ErrNotFound)
	})
}
