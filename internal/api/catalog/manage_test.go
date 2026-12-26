package catalog_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/catalog"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

const repoBase = "/githost/api/repositories/"

// Without a wrapper forge to compare with, adopt stores no backup url.
func TestAdoptBackupURLWithoutAForge(t *testing.T) {
	ctx := context.Background()
	k := start(t, options{})
	k.row(t, ciID, "qits-ci-service", ptr("SERVICE"))
	k.bare(t, "a1", map[string]string{"x": "x\n"})
	for _, u := range []string{"https://forge.test/org/x.git", "../x.git"} {
		raw := k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a1","name":"x","url":"`+u+`"}`, 400, "backup-url-refused")
		if !strings.Contains(raw, "no backup url") {
			t.Fatal(raw)
		}
	}
	k.wrapperWith(t, ciGitmodules, nil)
	if _, err := k.env.Deps.DB.Exec(ctx, "update repository set backup_url = 'https://githost.test/git/qits/qits-qits' where id = $1", wrapperID); err != nil {
		t.Fatal(err)
	}
	if raw := k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a1","name":"x","url":"../x.git"}`, 400, "backup-url-refused"); !strings.Contains(raw, "own git host") {
		t.Fatal(raw)
	}
	k.db.broken.Store("from repository r")
	k.call(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a1","name":"x","url":"../x.git"}`, 500)
	k.db.broken.Store("")
}

