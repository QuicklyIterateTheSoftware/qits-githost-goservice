package records_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/records"
	"qits.wohlben.eu/qits-githost-goservice/internal/follow"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	repoA   = "0190a5b0-0000-7000-8000-00000000000a"
	repoB   = "0190a5b0-0000-7000-8000-00000000000b"
	project = "0190a5b0-0000-7000-8000-0000000000aa"
	base    = "/githost/api/repository-records/"
)

type kit struct {
	env                        *testkit.Env
	system, admin, agent, desk string
}

func start(t *testing.T) *kit {
	env := testkit.Start(t, testkit.Options{Routes: []server.Routes{records.Register}})
	return &kit{
		env:    env,
		system: env.Idp.Mint(t, []string{"qits:system"}, nil),
		admin:  env.Idp.Mint(t, []string{"qits:admin"}, nil),
		agent:  env.Idp.Mint(t, []string{"qits:agent"}, nil),
		desk:   env.Idp.Mint(t, []string{"qits:desk-admin"}, nil),
	}
}

func (k *kit) call(t *testing.T, method, path, bearer, body string, want int) string {
	t.Helper()
	res, raw := k.env.Request(t, method, path, bearer, body)
	if res.StatusCode != want {
		t.Fatalf("%s %s: %d, want %d: %s", method, path, res.StatusCode, want, raw)
	}
	return raw
}

func one(t *testing.T, raw string) repositories.Repository {
	t.Helper()
	var v struct{ Repository repositories.Repository }
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v.Repository
}

func many(t *testing.T, raw string) []repositories.Repository {
	t.Helper()
	var v struct{ Repositories []repositories.Repository }
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v.Repositories
}

const rowA = `{"projectId":"` + project + `","projectSlug":"qits","name":"qits-ci-service","mainBranch":"main",
	"archetype":"SERVICE","component":"qits-ci","names":["qits-ci-service","ci"],"namesRevision":1,
	"lastBackup":{"outcome":"AUTH_REQUIRED","at":"2026-12-07T10:00:00.5Z","detail":"sign in"}}`

// A written row reads back the same by id, in the lists and by its names.
func TestARowReadsBackEveryWay(t *testing.T) {
	k := start(t)
	r := one(t, k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusCreated))
	if r.ID != repoA || *r.Name != "qits-ci-service" || *r.MainBranch != "main" || *r.Archetype != "SERVICE" ||
		*r.Component != "qits-ci" || r.ProjectID != project || *r.ProjectSlug != "qits" || r.ShortSlug != nil ||
		r.Archived || r.BackupURL != nil || r.ConfigWarning != nil || r.NamesRevision != 1 ||
		!slices.Equal(r.Names, []string{"ci", "qits-ci-service"}) ||
		*r.CloneURL != testkit.PublicURL+"/git/qits/qits-ci-service" {
		t.Fatalf("%+v", r)
	}
	if b := r.LastBackup; b == nil || b.Outcome != "AUTH_REQUIRED" || *b.At != "2026-12-07T10:00:00.500Z" || *b.Detail != "sign in" {
		t.Fatalf("last backup %+v", r.LastBackup)
	}
	k.call(t, "PUT", base+repoB, k.system, `{"projectId":"other","projectSlug":"other"}`, http.StatusCreated)

	if got := one(t, k.call(t, "GET", base+repoA, k.agent, "", http.StatusOK)); got.ID != repoA {
		t.Fatalf("by id %+v", got)
	}
	all := many(t, k.call(t, "GET", "/githost/api/repository-records", k.desk, "", http.StatusOK))
	if len(all) != 2 || all[0].ID != repoA || all[1].ID != repoB || all[1].Name != nil || all[1].CloneURL != nil ||
		all[1].LastBackup != nil || all[1].NamesRevision != -1 || all[1].Names == nil {
		t.Fatalf("all %+v", all)
	}
	for _, p := range []string{project, "qits"} {
		list := many(t, k.call(t, "GET", "/githost/api/projects/"+p+"/repositories", k.admin, "", http.StatusOK))
		if len(list) != 1 || list[0].ID != repoA {
			t.Fatalf("project %s: %+v", p, list)
		}
	}
	if list := many(t, k.call(t, "GET", "/githost/api/projects/nobody/repositories", k.admin, "", http.StatusOK)); len(list) != 0 {
		t.Fatalf("an unknown project: %+v", list)
	}
	for _, n := range []string{"qits-ci-service", "ci", "ci.git"} {
		raw := k.call(t, "GET", "/githost/api/projects/qits/repositories/"+n, k.system, "", http.StatusOK)
		var v struct{ RepositoryID string }
		_ = json.Unmarshal([]byte(raw), &v)
		if v.RepositoryID != repoA || one(t, raw).ID != repoA {
			t.Fatalf("by name %s: %s", n, raw)
		}
	}
	k.call(t, "GET", "/githost/api/projects/qits/repositories/nothing", k.agent, "", http.StatusNotFound)
	k.call(t, "GET", base+repoB+"0", k.agent, "", http.StatusNotFound)

	// An archived repository named archived_<name> resolves cleanly by name.
	const archivedName = "archived_qits-foo-service"
	k.call(t, "PUT", base+repoB, k.system,
		`{"projectId":"`+project+`","projectSlug":"qits","name":"`+archivedName+`","archived":true,"names":["`+archivedName+`"],"namesRevision":1}`,
		http.StatusOK)
	for _, n := range []string{archivedName, archivedName + ".git"} {
		raw := k.call(t, "GET", "/githost/api/projects/qits/repositories/"+n, k.system, "", http.StatusOK)
		var v struct{ RepositoryID string }
		_ = json.Unmarshal([]byte(raw), &v)
		got := one(t, raw)
		if v.RepositoryID != repoB || got.ID != repoB || !got.Archived || *got.Name != archivedName {
			t.Fatalf("archived by name %s: %s", n, raw)
		}
	}
}

