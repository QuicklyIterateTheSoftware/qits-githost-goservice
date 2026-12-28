package catalog_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/catalog"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

const (
	newProject = "0190a5b0-0000-7000-8000-0000000000bb"
	otherID    = "0190a5b0-0000-7000-8000-0000000000cc"
)

func wrapperOf(p string) string { return "/githost/api/projects/" + p + "/wrapper-repository" }

func allOf(p string) string { return "/githost/api/projects/" + p + "/repositories" }

// writeRow writes a row of project p (slug s).
func (k *kit) writeRow(t *testing.T, id, p, s, name, archetype string) {
	t.Helper()
	in := repositories.Input{ProjectID: p, ProjectSlug: s, Name: ptr(name), MainBranch: ptr("main"), Archetype: ptr(archetype), Names: []string{name}, NamesRevision: 1}
	if _, err := k.rows().Upsert(context.Background(), id, in); err != nil {
		t.Fatal(err)
	}
}

// A new project's wrapper: <slug>-<slug>, archetype PROJECT, main holding
// qits-projects' project template (CLAUDE.md a link to AGENTS.md). A second
// call answers the same row with 200.
func TestTheWrapperOfANewProjectIsMade(t *testing.T) {
	k := start(t, options{})
	k.env.Bus.Take()
	made := decode[repositories.Repository](t, k.call(t, "POST", wrapperOf(newProject), k.admin, `{"slug":"shop"}`, http.StatusCreated))
	if *made.Name != "shop-shop" || *made.Archetype != "PROJECT" || *made.MainBranch != "main" ||
		*made.ProjectSlug != "shop" || made.BackupURL != nil || !strings.HasSuffix(*made.CloneURL, "/git/shop/shop-shop") {
		t.Fatalf("%+v", made)
	}
	if row, err := (&repositories.Rows{DB: k.env.Deps.DB}).Get(t.Context(), made.ID); err != nil || row.ProjectID != newProject {
		t.Fatalf("the row is of project %q: %v", row.ProjectID, err)
	}
	if k.subject(t, made.ID) != wrapper.ProjectSeedMessage {
		t.Fatal(k.subject(t, made.ID))
	}
	tree, _ := k.repo(t, made.ID).Run(context.Background(), nil, "ls-tree", "-r", "main")
	if !strings.Contains(string(tree), "120000 blob") || !strings.Contains(string(tree), "\tAGENTS.md\n") || !strings.Contains(string(tree), "\t.qits-config.yml\n") {
		t.Fatalf("%s", tree)
	}
	if evs := k.env.Bus.Take(); len(evs) != 1 {
		t.Fatalf("%+v", evs)
	}
	again := decode[repositories.Repository](t, k.call(t, "POST", wrapperOf(newProject), k.system, `{"slug":"shop"}`, http.StatusOK))
	if again.ID != made.ID {
		t.Fatalf("%+v", again)
	}
}

func TestTheWrapperRefuses(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	for _, bearer := range []string{k.agent, k.desk, k.deskAdmin} {
		k.call(t, "POST", wrapperOf(newProject), bearer, `{"slug":"shop"}`, http.StatusForbidden)
	}
	for _, c := range [][2]string{
		{"-x", `{"slug":"shop"}`},
		{newProject, `{"slug":"shop","upstream":"https://forge.test/org/shop-shop.git"}`},
		{newProject, `{"slug":"-shop"}`},
		{newProject, `{"slug":"` + strings.Repeat("s", 40) + `"}`},
		{newProject, `{}`},
		{newProject, `[]`},
	} {
		k.refused(t, "POST", wrapperOf(c[0]), k.admin, c[1], http.StatusBadRequest, "bad-request")
	}
	// The project is known under another slug; another project with
	// repositories holds the slug.
	k.refused(t, "POST", wrapperOf(project), k.admin, `{"slug":"shop"}`, http.StatusConflict, "slug-mismatch")
	k.refused(t, "POST", wrapperOf(newProject), k.admin, `{"slug":"`+slug+`"}`, http.StatusConflict, "slug-taken")
	// The existing wrapper is answered; a wrapper of another name is not.
	k.call(t, "POST", wrapperOf(project), k.admin, `{"slug":"`+slug+`"}`, http.StatusOK)
	k.writeRow(t, "odd-wrapper", otherID, "odd", "something", "PROJECT")
	k.refused(t, "POST", wrapperOf(otherID), k.admin, `{"slug":"odd"}`, http.StatusConflict, "wrapper-exists")
	// A component already holds <slug>-<slug>.
	const third = "0190a5b0-0000-7000-8000-0000000000dd"
	k.writeRow(t, "squat", third, "sq", "sq-sq", "SERVICE")
	k.refused(t, "POST", wrapperOf(third), k.admin, `{"slug":"sq"}`, http.StatusConflict, "name-taken")
	// A slug whose project has no repository left moves to the new one.
	k.writeRow(t, "gone", "0190a5b0-0000-7000-8000-0000000000ee", "free", "free-x", "SERVICE")
	if err := k.rows().Delete(context.Background(), "gone"); err != nil {
		t.Fatal(err)
	}
	k.call(t, "POST", wrapperOf(newProject), k.admin, `{"slug":"free"}`, http.StatusCreated)
	// The database down.
	k.db.broken.Store("from project")
	k.call(t, "POST", wrapperOf("0190a5b0-0000-7000-8000-0000000000ff"), k.admin, `{"slug":"down"}`, http.StatusInternalServerError)
	k.db.broken.Store("")
}

