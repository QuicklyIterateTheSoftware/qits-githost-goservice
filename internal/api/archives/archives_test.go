package archives_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/archives"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	project = "0190a5b0-0000-7000-8000-0000000000aa"
	repoID  = "0190a5b0-0000-7000-8000-0000000000c1"
	base    = "/githost/api/repositories/" + repoID
)

var errDown = errors.New("injected: the database is down")

type breakable struct {
	app.DB
	broken atomic.Value
}

func (b *breakable) fails(sql string) bool {
	s, _ := b.broken.Load().(string)
	return s != "" && strings.Contains(sql, s)
}

func (b *breakable) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if b.fails(sql) {
		return pgconn.CommandTag{}, errDown
	}
	return b.DB.Exec(ctx, sql, args...)
}

func (b *breakable) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if b.fails(sql) {
		return nil, errDown
	}
	return b.DB.Query(ctx, sql, args...)
}

func (b *breakable) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if b.fails(sql) {
		return downRow{}
	}
	return b.DB.QueryRow(ctx, sql, args...)
}

type downRow struct{}

func (downRow) Scan(...any) error { return errDown }

type requests struct{ asked []string }

func (r *requests) Available(context.Context) error { return nil }

func (r *requests) Ask(_ context.Context, repoID, branch, requester string) (archive.Request, error) {
	r.asked = append(r.asked, branch+" "+requester)
	return archive.Request{ID: "rr-id", QualifiedID: "qits-ci-service-rr-1"}, nil
}

type kit struct {
	env  *testkit.Env
	db   *breakable
	reqs *requests
}