// A rename is a whole row with the new name and a newer names revision; an
// older names revision leaves the names alone.
func TestARenameAndAStaleNameSet(t *testing.T) {
	k := start(t)
	k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusCreated)
	renamed := `{"projectId":"` + project + `","projectSlug":"qits","name":"qits-ci-goservice","mainBranch":"trunk",
		"archived":true,"configWarning":"odd","names":["qits-ci-goservice"],"namesRevision":2}`
	r := one(t, k.call(t, "PUT", base+repoA, k.system, renamed, http.StatusOK))
	if *r.Name != "qits-ci-goservice" || *r.MainBranch != "trunk" || !r.Archived || *r.ConfigWarning != "odd" ||
		r.Archetype != nil || r.LastBackup != nil || !slices.Equal(r.Names, []string{"qits-ci-goservice"}) || r.NamesRevision != 2 {
		t.Fatalf("%+v", r)
	}
	k.call(t, "GET", "/githost/api/projects/qits/repositories/ci", k.agent, "", http.StatusNotFound)

	stale := `{"projectId":"` + project + `","projectSlug":"qits","name":"ci","names":["ci"],"namesRevision":1}`
	r = one(t, k.call(t, "PUT", base+repoA, k.system, stale, http.StatusOK))
	if *r.Name != "ci" || !slices.Equal(r.Names, []string{"qits-ci-goservice"}) || r.NamesRevision != 2 {
		t.Fatalf("a stale name set moved the names: %+v", r)
	}
}

// A write without names keeps the names the index holds.
func TestAWriteWithoutNamesKeepsThem(t *testing.T) {
	k := start(t)
	k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusCreated)
	r := one(t, k.call(t, "PUT", base+repoA, k.system, `{"projectId":"`+project+`","projectSlug":"qits","name":"ci"}`, http.StatusOK))
	if !slices.Equal(r.Names, []string{"ci", "qits-ci-service"}) || r.NamesRevision != 1 || *r.CloneURL != testkit.PublicURL+"/git/qits/ci" {
		t.Fatalf("%+v", r)
	}
}

func TestAMalformedRowIsRefused(t *testing.T) {
	k := start(t)
	for _, body := range []string{
		``, `[]`, `{`,
		`{"projectSlug":"qits"}`,
		`{"projectId":"p"}`,
		`{"projectId":"p","projectSlug":"qits","name":"a/b"}`,
		`{"projectId":"p","projectSlug":"qits","name":"a.git"}`,
		`{"projectId":"p","projectSlug":"qits","archetype":"SERVIZE"}`,
		`{"projectId":"p","projectSlug":"qits","mainBranch":" "}`,
		`{"projectId":"p","projectSlug":"qits","lastBackup":{"outcome":"FINE"}}`,
		`{"projectId":"p","projectSlug":"qits","names":["a"]}`,
		`{"projectId":"p","projectSlug":"qits","namesRevision":1}`,
		`{"projectId":"p","projectSlug":"qits","names":["a"],"namesRevision":-1}`,
		`{"projectId":"p","projectSlug":"qits","name":"b","names":["a"],"namesRevision":1}`,
	} {
		k.call(t, "PUT", base+repoA, k.system, body, http.StatusBadRequest)
	}
	k.call(t, "PUT", base+"not%20an%20id", k.system, rowA, http.StatusBadRequest)
}

func TestDelete(t *testing.T) {
	k := start(t)
	k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusCreated)
	k.call(t, "DELETE", base+repoA, k.system, "", http.StatusNoContent)
	k.call(t, "GET", base+repoA, k.system, "", http.StatusNotFound)
	k.call(t, "DELETE", base+repoA, k.system, "", http.StatusNotFound)
}