type deleted struct{ Repositories []string }

// Deleting a project's repositories removes every bare, name and row of it,
// the wrapper last, and touches no other project's.
func TestAProjectsRepositoriesAreDeleted(t *testing.T) {
	ctx := context.Background()
	k := start(t, options{})
	k.fixture(t)
	// Another project with a wrapper and a repository of the same name.
	k.bare(t, "other-w", map[string]string{"a": "a\n"})
	k.writeRow(t, "other-w", otherID, "other", "other-other", "PROJECT")
	k.bare(t, "other-ci", map[string]string{"a": "a\n"})
	k.writeRow(t, "other-ci", otherID, "other", "qits-ci-service", "SERVICE")

	for _, bearer := range []string{k.agent, k.desk, k.deskAdmin} {
		k.call(t, "DELETE", allOf(project), bearer, `{"confirm":"qits"}`, http.StatusForbidden)
	}
	k.refused(t, "DELETE", allOf("nobody"), k.admin, `{"confirm":"nobody"}`, http.StatusNotFound, "no-such-project")
	for _, body := range []string{`{}`, `{"confirm":"other"}`, `{"confirm":"QITS"}`} {
		k.refused(t, "DELETE", allOf(project), k.admin, body, http.StatusBadRequest, "confirmation-mismatch")
	}
	k.refused(t, "DELETE", allOf(project), k.admin, ``, http.StatusBadRequest, "bad-request")

	got := decode[deleted](t, k.call(t, "DELETE", allOf(slug), k.admin, `{"confirm":"qits"}`, http.StatusOK))
	if !slices.Equal(got.Repositories, []string{"qits-ci-service", "qits-qits"}) {
		t.Fatalf("%+v", got)
	}
	for _, id := range []string{ciID, wrapperID} {
		if testkit.Repo(t, k.env.Deps.Repos, id) != nil {
			t.Fatalf("%s still on disk", id)
		}
		if _, err := k.rows().Get(ctx, id); err == nil {
			t.Fatalf("%s still has a row", id)
		}
	}
	if _, held, _ := k.env.Deps.Names.Resolve(ctx, project, "qits-ci-service"); held {
		t.Fatal("the name is still held")
	}
	for _, id := range []string{"other-w", "other-ci"} {
		if testkit.Repo(t, k.env.Deps.Repos, id) == nil {
			t.Fatalf("%s is gone", id)
		}
		if _, err := k.rows().Get(ctx, id); err != nil {
			t.Fatalf("%s lost its row", id)
		}
	}
	if id, held, _ := k.env.Deps.Names.Resolve(ctx, otherID, "qits-ci-service"); !held || id != "other-ci" {
		t.Fatal("the other project's name moved")
	}
	// Nothing left: an empty answer.
	got = decode[deleted](t, k.call(t, "DELETE", allOf(project), k.system, `{"confirm":"qits"}`, http.StatusOK))
	if len(got.Repositories) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Another project's wrapper declaring one of the repositories, by a url
// that folds to it on a qits git host, keeps the whole project: 409 and
// nothing is deleted. A wrapper whose .gitmodules cannot be read refers to
// nothing.
func TestAProjectStillReferencedIsKept(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.bare(t, "broken-w", map[string]string{wrapper.GitmodulesPath: "[submodule \"x\"\n"})
	k.writeRow(t, "broken-w", "0190a5b0-0000-7000-8000-0000000000ef", "broken", "broken-broken", "PROJECT")
	k.writeRow(t, "bare-less-w", "0190a5b0-0000-7000-8000-0000000000ed", "bareless", "bareless-bareless", "PROJECT")
	for _, u := range []string{"../../qits/qits-ci-service.git", "https://githost.example.test/git/" + ciID + ".git", "../../qits/qits-qits/"} {
		k.bare(t, "other-w", map[string]string{wrapper.GitmodulesPath: "[submodule \"borrowed\"]\n\tpath = components/b/borrowed\n\turl = " + u + "\n"})
		k.writeRow(t, "other-w", otherID, "other", "other-other", "PROJECT")
		raw := k.refused(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusConflict, "still-referenced")
		if !strings.Contains(raw, "other-other") {
			t.Fatal(raw)
		}
		if _, err := k.env.Deps.Repos.Delete("other-w"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{ciID, wrapperID} {
		if testkit.Repo(t, k.env.Deps.Repos, id) == nil {
			t.Fatalf("%s deleted", id)
		}
	}
	// A url to another project, or off the host, refers to none of them.
	k.bare(t, "other-w", map[string]string{wrapper.GitmodulesPath: "[submodule \"own\"]\n\tpath = components/o/own\n\turl = ../own.git\n" +
		"[submodule \"far\"]\n\tpath = components/f/far\n\turl = https://forge.test/qits/qits-ci-service.git\n"})
	got := decode[deleted](t, k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusOK))
	if len(got.Repositories) != 2 {
		t.Fatalf("%+v", got)
	}
}

// Faults: the database failing is a 500.
func TestAProjectDeleteFails(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.db.broken.Store("where r.project_id = $1")
	k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusInternalServerError)
	k.db.broken.Store("order by r.project_id")
	k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusInternalServerError)
	k.db.broken.Store("begin")
	k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusInternalServerError)
	k.db.broken.Store("")
	// A delete cut short is finished by the next one.
	if got := decode[deleted](t, k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusOK)); len(got.Repositories) != 2 {
		t.Fatalf("%+v", got)
	}
}

