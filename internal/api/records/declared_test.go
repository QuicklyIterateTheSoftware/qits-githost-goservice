package records_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

type catalogueRow struct {
	ID       string
	Name     *string
	Declared *bool
}

func catalogue(t *testing.T, raw string) map[string]bool {
	t.Helper()
	var v struct{ Repositories []catalogueRow }
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, r := range v.Repositories {
		if r.Declared == nil {
			t.Fatalf("row %s has no declared: %s", r.ID, raw)
		}
		out[r.ID] = *r.Declared
	}
	return out
}

// write writes a row of project p answering to name.
func (k *kit) write(t *testing.T, id, p, slug, name, archetype string) {
	t.Helper()
	in := repositories.Input{ProjectID: p, ProjectSlug: slug, Name: &name, MainBranch: ptr("main"), Archetype: ptr(archetype),
		Names: []string{name}, NamesRevision: 1}
	if _, err := (&repositories.Rows{DB: k.env.Deps.DB}).Upsert(context.Background(), id, in); err != nil {
		t.Fatal(err)
	}
}

// wrapperBare makes the bare of a wrapper whose main holds gitmodules.
func (k *kit) wrapperBare(t *testing.T, id, gitmodules string) {
	t.Helper()
	r, err := k.env.Deps.Repos.Create(context.Background(), id, "main")
	if err != nil {
		t.Fatal(err)
	}
	c := testkit.Commit(t, r, "", testkit.Text(map[string]string{".gitmodules": gitmodules}), nil, "chore(platform): start\n")
	testkit.SetRef(t, r, "refs/heads/main", c)
}

func ptr(s string) *string { return &s }

// The platform-wide list says, per row, whether its project's wrapper
// declares it, as qits-projects' listRepositories does: false only for a
// component no entry names; true for the wrapper, for a fork, for a project
// without a wrapper, for a wrapper that declares nothing and for one whose
// catalog cannot be read.
func TestTheCatalogueSaysWhatTheWrapperDeclares(t *testing.T) {
	k := start(t)
	const (
		qits, other, bare, broken = "p-qits", "p-other", "p-bare", "p-broken"
		wrapperQ, ci, old, fork   = "w-qits", "r-ci", "r-old", "r-fork"
		otherCI, emptyW, emptyR   = "r-other-ci", "w-empty", "r-empty"
		brokenW, brokenR          = "w-broken", "r-broken"
	)
	k.wrapperBare(t, wrapperQ, "[submodule \"qits-ci-service\"]\n\tpath = components/qits-ci/qits-ci-service\n\turl = ../qits-ci-service.git\n")
	k.write(t, wrapperQ, qits, "qits", "qits-qits", "PROJECT")
	k.write(t, ci, qits, "qits", "qits-ci-service", "SERVICE")
	k.write(t, old, qits, "qits", "qits-old-service", "SERVICE")
	k.write(t, fork, qits, "qits", "qits-fork", "FORK")
	// Another project's repository of the same name is not declared by
	// qits' wrapper: names resolve within the project.
	k.write(t, otherCI, other, "other", "qits-ci-service", "SERVICE")
	k.wrapperBare(t, emptyW, "")
	k.write(t, emptyW, bare, "bare", "bare-bare", "PROJECT")
	k.write(t, emptyR, bare, "bare", "bare-x", "SERVICE")
	k.wrapperBare(t, brokenW, "[submodule \"x\"\n")
	k.write(t, brokenW, broken, "broken", "broken-broken", "PROJECT")
	k.write(t, brokenR, broken, "broken", "broken-x", "SERVICE")

	got := catalogue(t, k.call(t, "GET", "/githost/api/repository-records", k.agent, "", http.StatusOK))
	want := map[string]bool{wrapperQ: true, ci: true, old: false, fork: true, otherCI: true, emptyW: true, emptyR: true, brokenW: true, brokenR: true}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for id, d := range want {
		if got[id] != d {
			t.Fatalf("%s: declared %v, want %v (%v)", id, got[id], d, got)
		}
	}

	// A wrapper row whose bare is gone declares nothing, so every row is
	// declared; and the project list agrees with the catalogue.
	if _, err := k.env.Deps.Repos.Delete(wrapperQ); err != nil {
		t.Fatal(err)
	}
	got = catalogue(t, k.call(t, "GET", "/githost/api/repository-records", k.system, "", http.StatusOK))
	if !got[old] {
		t.Fatalf("%v", got)
	}
}