func TestTheShortSlug(t *testing.T) {
	k := start(t)
	k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusCreated)
	k.call(t, "PUT", base+repoB, k.system, `{"projectId":"`+project+`","projectSlug":"qits"}`, http.StatusCreated)
	slug := func(s string) string { return `{"shortSlug":"` + s + `"}` }

	if r := one(t, k.call(t, "PUT", base+repoA+"/short-slug", k.admin, slug("qcis"), http.StatusOK)); *r.ShortSlug != "qcis" {
		t.Fatalf("%+v", r)
	}
	k.call(t, "PUT", base+repoA+"/short-slug", k.system, slug("qcis"), http.StatusOK)
	k.call(t, "PUT", base+repoB+"/short-slug", k.system, slug("qcis"), http.StatusConflict)
	for _, bad := range []string{slug("qc"), slug("qcisxyz"), slug("QCIS"), slug("qc1s"), `{}`, `{"shortSlug":null}`, ``} {
		k.call(t, "PUT", base+repoB+"/short-slug", k.system, bad, http.StatusBadRequest)
	}
	k.call(t, "PUT", base+"0190a5b0-0000-7000-8000-0000000000ff/short-slug", k.system, slug("qcis"), http.StatusNotFound)
	// A new slug frees the old one.
	k.call(t, "PUT", base+repoA+"/short-slug", k.system, slug("qcise"), http.StatusOK)
	k.call(t, "PUT", base+repoB+"/short-slug", k.system, slug("qcis"), http.StatusOK)
	// A row's write keeps its slug.
	if r := one(t, k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusOK)); *r.ShortSlug != "qcise" {
		t.Fatalf("the write dropped the slug: %+v", r)
	}
	if all := many(t, k.call(t, "GET", "/githost/api/repository-records", k.agent, "", http.StatusOK)); *all[0].ShortSlug != "qcise" {
		t.Fatalf("%+v", all)
	}
}

// The reads take qits-projects' roles; the writes are qits:system's, the
// short slug also qits:admin's.
func TestWhoMayDoWhat(t *testing.T) {
	k := start(t)
	k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusCreated)
	ci := k.env.Idp.Mint(t, []string{"qits:ci-run"}, nil)
	byName := "/githost/api/projects/qits/repositories/ci"
	for _, c := range []struct {
		method, path, bearer, body string
		want                       int
	}{
		{"GET", base + repoA, "", "", http.StatusUnauthorized},
		{"GET", base + repoA, ci, "", http.StatusForbidden},
		{"GET", "/githost/api/repository-records", ci, "", http.StatusForbidden},
		{"GET", "/githost/api/projects/qits/repositories", ci, "", http.StatusForbidden},
		{"GET", byName, k.admin, "", http.StatusForbidden},
		{"GET", byName, k.desk, "", http.StatusForbidden},
		{"GET", byName, k.agent, "", http.StatusOK},
		{"PUT", base + repoA, k.admin, rowA, http.StatusForbidden},
		{"PUT", base + repoA, k.agent, rowA, http.StatusForbidden},
		{"DELETE", base + repoA, k.admin, "", http.StatusForbidden},
		{"PUT", base + repoA + "/short-slug", k.agent, `{"shortSlug":"qcis"}`, http.StatusForbidden},
		{"PUT", base + repoA + "/short-slug", k.desk, `{"shortSlug":"qcis"}`, http.StatusForbidden},
	} {
		k.call(t, c.method, c.path, c.bearer, c.body, c.want)
	}
}

// noProjects is a qits-projects with no project; down makes it unreachable.
type noProjects struct{ down bool }

func (n *noProjects) Projects(context.Context) ([]follow.Project, error) {
	if n.down {
		return nil, errors.New("connection refused")
	}
	return nil, nil
}

func (n *noProjects) Repositories(context.Context, string) ([]follow.Entry, error) { return nil, nil }

// The follow's state: off, then when its last reconcile went through and
// what the last attempt's error was.
func TestTheFollowsState(t *testing.T) {
	k := start(t)
	const path = "/githost/api/repository-follow"
	k.call(t, "GET", path, "", "", http.StatusUnauthorized)
	type state struct {
		Enabled       bool
		LastSuccessAt *string
		LastAttemptAt *string
		LastError     *string
		Last          *follow.Counts
	}
	read := func(bearer string) state {
		var v state
		if err := json.Unmarshal([]byte(k.call(t, "GET", path, bearer, "", http.StatusOK)), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := read(k.agent); v.Enabled || v.LastSuccessAt != nil || v.LastAttemptAt != nil || v.LastError != nil || v.Last != nil {
		t.Fatalf("off: %+v", v)
	}
	src := &noProjects{}
	f := &follow.Follower{Source: src, Rows: &repositories.Rows{DB: k.env.Deps.DB}}
	k.env.Deps.Follow = f
	if _, err := f.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	v := read(k.desk)
	if !v.Enabled || v.LastSuccessAt == nil || v.LastAttemptAt == nil || v.LastError != nil || v.Last == nil {
		t.Fatalf("after a reconcile: %+v", v)
	}
	src.down = true
	if _, err := f.Reconcile(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if w := read(k.system); w.LastError == nil || *w.LastSuccessAt != *v.LastSuccessAt || w.Last == nil {
		t.Fatalf("after a failure: %+v", w)
	}
}