// deletedEvents takes the RepositoryDeleted payloads published since the last
// Take, by repository id, and the ids in their order.
func (k *kit) deletedEvents(t *testing.T) (map[string]map[string]any, []string) {
	t.Helper()
	byID, order := map[string]map[string]any{}, []string{}
	for _, e := range k.env.Bus.Take() {
		if e.Name != catalog.DeletedEvent {
			t.Fatalf("published %s", e.Name)
		}
		raw, err := json.Marshal(e.Payload)
		if err != nil {
			t.Fatal(err)
		}
		var p map[string]any
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		id, _ := p["repositoryId"].(string)
		if at, _ := p["deletedAt"].(string); !strings.HasSuffix(at, "Z") {
			t.Fatalf("deletedAt of %s: %q", id, at)
		}
		delete(p, "deletedAt")
		byID[id], order = p, append(order, id)
	}
	return byID, order
}

// A project's delete announces each repository, an archived one, one without
// a bare and the wrapper (last) among them, with the fields a repository's
// own delete gives (qits-5139). A project with none left announces nothing.
func TestAProjectsDeleteAnnouncesEachRepository(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	fill := func() {
		k.bare(t, "a1", map[string]string{"x": "x\n"})
		k.row(t, "a1", "archived_qits-old-service", ptr("SERVICE"))
		k.markArchived(t, "a1")
		k.row(t, "b1", "qits-bare-less", ptr("SERVICE"))
	}
	fill()
	k.env.Bus.Take()
	k.call(t, "DELETE", repoBase+"a1", k.admin, "", http.StatusOK)
	k.call(t, "DELETE", repoBase+"b1", k.admin, "", http.StatusOK)
	alone, _ := k.deletedEvents(t)
	if len(alone) != 2 {
		t.Fatalf("deleted alone: %v", alone)
	}

	fill()
	k.env.Bus.Take()
	k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusOK)
	got, order := k.deletedEvents(t)
	want := map[string]map[string]any{
		"a1": alone["a1"], "b1": alone["b1"],
		ciID:      {"projectId": slug, "repositoryId": ciID, "name": "qits-ci-service"},
		wrapperID: {"projectId": slug, "repositoryId": wrapperID, "name": "qits-qits"},
	}
	if !reflect.DeepEqual(got, want) || len(order) != 4 || order[3] != wrapperID {
		t.Fatalf("got  %v (%v)\nwant %v", got, order, want)
	}

	k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusOK)
	if _, order := k.deletedEvents(t); len(order) != 0 {
		t.Fatalf("an empty project announced %v", order)
	}
}

