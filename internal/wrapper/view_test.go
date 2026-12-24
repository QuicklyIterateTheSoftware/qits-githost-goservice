package wrapper_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	. "qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

func str(s string) *string { return &s }

func TestReadConfigReadsTheRepositorysOwnStatement(t *testing.T) {
	ctx := context.Background()
	_, r := bare(t, "r")
	if cfg, err := ReadConfig(ctx, r, "main"); err != nil || cfg.Found {
		t.Fatalf("no branch: %+v %v", cfg, err)
	}
	commit := func(branch, content string) {
		files := map[string]string{"README.md": "x\n"}
		if content != "" {
			files[ConfigPath] = content
		}
		testkit.SetRef(t, r, "refs/heads/"+branch, testkit.Commit(t, r, "", testkit.Text(files), nil, "chore(platform): config\n"))
	}
	commit("none", "")
	if cfg, err := ReadConfig(ctx, r, "none"); err != nil || cfg.Found {
		t.Fatalf("no file: %+v %v", cfg, err)
	}
	commit("daemon", "version: 1\nrepository:\n  archetype: daemon\n  archived: true\n")
	if cfg, err := ReadConfig(ctx, r, "daemon"); err != nil || !cfg.Found || *cfg.Archetype != "DAEMON" {
		t.Fatalf("daemon: %+v %v", cfg, err)
	}
	commit("template", string(Template(RepositoryTemplate).Files[ConfigPath]))
	if cfg, err := ReadConfig(ctx, r, "template"); err != nil || !cfg.Found || cfg.Archetype != nil {
		t.Fatalf("template: %+v %v", cfg, err)
	}
	commit("dashed", "repository:\n  archetype: service-template\n")
	if cfg, _ := ReadConfig(ctx, r, "dashed"); *cfg.Archetype != "SERVICE_TEMPLATE" {
		t.Fatalf("dashed: %+v", cfg)
	}
	// Legacy repository.archived keys (even non-boolean) are ignored without error.
	commit("legacy-archived", "repository:\n  archetype: service\n  archived: maybe\n")
	if cfg, err := ReadConfig(ctx, r, "legacy-archived"); err != nil || !cfg.Found || *cfg.Archetype != "SERVICE" {
		t.Fatalf("legacy-archived: %+v %v", cfg, err)
	}
	for branch, content := range map[string]string{
		"broken":  "repository: [\n",
		"unknown": "repository:\n  archetype: WIDGET\n",
		"wrapper": "repository:\n  archetype: project\n",
		"agents":  "repository:\n  archetype: agent_config\n",
	} {
		commit(branch, content)
		if _, err := ReadConfig(ctx, r, branch); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: %v", branch, err)
		}
	}
	commit("bad-file", "")
	odd := testkit.Commit(t, r, "", nil, map[string]string{ConfigPath: sub}, "chore(platform): odd\n")
	testkit.SetRef(t, r, "refs/heads/bad-file", odd)
	if _, err := ReadConfig(ctx, r, "bad-file"); !errors.Is(err, ErrNotAFile) {
		t.Fatalf("not a file: %v", err)
	}
}

func TestBuildViewJoinsTheEntriesToTheirRepositories(t *testing.T) {
	ctx := context.Background()
	s, r := bare(t, "w")
	gm := "[submodule \"a\"]\n\tpath = components/qits-a/a\n\turl = ../a.git\n\tbranch = main\n" +
		"[submodule \"b\"]\n\tpath = vendor/b\n" +
		"[submodule \"c\"]\n\tpath = components/qits-a/a\n" +
		"[submodule \"d\"]\n"
	testkit.SetRef(t, r, "refs/heads/trunk", testkit.Commit(t, r, "", testkit.Text(map[string]string{GitmodulesPath: gm}), nil, "chore(platform): catalog\n"))
	row := repositories.Repository{ID: "w", MainBranch: str("trunk"), Archetype: str("PROJECT"), Name: str("qits-qits")}
	resolve := func(_ context.Context, name string) (string, bool, error) {
		if name == "a" {
			return "id-a", true, nil
		}
		return "", false, nil
	}
	v, err := BuildView(ctx, s, row, []repositories.Repository{row, {ID: "id-a", Name: str("renamed-a")}}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if v.RepositoryID != "w" || *v.RepositoryName != "qits-qits" || v.Branch != "trunk" || len(v.Entries) != 2 {
		t.Fatalf("%+v", v)
	}
	a, b := v.Entries[0], v.Entries[1]
	if a.Name != "a" || *a.Component != "qits-a" || *a.URL != "../a.git" || *a.Branch != "main" || *a.RepositoryID != "id-a" || *a.RepositoryName != "renamed-a" {
		t.Fatalf("a %+v", a)
	}
	if b.Name != "b" || b.Component != nil || b.URL != nil || b.Branch != nil || b.RepositoryID != nil || b.RepositoryName != nil {
		t.Fatalf("b %+v", b)
	}
	// A repository without a row, or without a name there, goes by the name that found it.
	for _, rows := range [][]repositories.Repository{nil, {{ID: "id-a"}}} {
		if v, err := BuildView(ctx, s, row, rows, resolve); err != nil || *v.Entries[0].RepositoryName != "a" {
			t.Fatalf("no name in %v: %+v %v", rows, v, err)
		}
	}
	if !Declares(v, "id-a", str("SERVICE")) || Declares(v, "id-x", str("SERVICE")) || Declares(v, "id-x", nil) ||
		!Declares(v, "id-x", str("FORK")) || !Declares(v, "w", str("PROJECT")) || !Declares(nil, "id-x", nil) ||
		!Declares(&View{}, "id-x", nil) {
		t.Fatal("declares")
	}

	failing := func(context.Context, string) (string, bool, error) { return "", false, errors.New("down") }
	if v, err := BuildView(ctx, s, row, nil, failing); err == nil || len(v.Entries) != 0 {
		t.Fatal("a resolver that fails")
	}
	row.MainBranch = nil
	if v, err := BuildView(ctx, s, row, nil, resolve); err != nil || v.Branch != "main" || len(v.Entries) != 0 {
		t.Fatalf("no main: %+v %v", v, err)
	}
	if v, err := BuildView(ctx, s, repositories.Repository{ID: "gone"}, nil, resolve); err != nil || v.RepositoryID != "gone" || len(v.Entries) != 0 {
		t.Fatalf("no bare: %+v %v", v, err)
	}
	testkit.SetRef(t, r, "refs/heads/main", testkit.Commit(t, r, "", testkit.Text(map[string]string{GitmodulesPath: "[submodule a\n"}), nil, "chore(platform): broken\n"))
	if _, err := BuildView(ctx, s, row, nil, resolve); !errors.Is(err, ErrMalformed) {
		t.Fatalf("malformed: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(r.Dir, "objects")); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildView(ctx, s, row, nil, resolve); err == nil {
		t.Fatal("unreadable")
	}
}

func TestWrapperOfAndBranchOf(t *testing.T) {
	rows := []repositories.Repository{{ID: "a", Archetype: str("SERVICE")}, {ID: "b"}, {ID: "w", Archetype: str("PROJECT")}}
	if w := WrapperOf(rows); w == nil || w.ID != "w" {
		t.Fatal("wrapper")
	}
	if WrapperOf(rows[:2]) != nil {
		t.Fatal("no wrapper")
	}
	if BranchOf(repositories.Repository{MainBranch: str("")}) != "main" || BranchOf(repositories.Repository{MainBranch: str("trunk")}) != "trunk" {
		t.Fatal("branch")
	}
}
