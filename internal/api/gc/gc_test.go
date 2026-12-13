package gc_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
func start(t *testing.T, follow bool) *kit {
	t.Helper()
	k := &kit{}
	register := func(mux app.Mux, d *app.Deps) {
		k.db = &breakable{DB: d.DB}
		d.DB = k.db
		gc.Register(mux, d)
	}
	k.env = testkit.Start(t, testkit.Options{Routes: []server.Routes{register}, Config: func(c *config.Config) {
		c.Follow.Enabled = follow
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
	sha, err := k.env.Deps.Repos.Open(repoID).RefSHA(context.Background(), "refs/tags/"+tag)
	if err != nil {
		t.Fatal(err)
	}
	return sha != ""
}

// A body without dryRun is a dry run; only dryRun false deletes.
func TestCollectTags(t *testing.T) {
	k := start(t, false)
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

// ciDaemon is retired (qits-3878): absent or null it is empty; an older
// caller's {} still answers, and a version in it is still pinned.
func TestRetiredCIDaemon(t *testing.T) {
	k := start(t, false)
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
	k := start(t, false)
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

// While the follow runs a collection that would delete is a 409; a dry
// run answers.
func TestTheFollow(t *testing.T) {
	k := start(t, true)
	admin := k.env.Idp.Mint(t, []string{"qits:admin"}, nil)
	k.call(t, admin, `{"dryRun":false,"pins":`+pins+`}`, http.StatusConflict, "githost-follows")
	if !k.tagged(t, "2026.101.1") || !strings.Contains(gc.FollowsDetail, "qits-projects") {
		t.Fatal("deleted while the follow runs")
	}
	if rep := k.call(t, admin, `{"dryRun":true,"pins":`+pins+`}`, http.StatusOK, ""); len(rep.Deleted) != 1 {
		t.Fatalf("%+v", rep)
	}
}
