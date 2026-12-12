package catalog_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/catalog"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

type created struct {
	Repository  repositories.Repository
	ProjectID   string
	WrapperPath string
}

// A create seeds a bare with the template, writes the row with a short slug
// and mounts it in the wrapper in one commit, pinned to the seed.
func TestCreateSeedsMountsAndListsTheRepository(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.env.Bus.Take()
	before := k.gitmodules(t)
	got := decode[created](t, k.call(t, "POST", base, k.agent,
		`{"name":" qits-release-service ","component":"qits-release","archetype":"SERVICE"}`, http.StatusOK))
	r := got.Repository
	if got.ProjectID != project || got.WrapperPath != "components/qits-release/qits-release-service" || *r.Name != "qits-release-service" ||
		*r.ShortSlug != "qrels" || *r.Archetype != "SERVICE" || *r.Component != "qits-release" || *r.MainBranch != "main" ||
		*r.BackupURL != "https://forge.test/org/qits-release-service.git" || r.ProjectID != project ||
		*r.CloneURL != "https://githost.example.test/git/qits/qits-release-service" {
		t.Fatalf("%+v", got)
	}
	seed := k.tip(t, r.ID)
	if k.subject(t, r.ID) != wrapper.SeedMessage {
		t.Fatal(k.subject(t, r.ID))
	}
	want := before + "[submodule \"qits-release-service\"]\n\tpath = components/qits-release/qits-release-service\n" +
		"\turl = ../qits-release-service.git\n\tbranch = main\n\tignore = all\n\tupdate = merge\n"
	if got := k.gitmodules(t); got != want {
		t.Fatalf("%q", got)
	}
	if k.gitlink(t, got.WrapperPath) != seed || k.subject(t, wrapperID) != "chore(platform): add components/qits-release/qits-release-service to the project" {
		t.Fatal("the wrapper commit")
	}
	evs := k.env.Bus.Take()
	if len(evs) != 2 || evs[0].Name != events.PublishCommit || evs[1].Name != events.PublishCommit {
		t.Fatalf("%+v", evs)
	}

	// Without a component, the name is the component; a second repository
	// of the same component and role gets the next free short slug.
	other := decode[created](t, k.call(t, "POST", base, k.admin, `{"name":"qits-release-goservice","component":"qits-release"}`, http.StatusOK))
	if *other.Repository.ShortSlug == "qrels" || other.Repository.Archetype != nil {
		t.Fatalf("%+v", other.Repository)
	}
	lone := decode[created](t, k.call(t, "POST", base, k.deskAdmin, `{"name":"qits-docs-app","component":" "}`, http.StatusOK))
	if lone.WrapperPath != "components/qits-docs-app/qits-docs-app" {
		t.Fatal(lone.WrapperPath)
	}
	k.call(t, "POST", "/githost/api/projects/"+slug+"/repositories", k.desk, `{"name":"qits-desk-service"}`, http.StatusOK)

	// The list names every row declared, with the wrapper's catalog.
	type list struct {
		Repositories []repositories.Repository
		Entries      []struct {
			Repository repositories.Repository
			Declared   bool
		}
		Wrapper *wrapper.View
	}
	l := decode[list](t, k.call(t, "GET", base, k.agent, "", http.StatusOK))
	if len(l.Repositories) != 6 || len(l.Entries) != 6 || l.Wrapper == nil || len(l.Wrapper.Entries) != 5 || l.Wrapper.RepositoryID != wrapperID {
		t.Fatalf("%+v", l)
	}
	for _, e := range l.Entries {
		if !e.Declared {
			t.Fatalf("not declared: %+v", e.Repository)
		}
	}
}

func TestCreateRefusals(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.row(t, "undeclared", "qits-old-service", ptr("SERVICE"))
	big := `{"name":"` + strings.Repeat("a", 70<<10) + `"}`
	for _, c := range []struct {
		body, code string
		status     int
	}{
		{`[]`, "bad-request", 400},
		{`{`, "bad-request", 400},
		{big, "bad-request", 400},
		{`{"url":"https://forge.test/x.git","name":"x"}`, "bad-request", 400},
		{`{}`, "bad-request", 400},
		{`{"name":"--upload-pack=x"}`, "bad-request", 400},
		{`{"name":"x","component":"../x"}`, "bad-request", 400},
		{`{"name":"x","archetype":"PROJECT"}`, "bad-request", 400},
		{`{"name":"x","archetype":"FORK"}`, "bad-request", 400},
		{`{"name":"x","archetype":"WIDGET"}`, "bad-request", 400},
		{`{"name":"qits-ci-service","component":"elsewhere"}`, "wrapper-entry-taken", 409},
		{`{"name":"qits-ci-frontend","component":"qits-ci-service"}`, "", 200},
		{`{"name":"qits-old-service"}`, "name-taken", 409},
	} {
		raw := k.call(t, "POST", base, k.admin, c.body, c.status)
		if c.code != "" && !strings.Contains(raw, `"error":"`+c.code+`"`) {
			t.Fatalf("%.80s: %s", c.body, raw)
		}
	}
	k.refused(t, "POST", "/githost/api/projects/nobody/repositories", k.admin, `{"name":"x"}`, 404, "no-such-project")
	k.refused(t, "POST", base, k.outside, `{"name":"x"}`, 403, "forbidden")
	k.call(t, "POST", base, k.system, `{"name":"x"}`, 200)
	for _, who := range []string{k.env.Idp.Mint(t, []string{"qits:desk"}, nil), k.env.Idp.Mint(t, []string{"qits:ci-run"}, nil)} {
		k.call(t, "POST", base, who, `{"name":"y"}`, 403)
	}
	k.call(t, "POST", base, "", `{"name":"y"}`, 401)

	// A path another entry mounts.
	k.setGitmodules(t, ciGitmodules+"[submodule \"stray\"]\n\tpath = components/z/z\n")
	k.refused(t, "POST", base, k.admin, `{"name":"z","component":"z"}`, 409, "wrapper-entry-taken")
	// A .gitmodules that does not parse.
	k.setGitmodules(t, "[submodule \"a\"\n")
	k.refused(t, "POST", base, k.admin, `{"name":"y"}`, 422, "malformed-gitmodules")
}