// rowDelete is the database with on in place of each delete of a repository
// row; run is the delete itself.
type rowDelete struct {
	app.DB
	on func(ctx context.Context, id string, run func() (pgconn.CommandTag, error)) (pgconn.CommandTag, error)
}

func (d *rowDelete) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	run := func() (pgconn.CommandTag, error) { return d.DB.Exec(ctx, sql, args...) }
	if !strings.Contains(sql, "name: DeleteRepository ") {
		return run()
	}
	return d.on(ctx, args[0].(string), run)
}

// A project's delete that breaks off has announced what it deleted and
// nothing else, and the next one announces the rest: each repository once.
func TestAProjectDeleteCutShortAnnouncesOnce(t *testing.T) {
	const all = `{"confirm":"qits"}`
	for name, cut := range map[string]func(t *testing.T, k *kit){
		"the database fails": func(t *testing.T, k *kit) {
			k.db.DB = &rowDelete{k.db.DB, func(_ context.Context, id string, run func() (pgconn.CommandTag, error)) (pgconn.CommandTag, error) {
				if id == wrapperID {
					return pgconn.CommandTag{}, errDown
				}
				return run()
			}}
			k.call(t, "DELETE", allOf(project), k.admin, all, http.StatusInternalServerError)
		},
		// The caller leaves after the row went and before the database's
		// answer is read.
		"the caller leaves": func(t *testing.T, k *kit) {
			logs := k.callLeaving(t, "DELETE", allOf(project), all, func(leave func()) {
				k.env.Bus.Take()
				k.db.DB = &rowDelete{k.db.DB, func(ctx context.Context, _ string, run func() (pgconn.CommandTag, error)) (pgconn.CommandTag, error) {
					tag, err := run()
					leave()
					if ctx.Err() != nil {
						return pgconn.CommandTag{}, ctx.Err()
					}
					return tag, err
				}}
			})
			wantDebug(t, logs, "delete a project's repositories failed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			k := start(t, options{})
			k.fixture(t)
			k.env.Bus.Take()
			db := k.db.DB
			cut(t, k)
			k.db.DB = db
			if _, order := k.deletedEvents(t); !slices.Equal(order, []string{ciID}) {
				t.Fatalf("cut short, announced %v", order)
			}
			if _, err := k.rows().Get(context.Background(), wrapperID); err != nil {
				t.Fatalf("the wrapper's row: %v", err)
			}
			k.call(t, "DELETE", allOf(project), k.admin, all, http.StatusOK)
			if _, order := k.deletedEvents(t); !slices.Equal(order, []string{wrapperID}) {
				t.Fatalf("the next delete announced %v", order)
			}
		})
	}
}

// Of two deletes at the same time only the one that takes the row announces.
func TestTwoDeletesAnnounceOnce(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.env.Bus.Take()
	db, first := k.db.DB, true
	k.db.DB = &rowDelete{db, func(_ context.Context, _ string, run func() (pgconn.CommandTag, error)) (pgconn.CommandTag, error) {
		if first {
			first = false
			k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusOK)
		}
		return run()
	}}
	k.call(t, "DELETE", allOf(project), k.admin, `{"confirm":"qits"}`, http.StatusOK)
	if _, order := k.deletedEvents(t); !slices.Equal(order, []string{ciID, wrapperID}) {
		t.Fatalf("announced %v", order)
	}
}