func TestAdopt(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.bare(t, "a1", map[string]string{"x": "x\n"})
	type adopted struct {
		Repository repositories.Repository
	}
	got := decode[adopted](t, k.call(t, "POST", "/githost/api/projects/"+slug+"/repositories/adopt", k.system,
		`{"repositoryId":"a1","name":"qits-a-service","url":" https://forge.test/org/qits-a-service.git ","archetype":"SERVICE"}`, http.StatusOK))
	r := got.Repository
	if r.ProjectID != project || r.ID != "a1" || *r.Name != "qits-a-service" || *r.MainBranch != "main" ||
		*r.BackupURL != "https://forge.test/org/qits-a-service.git" || *r.Archetype != "SERVICE" || r.ShortSlug == nil {
		t.Fatalf("%+v", got)
	}
	// Adopting it again answers the row as it is.
	again := decode[adopted](t, k.call(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a1","name":"other"}`, http.StatusOK))
	if *again.Repository.Name != "qits-a-service" {
		t.Fatalf("%+v", again)
	}
	k.bare(t, "a2", map[string]string{"x": "x\n"})
	k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a2","name":"qits-ci-service"}`, 409, "name-taken")
	k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a3","name":"x"}`, 404, "no-such-repository")
	k.refused(t, "POST", "/githost/api/projects/nobody/repositories/adopt", k.system, `{"repositoryId":"a2","name":"x"}`, 404, "no-such-project")
	for _, body := range []string{`{"name":"x"}`, `{"repositoryId":"../x","name":"x"}`, `{"repositoryId":"a2"}`, `{"repositoryId":"a2","name":"-x"}`,
		`{"repositoryId":"a2","name":"x","url":"-u"}`, `{"repositoryId":"a2","name":"x","archetype":"WIDGET"}`, `{`} {
		k.refused(t, "POST", base+"/adopt", k.system, body, 400, "bad-request")
	}
	for _, who := range []string{k.admin, k.agent, k.desk} {
		k.call(t, "POST", base+"/adopt", who, `{"repositoryId":"a2","name":"x"}`, 403)
	}
	// A url off the wrapper's forge is refused; a relative one is folded.
	for _, u := range []string{"https://evil.test/org/x.git", "https://forge.test.evil.test/org/x.git", "https://forge.test:8443/org/x.git",
		"http://forge.test/org/x.git", "file:///srv/x.git", "/srv/x.git", "forge.test:org/x.git", "https://u:p@forge.test/org/x.git",
		"https://forge.test/org/x.git?a", "https://forge.test/org/x.git#a", "https://forge.test/org/%2e%2e/x.git", "../../x.git"} {
		k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a2","name":"x","url":"`+u+`"}`, 400, "backup-url-refused")
	}
	k.bare(t, "a5", map[string]string{"x": "x\n"})
	r5 := decode[adopted](t, k.call(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a5","name":"qits-five","url":"../qits-five.git"}`, http.StatusOK)).Repository
	if val(r5.BackupURL) != "https://forge.test/org/qits-five.git" {
		t.Fatalf("%+v", r5)
	}
	// A blank url is no backup url.
	r2 := decode[adopted](t, k.call(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a2","name":"x","url":" "}`, http.StatusOK)).Repository
	if r2.BackupURL != nil {
		t.Fatalf("%+v", r2)
	}
	// The database down.
	k.bare(t, "a4", map[string]string{"x": "x\n"})
	for _, broken := range []string{"from repository r", "begin"} {
		k.db.broken.Store(broken)
		k.call(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a4","name":"y"}`, 500)
	}
	k.db.broken.Store("")
}

type renamed struct {
	Repository   repositories.Repository
	PreviousName *string
	Changed      bool
}

// A rename moves the row's name, the wrapper's entry and its gitlink in one
// commit, and publishes RepositoryRenamed as qits-projects does.
func TestRenameMovesTheEntryAndAnnouncesIt(t *testing.T) {
	k := start(t, options{})
	ciHead := k.fixture(t)
	k.env.Bus.Take()
	got := decode[renamed](t, k.call(t, "PATCH", repoBase+ciID, k.desk, `{"name":" qits-ci-goservice "}`, http.StatusOK))
	if *got.Repository.Name != "qits-ci-goservice" || *got.PreviousName != "qits-ci-service" || !got.Changed ||
		!slices.Equal(got.Repository.Names, []string{"qits-ci-goservice"}) {
		t.Fatalf("%+v", got)
	}
	entries, _ := wrapper.Parse(k.gitmodules(t))
	if len(entries) != 1 || entries[0] != (wrapper.Entry{Name: "qits-ci-goservice", Path: "components/qits-ci/qits-ci-goservice", URL: "../qits-ci-goservice.git", Branch: "main"}) {
		t.Fatalf("%+v", entries)
	}
	if k.gitlink(t, "components/qits-ci/qits-ci-goservice") != ciHead || k.gitlink(t, ciPath) != "" ||
		k.subject(t, wrapperID) != "chore(platform): rename "+ciPath+" to components/qits-ci/qits-ci-goservice in the project" {
		t.Fatal("the wrapper commit")
	}
	evs := k.env.Bus.Take()
	var payload map[string]any
	for _, e := range evs {
		if e.Name == catalog.RenamedEvent {
			raw, _ := json.Marshal(e.Payload)
			_ = json.Unmarshal(raw, &payload)
		}
	}
	if payload["projectId"] != slug || payload["repositoryId"] != ciID || payload["oldName"] != "qits-ci-service" ||
		payload["newName"] != "qits-ci-goservice" || !strings.HasSuffix(payload["renamedAt"].(string), "Z") || len(payload) != 5 {
		t.Fatalf("%+v", evs)
	}
	// The same name again changes nothing and announces nothing.
	same := decode[renamed](t, k.call(t, "PATCH", repoBase+ciID, k.admin, `{"name":"qits-ci-goservice"}`, http.StatusOK))
	if same.Changed || len(k.env.Bus.Take()) != 0 {
		t.Fatalf("%+v", same)
	}
}

func TestRenameRefusals(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.row(t, "b1", "qits-b-service", ptr("SERVICE"))
	k.refused(t, "PATCH", repoBase+ciID, k.admin, `{"name":"qits-b-service"}`, 409, "name-taken")
	k.refused(t, "PATCH", repoBase+wrapperID, k.admin, `{"name":"qits-root"}`, 400, "bad-request")
	for _, body := range []string{`{}`, `{"name":"--force"}`, `{"name":"a/b"}`, `[`} {
		k.refused(t, "PATCH", repoBase+ciID, k.admin, body, 400, "bad-request")
	}
	k.refused(t, "PATCH", repoBase+"nothing", k.admin, `{"name":"x"}`, 404, "no-such-repository")
	k.refused(t, "PATCH", repoBase+"..x", k.admin, `{"name":"x"}`, 400, "bad-request")
	k.refused(t, "PATCH", repoBase+ciID, k.outside, `{"name":"x"}`, 403, "forbidden")
	k.call(t, "PATCH", repoBase+ciID, k.agent, `{"name":"x"}`, 403)
	// Another entry already holds the name the entry would take.
	k.setGitmodules(t, ciGitmodules+"[submodule \"qits-c-service\"]\n\tpath = components/qits-c/qits-c-service\n")
	k.refused(t, "PATCH", repoBase+ciID, k.admin, `{"name":"qits-c-service"}`, 409, "wrapper-entry-taken")
	// A wrapper entry whose path this host does not write.
	k.setGitmodules(t, "[submodule \"qits-ci-service\"]\n\tpath = components/qits-ci/../qits-ci-service\n")
	k.refused(t, "PATCH", repoBase+ciID, k.admin, `{"name":"x"}`, 422, "malformed-gitmodules")
	k.setGitmodules(t, "[submodule \"qits-ci-service\"\n")
	k.refused(t, "PATCH", repoBase+ciID, k.admin, `{"name":"x"}`, 422, "malformed-gitmodules")
	if *k.get(t, ciID).Name != "qits-ci-service" {
		t.Fatal("renamed after all")
	}
}

// A wrapper commit that fails puts the names back.
func TestAFailedRenameKeepsTheNames(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	unlock := k.lock(t)
	k.call(t, "PATCH", repoBase+ciID, k.admin, `{"name":"x"}`, 500)
	unlock()
	if r := k.get(t, ciID); *r.Name != "qits-ci-service" || !slices.Equal(r.Names, []string{"qits-ci-service"}) {
		t.Fatalf("%+v", r)
	}
	k.env.Bus.Take()
	// An undeclared repository is renamed without a wrapper commit.
	k.row(t, "u1", "qits-old-service", ptr("SERVICE"))
	tip := k.tip(t, wrapperID)
	k.call(t, "PATCH", repoBase+"u1", k.admin, `{"name":"qits-older-service"}`, 200)
	if k.tip(t, wrapperID) != tip {
		t.Fatal("the wrapper moved")
	}
	// The database down.
	for _, broken := range []string{"from repository r", "begin"} {
		k.db.broken.Store(broken)
		k.call(t, "PATCH", repoBase+ciID, k.admin, `{"name":"y"}`, 500)
	}
	k.db.broken.Store("")
	// The project gone from this host.
	if _, err := k.env.Deps.DB.Exec(context.Background(), "delete from project"); err != nil {
		t.Fatal(err)
	}
	k.refused(t, "PATCH", repoBase+"u1", k.admin, `{"name":"y"}`, 404, "no-such-project")
}

// A main branch switch moves the row and the bare's HEAD together, which
// the push seatbelt protects (gitHandler.push reads HEAD), and goes only to
// content the current main already holds (qits-5132).
func TestMainBranch(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	r := k.repo(t, ciID)
	before := k.tip(t, ciID)
	k.commitOn(t, ciID, map[string]string{"y": "y\n"}, nil)
	tip := k.tip(t, ciID)
	testkit.SetRef(t, r, "refs/heads/trunk", tip)
	type one struct{ Repository repositories.Repository }
	state := func(wantRow, wantHead string) {
		t.Helper()
		got, err := k.rows().Get(context.Background(), ciID)
		if err != nil {
			t.Fatal(err)
		}
		head, err := r.HeadRef(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got.MainBranch == nil || *got.MainBranch != wantRow || head != "refs/heads/"+wantHead {
			t.Fatalf("row %v, HEAD %s; want %s, refs/heads/%s", got.MainBranch, head, wantRow, wantHead)
		}
	}
	state("main", "main")
	got := decode[one](t, k.call(t, "PUT", repoBase+ciID+"/main-branch", k.desk, `{"branch":"trunk"}`, http.StatusOK))
	if *got.Repository.MainBranch != "trunk" {
		t.Fatalf("%+v", got)
	}
	state("trunk", "trunk")
	// Again: a no-op.
	k.call(t, "PUT", repoBase+ciID+"/main-branch", k.desk, `{"branch":"trunk"}`, http.StatusOK)
	state("trunk", "trunk")

	// A branch with a commit main does not have is unreleased content.
	testkit.SetRef(t, r, "refs/heads/feature", testkit.Commit(t, r, tip, testkit.Text(map[string]string{"z": "z\n"}), nil, "feat: unreviewed\n"))
	raw := k.refused(t, "PUT", repoBase+ciID+"/main-branch", k.desk, `{"branch":"feature"}`, 409, "unreleased-content")
	if !strings.Contains(raw, "'feature' holds commits that 'trunk' does not") {
		t.Fatal(raw)
	}
	state("trunk", "trunk")

	k.refused(t, "PUT", repoBase+ciID+"/main-branch", k.admin, `{"branch":"nothing"}`, 400, "unknown-branch")
	for _, body := range []string{`{}`, `{"branch":"-x"}`, `{"branch":"a..b"}`, `]`} {
		k.refused(t, "PUT", repoBase+ciID+"/main-branch", k.admin, body, 400, "bad-request")
	}
	k.refused(t, "PUT", repoBase+ciID+"/main-branch", k.outside, `{"branch":"main"}`, 403, "forbidden")
	k.call(t, "PUT", repoBase+ciID+"/main-branch", k.agent, `{"branch":"main"}`, 403)
	k.row(t, "nobare", "x", nil)
	k.refused(t, "PUT", repoBase+"nobare/main-branch", k.admin, `{"branch":"main"}`, 404, "no-such-repository")

	// A row that cannot be written leaves HEAD where it was.
	k.db.broken.Store("update repository set main_branch")
	k.call(t, "PUT", repoBase+ciID+"/main-branch", k.admin, `{"branch":"main"}`, 500)
	k.db.broken.Store("")
	state("trunk", "trunk")

	// Back to main, whose tip trunk's equals.
	k.call(t, "PUT", repoBase+ciID+"/main-branch", k.admin, `{"branch":"main"}`, http.StatusOK)
	state("main", "main")

	// To an ancestor of main: content a release already merged. From there
	// main itself holds a commit the new main does not.
	testkit.SetRef(t, r, "refs/heads/old", before)
	k.call(t, "PUT", repoBase+ciID+"/main-branch", k.admin, `{"branch":"old"}`, http.StatusOK)
	state("old", "old")
	k.refused(t, "PUT", repoBase+ciID+"/main-branch", k.admin, `{"branch":"main"}`, 409, "unreleased-content")
	state("old", "old")
}

// markArchived marks row id archived in place, as the reconcile does from a
// repository's own configuration, keeping its name.
func (k *kit) markArchived(t *testing.T, id string) {
	t.Helper()
	if _, err := k.env.Deps.DB.Exec(context.Background(), "update repository set archived = true, archived_at = now() where id = $1", id); err != nil {
		t.Fatal(err)
	}
}

// empty makes a bare with no ref at all: a blank or failed create.
func (k *kit) empty(t *testing.T, id string) {
	t.Helper()
	if _, err := k.env.Deps.Repos.Create(context.Background(), id, "main"); err != nil {
		t.Fatal(err)
	}
}

// A repository with history that is not archived is never deleted
// (qits-4315): the refusal comes before the wrapper is read or anything is
// written, and names archive as the way to retire it.
func TestDeleteRefusesHistoryThatWasNotArchived(t *testing.T) {
	k := start(t, options{})
	ciHead := k.fixture(t)
	tip := k.tip(t, wrapperID)
	k.env.Bus.Take()
	for _, q := range []string{"", "?removeFromWrapper=true"} {
		raw := k.refused(t, "DELETE", repoBase+ciID+q, k.admin, "", 409, "archive-first")
		for _, want := range []string{"qits-ci-service has history", "qits repositories archive --repository qits-ci-service", "archived_qits-ci-service"} {
			if !strings.Contains(raw, want) {
				t.Fatalf("%q not in %s", want, raw)
			}
		}
	}
	// A branch alone is history too, and so is a tag alone.
	k.bare(t, "u1", map[string]string{"x": "x\n"})
	k.row(t, "u1", "qits-old-service", ptr("SERVICE"))
	r := k.repo(t, "u1")
	testkit.SetRef(t, r, "refs/tags/v1", k.tip(t, "u1"))
	if _, err := r.Run(context.Background(), nil, "update-ref", "-d", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	k.refused(t, "DELETE", repoBase+"u1", k.system, "", 409, "archive-first")
	if testkit.Repo(t, k.env.Deps.Repos, ciID) == nil || testkit.Repo(t, k.env.Deps.Repos, "u1") == nil || k.tip(t, ciID) != ciHead ||
		k.tip(t, wrapperID) != tip || k.gitlink(t, ciPath) != ciHead || len(k.env.Bus.Take()) != 0 {
		t.Fatal("a refused delete changed something")
	}
	for _, id := range []string{ciID, "u1"} {
		if _, err := k.rows().Get(context.Background(), id); err != nil {
			t.Fatalf("the row %s went: %v", id, err)
		}
	}
	if _, ok, _ := k.env.Deps.Names.Resolve(context.Background(), project, "qits-ci-service"); !ok {
		t.Fatal("the name went")
	}
}

// An archived repository and one with no history delete as before.
func TestDeleteRemovesAnArchivedOrEmptyRepository(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.bare(t, "a1", map[string]string{"x": "x\n"})
	k.row(t, "a1", "qits-retired-service", ptr("SERVICE"))
	k.markArchived(t, "a1")
	k.call(t, "DELETE", repoBase+"a1", k.admin, "", 200)
	k.empty(t, "e1")
	k.row(t, "e1", "qits-blank-service", ptr("SERVICE"))
	k.call(t, "DELETE", repoBase+"e1", k.admin, "", 200)
	for _, id := range []string{"a1", "e1"} {
		if testkit.Repo(t, k.env.Deps.Repos, id) != nil {
			t.Fatalf("the bare %s stayed", id)
		}
		if _, err := k.rows().Get(context.Background(), id); err == nil {
			t.Fatalf("the row %s stayed", id)
		}
	}
}

// A declared repository is deleted only when asked to leave the wrapper too.
func TestDelete(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.markArchived(t, ciID)
	raw := k.refused(t, "DELETE", repoBase+ciID, k.admin, "", 409, "still-declared")
	if !strings.Contains(raw, ciPath) {
		t.Fatal(raw)
	}
	// Nothing but the word true asks for that.
	for _, v := range []string{"", "false", "1", "t", "TRUE", "True", "0", "yes", "%20true", "true%20", "truex"} {
		k.refused(t, "DELETE", repoBase+ciID+"?removeFromWrapper="+v, k.admin, "", 409, "still-declared")
	}
	k.call(t, "DELETE", repoBase+ciID+"?removeFromWrapper=true", k.desk, "", 403)
	k.call(t, "DELETE", repoBase+ciID+"?removeFromWrapper=true", k.agent, "", 403)
	k.env.Bus.Take()
	if body := k.call(t, "DELETE", repoBase+ciID+"?removeFromWrapper=true", k.admin, "", 200); body != `{"success":true}`+"\n" && body != `{"success":true}` {
		t.Fatal(body)
	}
	evs := k.env.Bus.Take()
	var deletedPayload map[string]any
	for _, e := range evs {
		if e.Name == catalog.DeletedEvent {
			raw, _ := json.Marshal(e.Payload)
			_ = json.Unmarshal(raw, &deletedPayload)
		}
	}
	if deletedPayload["projectId"] != slug || deletedPayload["repositoryId"] != ciID ||
		deletedPayload["name"] != "qits-ci-service" || !strings.HasSuffix(deletedPayload["deletedAt"].(string), "Z") || len(deletedPayload) != 4 {
		t.Fatalf("RepositoryDeleted event: %+v (all: %+v)", deletedPayload, evs)
	}
	if testkit.Repo(t, k.env.Deps.Repos, ciID) != nil || k.gitmodules(t) != "" || k.gitlink(t, ciPath) != "" ||
		k.subject(t, wrapperID) != "chore(platform): remove "+ciPath+" from the project" {
		t.Fatal("left something")
	}
	if _, err := k.rows().Get(context.Background(), ciID); err == nil {
		t.Fatal("the row stayed")
	}
	if _, ok, _ := k.env.Deps.Names.Resolve(context.Background(), project, "qits-ci-service"); ok {
		t.Fatal("the name stayed")
	}
	// An undeclared one, and a row without a bare, go without a wrapper commit.
	tip := k.tip(t, wrapperID)
	k.empty(t, "u1")
	k.row(t, "u1", "qits-old-service", ptr("SERVICE"))
	k.call(t, "DELETE", repoBase+"u1", k.system, "", 200)
	k.row(t, "f1", "qits-fork", ptr("FORK"))
	k.call(t, "DELETE", repoBase+"f1", k.admin, "", 200)
	if k.tip(t, wrapperID) != tip {
		t.Fatal("the wrapper moved")
	}
	k.refused(t, "DELETE", repoBase+wrapperID, k.admin, "", 400, "bad-request")
	k.refused(t, "DELETE", repoBase+"nothing", k.admin, "", 404, "no-such-repository")
}

func TestDeleteFaults(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.markArchived(t, ciID)
	k.setGitmodules(t, "[submodule \"qits-ci-service\"]\n\tpath = /qits-ci-service\n")
	k.refused(t, "DELETE", repoBase+ciID+"?removeFromWrapper=true", k.admin, "", 422, "malformed-gitmodules")
	k.setGitmodules(t, ciGitmodules)
	unlock := k.lock(t)
	k.call(t, "DELETE", repoBase+ciID+"?removeFromWrapper=true", k.admin, "", 500)
	unlock()
	if testkit.Repo(t, k.env.Deps.Repos, ciID) == nil {
		t.Fatal("the bare went")
	}
	k.setGitmodules(t, "[x\n")
	k.refused(t, "DELETE", repoBase+ciID, k.admin, "", 422, "malformed-gitmodules")
	k.setGitmodules(t, "")
	for _, broken := range []string{"from repository r", "begin", "delete from repository where"} {
		k.db.broken.Store(broken)
		k.call(t, "DELETE", repoBase+ciID, k.admin, "", 500)
	}
	k.db.broken.Store("")
}

// The platform's delivery desk writes in another project; that project's own
// desk still does, a third one's never (qits-5058).
func TestThePlatformsDeskManagesEveryProject(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	for _, sql := range []string{"update project set slug = 'names'", "insert into project (project_id, slug) values ('platform', 'qits')"} {
		if _, err := k.env.Deps.DB.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	roles := []string{"qits:desk", "qits:desk-admin", "qits:agent"}
	k.refused(t, "PATCH", repoBase+ciID, k.outside, `{"name":"x"}`, 403, "forbidden")
	k.call(t, "PATCH", repoBase+ciID, k.env.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"project": "platform"}), `{"name":"x"}`, 403)
	k.call(t, "PATCH", repoBase+ciID, k.desk, `{"name":"names-a-service"}`, http.StatusOK)
	k.call(t, "PATCH", repoBase+ciID, k.env.Idp.Mint(t, roles, map[string]any{"project": "platform"}), `{"name":"names-b-service"}`, http.StatusOK)
	// A delivery desk's token without a project claim is the platform's too (qits-5426).
	k.refused(t, "PATCH", repoBase+ciID, k.env.Idp.Mint(t, roles, map[string]any{"context_kind": "desk-session"}), `{"name":"x"}`, 403, "forbidden")
	k.call(t, "PATCH", repoBase+ciID, k.env.Idp.Mint(t, roles, map[string]any{"context_kind": "desk-delivery"}), `{"name":"names-c-service"}`, http.StatusOK)
}