func start(t *testing.T, follow bool, stub bool) *kit {
	t.Helper()
	k := &kit{reqs: &requests{}}
	register := func(mux app.Mux, d *app.Deps) {
		k.db = &breakable{DB: d.DB}
		d.DB = k.db
		if stub {
			archives.Register(mux, d)
		} else {
			archives.RegisterWith(k.reqs)(mux, d)
		}
	}
	k.env = testkit.Start(t, testkit.Options{Routes: []server.Routes{register}, Config: func(c *config.Config) { c.Follow.Enabled = follow }})
	ctx := context.Background()
	r, err := k.env.Deps.Repos.Create(ctx, repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	c := testkit.Commit(t, r, "", testkit.Text(map[string]string{archive.Path: "repository:\n  archetype: SERVICE\n"}), nil, "chore(platform): seed\n")
	testkit.SetRef(t, r, "refs/heads/main", c)
	name := "qits-ci-service"
	if _, err := (&repositories.Rows{DB: k.env.Deps.DB}).Upsert(ctx, repoID, repositories.Input{ProjectID: project, ProjectSlug: "qits",
		Name: &name, MainBranch: &name, Names: []string{name}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.env.Deps.DB.Exec(ctx, "update repository set main_branch = 'main' where id = $1", repoID); err != nil {
		t.Fatal(err)
	}
	return k
}

func (k *kit) mint(t *testing.T, roles []string, claims map[string]any) string {
	return k.env.Idp.Mint(t, roles, claims)
}

func (k *kit) call(t *testing.T, path, bearer string, want int, code string) archive.Answer {
	t.Helper()
	res, raw := k.env.Request(t, "POST", path, bearer, "")
	if res.StatusCode != want {
		t.Fatalf("%s: %d, want %d: %s", path, res.StatusCode, want, raw)
	}
	var e struct{ Error string }
	_ = json.Unmarshal([]byte(raw), &e)
	if e.Error != code {
		t.Fatalf("%s: error %q, want %q: %s", path, e.Error, code, raw)
	}
	var a archive.Answer
	_ = json.Unmarshal([]byte(raw), &a)
	return a
}

func TestArchiveAndUnarchive(t *testing.T) {
	k := start(t, false, false)
	admin := k.mint(t, []string{"qits:admin"}, map[string]any{"preferred_username": "ada"})
	a := k.call(t, base+"/archive", admin, http.StatusAccepted, "")
	if a.Outcome != archive.Requested || *a.Branch != "archive/qits-ci-service" || *a.QualifiedID != "qits-ci-service-rr-1" ||
		len(k.reqs.asked) != 1 || k.reqs.asked[0] != "archive/qits-ci-service ada" {
		t.Fatalf("%+v %v", a, k.reqs.asked)
	}
	if len(k.env.Bus.Take()) == 0 {
		t.Fatal("the branch's moves were not announced")
	}
	if u := k.call(t, base+"/unarchive", k.mint(t, []string{"qits:system"}, nil), http.StatusOK, ""); u.Outcome != archive.Unchanged {
		t.Fatalf("%+v", u)
	}
	desk := k.mint(t, []string{"qits:desk", "qits:agent"}, map[string]any{"project": project})
	k.call(t, base+"/archive", desk, http.StatusAccepted, "")
	k.call(t, base+"/archive", k.mint(t, []string{"qits:desk", "qits:agent"}, map[string]any{"project": "another"}), http.StatusForbidden, "forbidden")
	k.call(t, base+"/archive", k.mint(t, []string{"qits:agent"}, nil), http.StatusForbidden, "")
	k.call(t, "/githost/api/repositories/0190a5b0-0000-7000-8000-00000000dead/archive", admin, http.StatusNotFound, "no-such-repository")
	k.call(t, "/githost/api/repositories/x..y/archive", admin, http.StatusBadRequest, "bad-request")
	k.db.broken.Store("from repository r")
	k.call(t, base+"/archive", admin, http.StatusInternalServerError, "")
}

func TestArchiveFaultsAndRefusals(t *testing.T) {
	k := start(t, false, false)
	admin := k.mint(t, []string{"qits:admin"}, nil)
	if _, err := k.env.Deps.DB.Exec(context.Background(), "update repository set main_branch = 'gone' where id = $1", repoID); err != nil {
		t.Fatal(err)
	}
	k.call(t, base+"/archive", admin, http.StatusBadGateway, "no-main")
	if _, err := k.env.Deps.DB.Exec(context.Background(), "update repository set main_branch = 'main' where id = $1", repoID); err != nil {
		t.Fatal(err)
	}
	if _, err := k.env.Deps.Repos.Delete(repoID); err != nil {
		t.Fatal(err)
	}
	k.call(t, base+"/archive", admin, http.StatusNotFound, "no-such-repository")
}

// Until this host can ask for release requests an archive that would write
// answers 503 and writes nothing, and one main already says answers 200;
// while the follow runs, 409.
func TestTheStandInAndTheFollow(t *testing.T) {
	k := start(t, false, true)
	admin := k.mint(t, []string{"qits:admin"}, nil)
	k.call(t, base+"/archive", admin, http.StatusServiceUnavailable, "release-requests-unavailable")
	// What needs no release request still answers: main already says it.
	if u := k.call(t, base+"/unarchive", admin, http.StatusOK, ""); u.Outcome != archive.Unchanged {
		t.Fatalf("%+v", u)
	}
	if sha, _ := k.env.Deps.Repos.Open(repoID).RefSHA(context.Background(), "refs/heads/archive/qits-ci-service"); sha != "" {
		t.Fatal("wrote a branch")
	}
	f := start(t, true, false)
	admin = f.mint(t, []string{"qits:admin"}, nil)
	f.call(t, base+"/archive", admin, http.StatusConflict, "githost-follows")
	f.call(t, base+"/unarchive", admin, http.StatusConflict, "githost-follows")
	if len(f.reqs.asked) != 0 || !strings.Contains(archives.FollowsDetail, "qits-projects") {
		t.Fatal("asked while the follow runs")
	}
}

func TestAFaultOfTheGitHost(t *testing.T) {
	k := start(t, false, false)
	admin := k.mint(t, []string{"qits:admin"}, nil)
	r := k.env.Deps.Repos.Open(repoID)
	if err := os.RemoveAll(r.Dir + "/objects"); err != nil {
		t.Fatal(err)
	}
	k.call(t, base+"/archive", admin, http.StatusInternalServerError, "")
}
