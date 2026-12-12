package archives_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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

type clearDeployments struct{}

func (clearDeployments) Check(context.Context, string) (archive.DeploymentActiveResult, error) {
	return archive.DeploymentActiveResult{}, nil
}

type clearReleases struct{ opened []string }

func (c *clearReleases) ListRequests(context.Context, string) ([]archive.ReleaseRequestSummary, error) {
	return nil, nil
}

func (c *clearReleases) OpenRequest(_ context.Context, repoID, branch string) (archive.OpenedReleaseRequest, error) {
	c.opened = append(c.opened, repoID+":"+branch)
	return archive.OpenedReleaseRequest{ID: "rr-id", QualifiedID: "qqit-rr-1"}, nil
}

type clearBlockers struct{}

func (clearBlockers) Check(context.Context, string) (archive.ArchiveBlockersResult, error) {
	return archive.ArchiveBlockersResult{}, nil
}

type fakeArtifacts struct {
	removed int
	calls   []string
}

func (f *fakeArtifacts) Purge(_ context.Context, app, repo string) (int, error) {
	f.calls = append(f.calls, app+"/"+repo)
	return f.removed, nil
}

type noopRenamer struct{}

func (noopRenamer) Rename(_ context.Context, _, u, _ string) (string, error) { return u, nil }

type kit struct {
	env       *testkit.Env
	db        *breakable
	releases  *clearReleases
	artifacts *fakeArtifacts
}

func start(t *testing.T, follow bool, unconfigured bool) *kit {
	t.Helper()
	k := &kit{
		releases:  &clearReleases{},
		artifacts: &fakeArtifacts{removed: 2},
	}
	register := func(mux app.Mux, d *app.Deps) {
		k.db = &breakable{DB: d.DB}
		d.DB = k.db
		if unconfigured {
			archives.Register(mux, d)
		} else {
			archives.RegisterWith(archive.Peers{
				Deployments:   clearDeployments{},
				Releases:      k.releases,
				Blockers:      clearBlockers{},
				Artifacts:     k.artifacts,
				BackupRenamer: noopRenamer{},
			})(mux, d)
		}
	}
	k.env = testkit.Start(t, testkit.Options{
		Routes: []server.Routes{register},
		Config: func(c *config.Config) { c.Follow.Enabled = follow },
	})
	ctx := context.Background()
	r, err := k.env.Deps.Repos.Create(ctx, repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	c := testkit.Commit(t, r, "", testkit.Text(map[string]string{".config/qits/deployments.yml": "host: ci\n"}), nil, "chore(platform): seed\n")
	testkit.SetRef(t, r, "refs/heads/main", c)
	name := "qits-ci-service"
	mainBranch := "main"
	arch := "SERVICE"
	if _, err := (&repositories.Rows{DB: k.env.Deps.DB}).Upsert(ctx, repoID, repositories.Input{
		ProjectID: project, ProjectSlug: "qits",
		Name: &name, MainBranch: &mainBranch, Archetype: &arch,
		Names: []string{name}, NamesRevision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	return k
}

func (k *kit) mint(t *testing.T, roles []string, claims map[string]any) string {
	return k.env.Idp.Mint(t, roles, claims)
}

func (k *kit) callBody(t *testing.T, path, bearer, body string, want int, code string) archive.Answer {
	t.Helper()
	res, raw := k.env.Request(t, "POST", path, bearer, body)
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

func TestArchiveAndUnarchiveHTTP(t *testing.T) {
	k := start(t, false, false)
	admin := k.mint(t, []string{"qits:admin"}, map[string]any{"preferred_username": "ada"})

	// Malformed JSON / invalid purge field -> 400.
	k.callBody(t, base+"/archive", admin, "{bad", http.StatusBadRequest, "bad-request")
	k.callBody(t, base+"/archive", admin, `["not-an-object"]`, http.StatusBadRequest, "bad-request")
	k.callBody(t, base+"/archive", admin, `{"purge":"yes"}`, http.StatusBadRequest, "bad-request")

	// Unarchive when active -> 200 unchanged.
	if u := k.callBody(t, base+"/unarchive", k.mint(t, []string{"qits:system"}, nil), "", http.StatusOK, ""); u.Outcome != archive.Unchanged || u.Archived {
		t.Fatalf("unexpected unchanged unarchive: %+v", u)
	}

	// Archive with purge=true -> 200 archived.
	a := k.callBody(t, base+"/archive", admin, `{"purge":true}`, http.StatusOK, "")
	if a.Outcome != archive.Archived || !a.Archived || *a.PreviousName != "qits-ci-service" ||
		*a.Name != "archived_qits-ci-service" || !a.Purged || a.RemovedPackages == nil || *a.RemovedPackages != 2 {
		t.Fatalf("unexpected archive answer: %+v", a)
	}

	// Archive again without body -> 200 unchanged.
	again := k.callBody(t, base+"/archive", admin, "", http.StatusOK, "")
	if again.Outcome != archive.Unchanged || !again.Archived {
		t.Fatalf("unexpected idempotent archive: %+v", again)
	}

	// Archive again with purge=true -> 409 already-archived.
	k.callBody(t, base+"/archive", admin, `{"purge":true}`, http.StatusConflict, "already-archived")

	// Unarchive via desk in own project -> 200 unarchived.
	desk := k.mint(t, []string{"qits:desk", "qits:agent"}, map[string]any{"project": project})
	u := k.callBody(t, base+"/unarchive", desk, "", http.StatusOK, "")
	if u.Outcome != archive.Unarchived || u.Archived || *u.Name != "qits-ci-service" {
		t.Fatalf("unexpected unarchive answer: %+v", u)
	}

	// Authz & validation checks.
	k.callBody(t, base+"/archive", k.mint(t, []string{"qits:desk", "qits:agent"}, map[string]any{"project": "another"}), "", http.StatusForbidden, "forbidden")
	k.callBody(t, base+"/archive", k.mint(t, []string{"qits:agent"}, nil), "", http.StatusForbidden, "")
	k.callBody(t, "/githost/api/repositories/0190a5b0-0000-7000-8000-00000000dead/archive", admin, "", http.StatusNotFound, "no-such-repository")
	k.callBody(t, "/githost/api/repositories/x..y/archive", admin, "", http.StatusBadRequest, "bad-request")

	// DB fault -> 500.
	k.db.broken.Store("from repository r")
	k.callBody(t, base+"/archive", admin, "", http.StatusInternalServerError, "")
}

func TestUnconfiguredPeersAndFollowGuard(t *testing.T) {
	// With real clients and unset peer URLs, archiving fails closed with 503.
	k := start(t, false, true)
	admin := k.mint(t, []string{"qits:admin"}, nil)
	k.callBody(t, base+"/archive", admin, "", http.StatusServiceUnavailable, "deployments-check-failed")
	// Unarchive on already-active repo still returns 200 unchanged without hitting peers.
	if u := k.callBody(t, base+"/unarchive", admin, "", http.StatusOK, ""); u.Outcome != archive.Unchanged {
		t.Fatalf("unexpected unarchive: %+v", u)
	}

	// Follow guard refuses both archive and unarchive with 409 githost-follows.
	f := start(t, true, false)
	admin = f.mint(t, []string{"qits:admin"}, nil)
	f.callBody(t, base+"/archive", admin, "", http.StatusConflict, "githost-follows")
	f.callBody(t, base+"/unarchive", admin, "", http.StatusConflict, "githost-follows")
	if len(f.releases.opened) != 0 || !strings.Contains(archives.FollowsDetail, "qits-projects") {
		t.Fatal("acted while follow runs")
	}
}
