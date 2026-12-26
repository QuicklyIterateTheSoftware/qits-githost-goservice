package gc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/gc"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/tagsgc"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	project = "0190a5b0-0000-7000-8000-0000000000aa"
	repoID  = "0190a5b0-0000-7000-8000-0000000000c1"
	path    = "/githost/api/gc/tags"
)

type breakable struct {
	app.DB
	broken atomic.Bool
}

func (b *breakable) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if b.broken.Load() {
		return nil, errors.New("injected: the database is down")
	}
	return b.DB.Query(ctx, sql, args...)
}

type kit struct {
	env *testkit.Env
	db  *breakable
}

// start is a repository with an old release tag nothing keeps, and the
// newest (KeepNewest 1).
func start(t *testing.T) *kit {
	t.Helper()
	k := &kit{}
	register := func(mux app.Mux, d *app.Deps) {
		k.db = &breakable{DB: d.DB}
		d.DB = k.db
		gc.Register(mux, d)
	}
	k.env = testkit.Start(t, testkit.Options{Routes: []server.Routes{register}, Config: func(c *config.Config) {
		c.TagGC.KeepNewest = 1
	}})
	ctx := context.Background()
	r, err := k.env.Deps.Repos.Create(ctx, repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	a := testkit.Commit(t, r, "", testkit.Text(map[string]string{"a": "a\n"}), nil, "feat(qits-1): a\n")
	b := testkit.Commit(t, r, a, testkit.Text(map[string]string{"b": "b\n"}), nil, "feat(qits-1): b\n")
	testkit.SetRef(t, r, "refs/heads/main", b)
	testkit.SetRef(t, r, "refs/tags/2026.101.1", a)
	testkit.SetRef(t, r, "refs/tags/2026.102.1", b)
	name := "qits-ci-service"
	if _, err := (&repositories.Rows{DB: k.env.Deps.DB}).Upsert(ctx, repoID, repositories.Input{ProjectID: project, ProjectSlug: "qits",
		Name: &name, Names: []string{name}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	return k
}

const pins = `{"deployments":[],"dependencies":[],"workspaceLaunches":[],"projectLaunches":[]}`

func (k *kit) call(t *testing.T, bearer, body string, want int, code string) tagsgc.Report {
	t.Helper()
	res, raw := k.env.Request(t, "POST", path, bearer, body)
	if res.StatusCode != want {
		t.Fatalf("%d, want %d: %s", res.StatusCode, want, raw)
	}
	var e struct{ Error string }
	_ = json.Unmarshal([]byte(raw), &e)
	if e.Error != code {
		t.Fatalf("error %q, want %q: %s", e.Error, code, raw)
	}
	var rep tagsgc.Report
	_ = json.Unmarshal([]byte(raw), &rep)
	return rep
}

func (k *kit) tagged(t *testing.T, tag string) bool {
	t.Helper()
	sha, err := testkit.Repo(t, k.env.Deps.Repos, repoID).RefSHA(context.Background(), "refs/tags/"+tag)
	if err != nil {
		t.Fatal(err)
	}
	return sha != ""
}

// A body without dryRun is a dry run; only dryRun false deletes.
func TestCollectTags(t *testing.T) {
	k := start(t)
	admin := k.env.Idp.Mint(t, []string{"qits:admin"}, nil)
	rep := k.call(t, admin, `{"pins":`+pins+`}`, http.StatusOK, "")
	if !rep.DryRun || len(rep.Deleted) != 1 || rep.Deleted[0].Tag != "2026.101.1" || !k.tagged(t, "2026.101.1") {
		t.Fatalf("%+v", rep)
	}
	// A pinned version stays.
	pinned := strings.Replace(pins, `"deployments":[]`, `"deployments":[{"version":"2026.101.1"}]`, 1)
	if rep := k.call(t, admin, `{"dryRun":false,"pins":`+pinned+`}`, http.StatusOK, ""); len(rep.Deleted) != 0 || rep.Kept.PinnedVersion != 1 {
		t.Fatalf("%+v", rep)
	}
	rep = k.call(t, k.env.Idp.Mint(t, []string{"qits:system"}, nil), `{"dryRun":false,"pins":`+pins+`}`, http.StatusOK, "")
	if rep.DryRun || len(rep.Deleted) != 1 || k.tagged(t, "2026.101.1") || !k.tagged(t, "2026.102.1") {
		t.Fatalf("%+v", rep)
	}
	k.call(t, k.env.Idp.Mint(t, []string{"qits:admin-agent"}, nil), `{"pins":`+pins+`}`, http.StatusOK, "")
	for _, role := range []string{"qits:agent", "qits:desk", "qits:desk-admin"} {
		k.call(t, k.env.Idp.Mint(t, []string{role}, nil), `{"pins":`+pins+`}`, http.StatusForbidden, "")
	}
	k.db.broken.Store(true)
	k.call(t, admin, `{"dryRun":false,"pins":`+pins+`}`, http.StatusInternalServerError, "database")
}

const baselinePins = "/githost/api/gc/baseline-pins"

func (k *kit) baselines(t *testing.T, bearer, body string, want int, code string) (tagsgc.BaselinePins, string) {
	t.Helper()
	res, raw := k.env.Request(t, "POST", baselinePins, bearer, body)
	var e struct{ Error, Detail string }
	_ = json.Unmarshal([]byte(raw), &e)
	if res.StatusCode != want || e.Error != code {
		t.Fatalf("%d %q, want %d %q: %s", res.StatusCode, e.Error, want, code, raw)
	}
	var pins tagsgc.BaselinePins
	_ = json.Unmarshal([]byte(raw), &pins)
	return pins, e.Detail
}

// The list has what a pin or a branch keeps, takes collectTags' pins and
// roles, and is an error, never shorter, when something cannot be read.
func TestBaselinePins(t *testing.T) {
	k := start(t)
	log := k.env.KeepLog()
	repo := testkit.Repo(t, k.env.Deps.Repos, repoID)
	admin := k.env.Idp.Mint(t, []string{"qits:admin"}, nil)
	body := `{"pins":` + pins + `}`
	if res, raw := k.env.Request(t, "POST", baselinePins, admin, body); res.StatusCode != http.StatusOK ||
		!strings.Contains(raw, `"refs":2`) || !strings.Contains(raw, `"blobs":[]`) || !strings.Contains(raw, `"generatedAt":"20`) {
		t.Fatalf("%d %s", res.StatusCode, raw)
	}
	reference := func(ref, digit string) {
		sha := testkit.Commit(t, repo, "", testkit.Text(map[string]string{".baselines/a.png.ref": "sha256:" + strings.Repeat(digit, 64) + " 1\n"}), nil, "feat(qits-1): a\n")
		testkit.SetRef(t, repo, ref, sha)
	}
	// Not merged into main: in flight.
	reference("refs/tags/2026.101.1", "b")
	reference("refs/heads/main", "a")
	if got, _ := k.baselines(t, admin, body, http.StatusOK, ""); strings.Join(got.Blobs, " ") != strings.Repeat("a", 64)+" "+strings.Repeat("b", 64) || got.Refs != 3 {
		t.Fatalf("%+v", got)
	}
	// Merged, only a pin keeps it.
	merged := testkit.Commit(t, repo, "", testkit.Text(map[string]string{".baselines/a.png.ref": "sha256:" + strings.Repeat("c", 64) + " 1\n"}), nil, "feat(qits-1): c\n")
	next := testkit.Commit(t, repo, merged, testkit.Text(map[string]string{".baselines/a.png.ref": "sha256:" + strings.Repeat("a", 64) + " 1\n"}), nil, "feat(qits-1): d\n")
	testkit.SetRef(t, repo, "refs/heads/main", next)
	testkit.SetRef(t, repo, "refs/tags/2026.101.1", merged)
	if got, _ := k.baselines(t, admin, body, http.StatusOK, ""); strings.Join(got.Blobs, " ") != strings.Repeat("a", 64) || got.Refs != 2 {
		t.Fatalf("%+v", got)
	}
	pinned := strings.Replace(body, `"deployments":[]`, `"deployments":[{"version":"2026.101.1"}]`, 1)
	for _, role := range []string{"qits:admin", "qits:admin-agent", "qits:system"} {
		if got, _ := k.baselines(t, k.env.Idp.Mint(t, []string{role}, nil), pinned, http.StatusOK, ""); len(got.Blobs) != 2 || got.Refs != 3 {
			t.Fatalf("%s: %+v", role, got)
		}
	}
	// A pin on its pacts alone keeps none of its baselines (qits-5380).
	pact := strings.Replace(body, `"deployments":[]`, `"deployments":[{"name":"eu.wohlben.qits:a-pacts-b","version":"2026.101.1"}]`, 1)
	if got, _ := k.baselines(t, admin, pact, http.StatusOK, ""); len(got.Blobs) != 1 || got.Refs != 2 {
		t.Fatalf("%+v", got)
	}
	for _, role := range []string{"qits:agent", "qits:desk", "qits:desk-admin"} {
		k.baselines(t, k.env.Idp.Mint(t, []string{role}, nil), body, http.StatusForbidden, "")
	}
	k.baselines(t, admin, `[]`, http.StatusBadRequest, "bad-request")
	k.baselines(t, admin, `{"pins":[]}`, http.StatusBadRequest, "bad-request")
	k.baselines(t, admin, `{}`, http.StatusBadRequest, "bad-pins")
	k.baselines(t, admin, strings.Replace(body, `"deployments":[]`, `"deployments":"x"`, 1), http.StatusBadRequest, "bad-pins")
	k.baselines(t, admin, `{"pins":`+pins+`,"x":"`+strings.Repeat("x", 4<<20)+`"}`, http.StatusRequestEntityTooLarge, "too-large")

	testkit.SetRef(t, repo, "refs/heads/side", testkit.Commit(t, repo, "", testkit.Text(map[string]string{".baselines/bad.ref": "no\n"}), nil, "feat(qits-1): e\n"))
	log.Take()
	_, detail := k.baselines(t, admin, body, http.StatusInternalServerError, "baselines-unreadable")
	if !strings.Contains(detail, "qits-ci-service: could not read refs/heads/side:.baselines/bad.ref") {
		t.Fatal(detail)
	}
	if said := log.Take(); !strings.Contains(said, "level=ERROR") || !strings.Contains(said, "bad.ref") {
		t.Fatal(said)
	}
	k.db.broken.Store(true)
	k.baselines(t, admin, body, http.StatusInternalServerError, "database")
}

// ciDaemon is retired (qits-3878): absent or null it is empty; an older
// caller's {} still answers, and a version in it is still pinned.
func TestRetiredCIDaemon(t *testing.T) {
	k := start(t)
	admin := k.env.Idp.Mint(t, []string{"qits:admin"}, nil)
	for _, ci := range []string{`"ciDaemon":{},`, `"ciDaemon":null,`, `"ciDaemon":[],`} {
		body := `{"pins":` + strings.Replace(pins, `{`, `{`+ci, 1) + `}`
		if rep := k.call(t, admin, body, http.StatusOK, ""); len(rep.Deleted) != 1 {
			t.Fatalf("%s: %+v", ci, rep)
		}
	}
	pinned := strings.Replace(pins, `{`, `{"ciDaemon":{"image":"qits/ci:2026.101.1","version":"2026.101.1"},`, 1)
	if rep := k.call(t, admin, `{"dryRun":false,"pins":`+pinned+`}`, http.StatusOK, ""); len(rep.Deleted) != 0 || rep.Kept.PinnedVersion != 1 {
		t.Fatalf("%+v", rep)
	}
}

// Every pin source must be there, as the source's answer.
func TestBadBodies(t *testing.T) {
	k := start(t)
	admin := k.env.Idp.Mint(t, []string{"qits:admin"}, nil)
	k.call(t, admin, `{"dryRun":false}`, http.StatusBadRequest, "bad-pins")
	for _, source := range gc.PinSources {
		missing := strings.Replace(pins, `"`+source+`":`, `"other":`, 1)
		k.call(t, admin, `{"dryRun":false,"pins":`+missing+`}`, http.StatusBadRequest, "bad-pins")
		text := strings.Replace(pins, `"`+source+`":[]`, `"`+source+`":"2026.101.1"`, 1)
		text = strings.Replace(text, `"`+source+`":{}`, `"`+source+`":"2026.101.1"`, 1)
		k.call(t, admin, `{"dryRun":false,"pins":`+text+`}`, http.StatusBadRequest, "bad-pins")
	}
	// The retired ciDaemon is optional, but when sent it is still an answer.
	k.call(t, admin, `{"dryRun":false,"pins":`+strings.Replace(pins, `{`, `{"ciDaemon":"2026.101.1",`, 1)+`}`, http.StatusBadRequest, "bad-pins")
	k.call(t, admin, `[]`, http.StatusBadRequest, "bad-request")
	k.call(t, admin, `{"pins":`+pins+`,"x":"`+strings.Repeat("x", 4<<20)+`"}`, http.StatusRequestEntityTooLarge, "too-large")
	if !k.tagged(t, "2026.101.1") {
		t.Fatal("a refused body deleted")
	}
}

// cancelling fails the listing of the repositories as cancelled, after leave.
type cancelling struct {
	app.DB
	leave func()
}

func (c *cancelling) Query(context.Context, string, ...any) (pgx.Rows, error) {
	c.leave()
	return nil, context.Canceled
}

// A collection its caller cancelled is no ERROR; one cancelled beneath a
// caller who waits is (qits-4800).
func TestOnlyTheCallersOwnCancellationIsNoError(t *testing.T) {
	k := start(t)
	admin := k.env.Idp.Mint(t, []string{"qits:admin"}, nil)
	k.call(t, admin, `{"pins":`+pins+`}`, http.StatusOK, "") // so the idp's keys are held
	mux := http.NewServeMux()
	k.env.Register(mux)
	for level, leaves := range map[string]bool{"DEBUG": true, "ERROR": false} {
		var logs bytes.Buffer
		k.env.Deps.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		ctx, leave := context.WithCancel(context.Background())
		defer leave()
		if !leaves {
			leave = func() {}
		}
		k.db.DB = &cancelling{k.env.Deps.DB, leave}
		r := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader(`{"pins":`+pins+`}`))
		r.Header.Set("Authorization", "Bearer "+admin)
		mux.ServeHTTP(httptest.NewRecorder(), r)
		if !strings.Contains(logs.String(), "level="+level+` msg="tag collection: the repositories could not be listed"`) {
			t.Errorf("the caller left: %v, want %s: %s", leaves, level, &logs)
		}
	}
}
