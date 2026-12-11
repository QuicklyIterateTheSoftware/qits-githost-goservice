package catalog_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

type line struct {
	Path, Name, RepositoryID, Archetype, Component, Warning *string
	Outcome                                                 string
}

type reconciled struct {
	ProjectID, WrapperRepositoryID, Branch string
	Entries                                []line
}

func (k *kit) reconcile(t *testing.T) reconciled {
	t.Helper()
	return decode[reconciled](t, k.call(t, "POST", base+"/reconcile", k.desk, "", http.StatusOK))
}

func byPath(t *testing.T, r reconciled) map[string]line {
	t.Helper()
	out := map[string]line{}
	for _, l := range r.Entries {
		key := "<none>"
		switch {
		case l.Path != nil:
			key = *l.Path
		case l.Name != nil:
			key = "undeclared " + *l.Name
		}
		if _, twice := out[key]; twice {
			key += " again"
		}
		out[key] = l
	}
	return out
}

func val(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// One reconcile reads every kind of entry and row.
func TestReconcileBringsTheRowsInLineWithTheWrapper(t *testing.T) {
	ctx := context.Background()
	k := start(t, options{})
	ciHead := k.bare(t, ciID, map[string]string{"README.md": "# ci\n", wrapper.ConfigPath: "repository:\n  archetype: DAEMON\n  archived: true\n"})
	k.row(t, ciID, "qits-ci-service", ptr("SERVICE"))
	// Served under its name as its storage id, but not in this project's
	// names index: not adopted, whatever project it belongs to.
	k.bare(t, "qits-x-service", map[string]string{wrapper.ConfigPath: "repository:\n  archetype: library\n"})
	// Named by the index, no row: adopted with the index's id.
	k.bare(t, "y1", map[string]string{wrapper.ConfigPath: "repository: [\n"})
	if _, _, err := k.env.Deps.Names.Apply(ctx, "y1", project, slug, []string{"qits-y-service"}, 5); err != nil {
		t.Fatal(err)
	}
	// Served under its name, but that id is another project's row.
	k.bare(t, "qits-taken-service", map[string]string{"README.md": "x\n"})
	if _, err := k.env.Deps.DB.Exec(ctx, `insert into repository (id, project_id, created_at, updated_at) values ('qits-taken-service', 'other', now(), now())`); err != nil {
		t.Fatal(err)
	}
	// Named by the index, but no bare: nothing to adopt.
	if _, _, err := k.env.Deps.Names.Apply(ctx, "z1", project, slug, []string{"qits-z-service"}, 1); err != nil {
		t.Fatal(err)
	}
	// Named by the index, but that id is another project's row.
	k.bare(t, "w1", map[string]string{"README.md": "x\n"})
	if _, err := k.env.Deps.DB.Exec(ctx, `insert into repository (id, project_id, created_at, updated_at) values ('w1', 'other', now(), now())`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := k.env.Deps.Names.Apply(ctx, "w1", project, slug, []string{"qits-w-service"}, 1); err != nil {
		t.Fatal(err)
	}
	// Rows no entry declares: a service is reported, no archetype and a
	// fork are not.
	k.row(t, "u1", "qits-old-service", ptr("SERVICE"))
	k.row(t, "n1", "qits-unknown", nil)
	k.row(t, "f1", "qits-fork", ptr("FORK"))
	gm := ciGitmodules +
		"[submodule \"qits-x-service\"]\n\tpath = components/qits-x/qits-x-service\n\turl = ../qits-x-service.git\n" +
		"[submodule \"qits-y-service\"]\n\tpath = components/qits-y/qits-y-service\n\turl = ../qits-y-service.git\n" +
		"[submodule \"qits-z-service\"]\n\tpath = components/qits-z/qits-z-service\n" +
		"[submodule \"qits-taken-service\"]\n\tpath = components/qits-taken/qits-taken-service\n" +
		"[submodule \"qits-w-service\"]\n\tpath = components/qits-w/qits-w-service\n" +
		"[submodule \"vendor\"]\n\tpath = vendor/thing\n" +
		"[submodule \"option\"]\n\tpath = components/--upload-pack/x\n" +
		"[submodule \"twice\"]\n\tpath = components/elsewhere/qits-ci-service\n"
	k.wrapperWith(t, gm, map[string]string{ciPath: ciHead})

	r := k.reconcile(t)
	if r.ProjectID != project || r.WrapperRepositoryID != wrapperID || r.Branch != "main" || len(r.Entries) != 10 {
		t.Fatalf("%+v", r)
	}
	lines := byPath(t, r)
	ci := lines[ciPath]
	if ci.Outcome != "COMPONENT_UPDATED" || val(ci.Archetype) != "DAEMON" || val(ci.Component) != "qits-ci" ||
		!strings.Contains(val(ci.Warning), "declares archetype DAEMON; the row carried SERVICE") || strings.Contains(val(ci.Warning), "archives") {
		t.Fatalf("ci %+v %s", ci, val(ci.Warning))
	}
	row := k.get(t, ciID)
	if *row.Archetype != "DAEMON" || *row.Component != "qits-ci" || row.Archived || row.ConfigWarning != nil || *row.BackupURL != "https://forge.test/org/qits-ci-service.git" {
		t.Fatalf("ci row %+v", row)
	}
	if _, err := k.rows().Get(ctx, "qits-x-service"); err == nil {
		t.Fatal("qits-x-service got a row")
	}
	y := lines["components/qits-y/qits-y-service"]
	if y.Outcome != "ADOPTED" || val(y.RepositoryID) != "y1" || y.Archetype != nil || y.Warning != nil {
		t.Fatalf("y %+v", y)
	}
	if yr := k.get(t, "y1"); !strings.Contains(val(yr.ConfigWarning), "does not parse") || *yr.BackupURL != "https://forge.test/org/qits-y-service.git" || yr.NamesRevision != 6 {
		t.Fatalf("y row %+v", yr)
	}
	for path, want := range map[string]string{
		"components/qits-x/qits-x-service":         "missing here",
		"components/qits-z/qits-z-service":         "Nothing is served",
		"components/qits-w/qits-w-service":         "could not be registered",
		"components/qits-taken/qits-taken-service": "missing here",
		"vendor/thing":                         "is not 'components/<component>/<name>'",
		"components/--upload-pack/x":           "1 to 64 letters",
		"components/elsewhere/qits-ci-service": "Another entry already declares",
	} {
		if l := lines[path]; l.Outcome != "SKIPPED" || !strings.Contains(val(l.Warning), want) {
			t.Errorf("%s: %+v %s", path, l, val(l.Warning))
		}
	}
	if u := lines["undeclared qits-old-service"]; u.Outcome != "UNDECLARED" || val(u.RepositoryID) != "u1" || u.Path != nil {
		t.Fatalf("undeclared %+v", u)
	}

	// The second pass keeps what the first one wrote; a changed backup url is
	// applied, and the catalog's archived flag stays untouched regardless of
	// .config/qits/repository.yml.
	if _, err := k.env.Deps.DB.Exec(ctx, "update repository set backup_url = 'https://old/x.git', archived = true where id = $1", ciID); err != nil {
		t.Fatal(err)
	}
	k.commitOn(t, ciID, map[string]string{wrapper.ConfigPath: "repository:\n  archetype: DAEMON\n  archived: false\n"}, nil)
	lines = byPath(t, k.reconcile(t))
	if l := lines[ciPath]; l.Outcome != "SYNC_TARGET_UPDATED" || l.Warning != nil {
		t.Fatalf("ci again %+v %s", l, val(l.Warning))
	}
	if l := lines["components/qits-x/qits-x-service"]; l.Outcome != "SKIPPED" {
		t.Fatalf("x again %+v", l)
	}
	if l := lines[ciPath]; !k.get(t, ciID).Archived || l.Archetype == nil {
		t.Fatal("reconcile overwrote archived")
	}
	if l := byPath(t, k.reconcile(t))[ciPath]; l.Outcome != "KEPT" || l.Warning != nil {
		t.Fatalf("ci third %+v", l)
	}
}

func TestReconcileOfAnEmptyOrBrokenCatalog(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.setGitmodules(t, "")
	r := k.reconcile(t)
	if len(r.Entries) != 1 || r.Entries[0].Outcome != "SKIPPED" || val(r.Entries[0].RepositoryID) != wrapperID || r.Entries[0].Path != nil {
		t.Fatalf("%+v", r)
	}
	k.setGitmodules(t, "path = x\n")
	k.refused(t, "POST", base+"/reconcile", k.admin, "", 422, "malformed-gitmodules")
	k.refused(t, "POST", "/githost/api/projects/nobody/repositories/reconcile", k.admin, "", 404, "no-such-project")
	k.refused(t, "POST", base+"/reconcile", k.outside, "", 403, "forbidden")
	k.call(t, "POST", base+"/reconcile", k.agent, "", 403)
	k.db.broken.Store("from repository r")
	k.call(t, "POST", base+"/reconcile", k.admin, "", 500)
	k.db.broken.Store("")
	// A .gitmodules that is no file.
	k.commitOn(t, wrapperID, nil, map[string]string{wrapper.GitmodulesPath: k.tip(t, ciID)})
	k.refused(t, "POST", base+"/reconcile", k.admin, "", 422, "malformed-gitmodules")
	// A wrapper whose objects are gone is a fault.
	if err := os.RemoveAll(filepath.Join(k.repo(t, wrapperID).Dir, "objects")); err != nil {
		t.Fatal(err)
	}
	k.call(t, "POST", base+"/reconcile", k.admin, "", 500)
}

// An entry this host cannot read is a SKIPPED line and never fails the
// others.
func TestReconcileSkipsAnEntryItCannotRead(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	// A repository whose objects are gone cannot state its configuration.
	if err := os.RemoveAll(filepath.Join(k.repo(t, ciID).Dir, "objects")); err != nil {
		t.Fatal(err)
	}
	// A repository whose HEAD names no branch cannot be adopted.
	k.bare(t, "qits-head-service", map[string]string{"x": "x\n"})
	if _, _, err := k.env.Deps.Names.Apply(context.Background(), "qits-head-service", project, slug, []string{"qits-head-service"}, 1); err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(k.repo(t, "qits-head-service").Dir, "HEAD")
	if err := os.WriteFile(head, []byte(k.tip(t, "qits-head-service")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k.setGitmodules(t, ciGitmodules+"[submodule \"qits-head-service\"]\n\tpath = components/qits-head/qits-head-service\n")
	lines := byPath(t, k.reconcile(t))
	if l := lines[ciPath]; l.Outcome != "SKIPPED" || !strings.Contains(val(l.Warning), "could not be reconciled") {
		t.Fatalf("ci %+v", l)
	}
	if l := lines["components/qits-head/qits-head-service"]; l.Outcome != "SKIPPED" || !strings.Contains(val(l.Warning), "could not be reconciled") {
		t.Fatalf("head %+v", l)
	}
	// The name index down, the catalog writes refused: each entry says so.
	for _, broken := range []string{"repository_name where project_id", "update repository set component", "begin"} {
		k.db.broken.Store(broken)
		for _, l := range k.reconcile(t).Entries {
			if l.Outcome != "SKIPPED" && l.Outcome != "UNDECLARED" {
				t.Fatalf("%s: %+v", broken, l)
			}
		}
	}
	k.db.broken.Store("")
}

// An entry whose url would send the backup off the wrapper's forge is
// SKIPPED: no row is written for it and a row it matches keeps its backup
// url, without also being reported UNDECLARED.
func TestReconcileRefusesABackupURLOffTheForge(t *testing.T) {
	ctx := context.Background()
	k := start(t, options{})
	k.fixture(t)
	if _, err := k.env.Deps.DB.Exec(ctx, "update repository set backup_url = 'https://forge.test/org/qits-ci-service.git' where id = $1", ciID); err != nil {
		t.Fatal(err)
	}
	k.bare(t, "y1", map[string]string{"x": "x\n"})
	if _, _, err := k.env.Deps.Names.Apply(ctx, "y1", project, slug, []string{"qits-y-service"}, 5); err != nil {
		t.Fatal(err)
	}
	k.setGitmodules(t, "[submodule \"qits-ci-service\"]\n\tpath = "+ciPath+"\n\turl = https://evil.test/org/qits-ci-service.git\n"+
		"[submodule \"qits-y-service\"]\n\tpath = components/qits-y/qits-y-service\n\turl = ../../elsewhere/qits-y-service.git\n")
	lines := byPath(t, k.reconcile(t))
	if l := lines[ciPath]; l.Outcome != "SKIPPED" || !strings.Contains(val(l.Warning), "backup url was refused") ||
		!strings.Contains(val(l.Warning), "not on the wrapper's forge") {
		t.Fatalf("ci %+v %s", l, val(l.Warning))
	}
	if l := lines["components/qits-y/qits-y-service"]; l.Outcome != "SKIPPED" || !strings.Contains(val(l.Warning), "climbs out") {
		t.Fatalf("y %+v %s", l, val(l.Warning))
	}
	if _, undeclared := lines["undeclared qits-ci-service"]; undeclared || len(lines) != 2 {
		t.Fatalf("%+v", lines)
	}
	if r := k.get(t, ciID); val(r.BackupURL) != "https://forge.test/org/qits-ci-service.git" || r.Component != nil {
		t.Fatalf("ci row %+v", r)
	}
	if _, err := k.rows().Get(ctx, "y1"); err == nil {
		t.Fatal("y1 got a row")
	}
}

// A row without a bare keeps what it has: nothing can be read about it.
func TestReconcileOfARowWithoutItsBare(t *testing.T) {
	k := start(t, options{})
	k.row(t, ciID, "qits-ci-service", ptr("SERVICE"))
	k.wrapperWith(t, ciGitmodules, nil)
	l := byPath(t, k.reconcile(t))[ciPath]
	if l.Outcome != "COMPONENT_UPDATED" || val(l.Archetype) != "SERVICE" {
		t.Fatalf("%+v", l)
	}
}