func TestCreateNeedsAWrapper(t *testing.T) {
	k := start(t, options{})
	k.row(t, ciID, "qits-ci-service", ptr("SERVICE"))
	k.refused(t, "POST", base, k.admin, `{"name":"y"}`, 400, "bad-request")
	// A wrapper row whose bare is not on this host is no wrapper either.
	k.row(t, wrapperID, "qits-qits", ptr("PROJECT"))
	k.refused(t, "POST", base, k.admin, `{"name":"y"}`, 400, "bad-request")
	k.refused(t, "POST", base+"/reconcile", k.admin, ``, 400, "bad-request")
}

type refuser struct{ asked []string }

func (r *refuser) Admit(_ context.Context, _, url, name string) error {
	r.asked = append(r.asked, url+" "+name)
	return errors.New("the backup twin " + url + " does not answer")
}

// The backup twin the wrapper implies must admit the create.
func TestCreateAsksTheBackupTwin(t *testing.T) {
	twins := &refuser{}
	k := start(t, options{twins: twins})
	k.fixture(t)
	raw := k.refused(t, "POST", base, k.admin, `{"name":"y"}`, 400, "backup-twin-refused")
	if len(twins.asked) != 1 || twins.asked[0] != "https://forge.test/org/y.git y" || !strings.Contains(raw, "does not answer") {
		t.Fatalf("%v %s", twins.asked, raw)
	}
	// A wrapper with no forge has no twin to ask.
	if _, err := k.env.Deps.DB.Exec(context.Background(), "update repository set backup_url = null where id = $1", wrapperID); err != nil {
		t.Fatal(err)
	}
	r := decode[created](t, k.call(t, "POST", base, k.admin, `{"name":"y"}`, http.StatusOK)).Repository
	if r.BackupURL != nil || len(twins.asked) != 1 {
		t.Fatalf("%+v", r)
	}
}

// A wrapper commit that does not go through leaves no bare and no row.
func TestAFailedCreateLeavesNothing(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	before := k.tip(t, wrapperID)
	unlock := k.lock(t)
	k.call(t, "POST", base, k.admin, `{"name":"y"}`, http.StatusInternalServerError)
	unlock()
	if k.tip(t, wrapperID) != before {
		t.Fatal("the wrapper moved")
	}
	ids, _ := k.env.Deps.Repos.List()
	all, _ := k.rows().List(context.Background())
	if len(ids) != 2 || len(all) != 2 {
		t.Fatalf("%v %d rows", ids, len(all))
	}
	if _, ok, _ := k.env.Deps.Names.Resolve(context.Background(), project, "y"); ok {
		t.Fatal("the name stayed")
	}
	// Once the wrapper takes commits again, the name is free.
	k.call(t, "POST", base, k.admin, `{"name":"y"}`, http.StatusOK)
}

// A wrapper with no commit on its main has nothing to commit onto.
func TestCreateOnAnEmptyWrapper(t *testing.T) {
	k := start(t, options{})
	if _, err := k.env.Deps.Repos.Create(context.Background(), wrapperID, "main"); err != nil {
		t.Fatal(err)
	}
	k.row(t, wrapperID, "qits-qits", ptr("PROJECT"))
	k.refused(t, "POST", base, k.admin, `{"name":"y"}`, 409, "wrapper-without-branch")
	ids, _ := k.env.Deps.Repos.List()
	if len(ids) != 1 {
		t.Fatal(ids)
	}
}

// While the follow runs, qits-projects writes the rows: every write here is
// a 409 and changes nothing.
func TestTheFollowSwitchesTheWritesOff(t *testing.T) {
	k := start(t, options{follow: true})
	k.fixture(t)
	tip := k.tip(t, wrapperID)
	for _, c := range [][3]string{
		{"POST", base, `{"name":"y"}`},
		{"POST", base + "/adopt", `{"repositoryId":"a1","name":"a"}`},
		{"POST", base + "/reconcile", ``},
		{"PATCH", "/githost/api/repositories/" + ciID, `{"name":"b"}`},
		{"PUT", "/githost/api/repositories/" + ciID + "/main-branch", `{"branch":"main"}`},
		{"DELETE", "/githost/api/repositories/" + ciID + "?removeFromWrapper=true", ``},
		{"DELETE", "/githost/api/repositories/" + ciID + "/branches?branch=main", ``},
		{"POST", "/githost/api/projects/" + project + "/agent-config-repository", ``},
		{"POST", "/githost/api/projects/0190a5b0-0000-7000-8000-0000000000bb/wrapper-repository", `{"slug":"shop"}`},
		{"DELETE", base, `{"confirm":"qits"}`},
	} {
		raw := k.refused(t, c[0], c[1], k.system, c[2], http.StatusConflict, "githost-follows")
		if !strings.Contains(raw, catalog.FollowsDetail) {
			t.Fatal(raw)
		}
	}
	if k.tip(t, wrapperID) != tip || *k.get(t, ciID).Name != "qits-ci-service" {
		t.Fatal("something changed")
	}
}

// A database that cannot answer is a 500, and a create it fails leaves
// nothing behind.
func TestCreateDatabaseFaults(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	for _, broken := range []string{"from project", "from repository r", "repository_name where project_id", "begin"} {
		k.db.broken.Store(broken)
		k.call(t, "POST", base, k.admin, `{"name":"y"}`, http.StatusInternalServerError)
	}
	k.db.broken.Store("")
	ids, _ := k.env.Deps.Repos.List()
	if len(ids) != 2 {
		t.Fatal(ids)
	}
}

// Register asks the forge's twin check: with backups off it admits every
// twin; on, it asks the forge, and a twin this host does not push to (the
// tests reach forges over http only) is refused.
func TestRegisterAsksTheForge(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Routes: []server.Routes{catalog.Register}})
	k := &kit{env: env}
	k.fixture(t)
	k.call(t, "POST", base, env.Idp.Mint(t, []string{"qits:admin"}, nil), `{"name":"y"}`, http.StatusOK)

	on := testkit.Start(t, testkit.Options{Routes: []server.Routes{catalog.Register}, Config: func(c *config.Config) { c.Backup.Enabled = true }})
	k = &kit{env: on}
	k.fixture(t)
	raw := k.refused(t, "POST", base, on.Idp.Mint(t, []string{"qits:admin"}, nil), `{"name":"y"}`, 400, "backup-twin-refused")
	if !strings.Contains(raw, "not one this host pushes to") {
		t.Fatal(raw)
	}
}

// Every path that stores a backup url asks the twin check first: a refusal
// stores nothing, as a SKIPPED reconcile line or a 400 from adopt.
func TestEveryBackupURLAsksTheBackupTwin(t *testing.T) {
	ctx := context.Background()
	twins := &refuser{}
	k := start(t, options{twins: twins})
	k.fixture(t)
	k.bare(t, "y1", map[string]string{"x": "x\n"})
	if _, _, err := k.env.Deps.Names.Apply(ctx, "y1", project, slug, []string{"qits-y-service"}, 5); err != nil {
		t.Fatal(err)
	}
	k.setGitmodules(t, ciGitmodules+"[submodule \"qits-y-service\"]\n\tpath = components/qits-y/qits-y-service\n\turl = ../qits-y-service.git\n")
	lines := byPath(t, k.reconcile(t))
	for path, url := range map[string]string{ciPath: "https://forge.test/org/qits-ci-service.git", "components/qits-y/qits-y-service": "https://forge.test/org/qits-y-service.git"} {
		if l := lines[path]; l.Outcome != "SKIPPED" || !strings.Contains(val(l.Warning), "("+url+") was refused") || !strings.Contains(val(l.Warning), "does not answer") {
			t.Errorf("%s: %+v %s", path, l, val(l.Warning))
		}
	}
	if r := k.get(t, ciID); r.BackupURL != nil || r.Component != nil {
		t.Fatalf("ci row %+v", r)
	}
	if _, err := k.rows().Get(ctx, "y1"); err == nil {
		t.Fatal("y1 got a row")
	}
	if _, undeclared := lines["undeclared qits-ci-service"]; undeclared {
		t.Fatalf("%+v", lines)
	}
	// Adopt asks too; with no url there is nothing to ask.
	k.bare(t, "a1", map[string]string{"x": "x\n"})
	raw := k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a1","name":"qits-a","url":"../qits-a.git"}`, 400, "backup-url-refused")
	if !strings.Contains(raw, "does not answer") {
		t.Fatal(raw)
	}
	if _, err := k.rows().Get(ctx, "a1"); err == nil {
		t.Fatal("a1 got a row")
	}
	asked := len(twins.asked)
	k.call(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a1","name":"qits-a"}`, http.StatusOK)
	if len(twins.asked) != asked || asked != 3 || twins.asked[2] != "https://forge.test/org/qits-a.git qits-a" {
		t.Fatalf("%v", twins.asked)
	}
	// Create still refuses as before.
	k.refused(t, "POST", base, k.admin, `{"name":"z"}`, 400, "backup-twin-refused")
}
