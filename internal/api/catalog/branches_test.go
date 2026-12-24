package catalog_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// workspaces is a qits-workspaces that answers whether a workspace forks
// from a branch.
type workspaces struct {
	children map[string]bool
	err      error
}

func (l *workspaces) HasChildren(_ context.Context, _, branch string) (bool, error) {
	return l.children[branch], l.err
}

func (l *workspaces) Cleanable(context.Context, string, string) (bool, error) { return false, l.err }

func (k *kit) branch(t *testing.T, id, name string) string {
	t.Helper()
	tip := k.tip(t, id)
	testkit.SetRef(t, k.repo(t, id), "refs/heads/"+name, tip)
	return tip
}

func (k *kit) has(t *testing.T, id, name string) bool {
	t.Helper()
	sha, err := wrapper.Tip(context.Background(), k.repo(t, id), name)
	if err != nil {
		t.Fatal(err)
	}
	return sha != ""
}

func branches(id, name string) string { return repoBase + id + "/branches?branch=" + name }

// A person deletes a branch of a declared repository; the delete is
// announced like a push and answers {"success":true}, as qits-projects'.
func TestAPersonDeletesABranch(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.env.Deps.Workspaces = &workspaces{}
	k.branch(t, ciID, "feature/x")
	k.env.Bus.Take()
	if got := k.call(t, "DELETE", branches(ciID, "feature/x"), k.admin, "", http.StatusOK); got != `{"success":true}`+"\n" && got != `{"success":true}` {
		t.Fatalf("%q", got)
	}
	if k.has(t, ciID, "feature/x") {
		t.Fatal("the branch is still there")
	}
	evs := k.env.Bus.Take()
	if len(evs) != 1 || evs[0].Name != "SCMDeleteBranch" {
		t.Fatalf("%+v", evs)
	}
	// Gone now: 404.
	k.refused(t, "DELETE", branches(ciID, "feature/x"), k.system, "", http.StatusNotFound, "no-such-branch")
}

// The refusals, in qits-projects' order, and the roles: a person
// (qits:admin, qits:admin-agent) and qits:system; never a desk or an agent.
func TestABranchDeleteRefuses(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	l := &workspaces{children: map[string]bool{"parent": true}}
	k.env.Deps.Workspaces = l
	k.branch(t, ciID, "parent")
	k.branch(t, ciID, "keep")
	adminAgent := k.env.Idp.Mint(t, []string{"qits:admin-agent"}, nil)

	for _, bearer := range []string{k.agent, k.desk, k.deskAdmin} {
		k.call(t, "DELETE", branches(ciID, "keep"), bearer, "", http.StatusForbidden)
	}
	k.call(t, "DELETE", branches(ciID, "keep"), "", "", http.StatusUnauthorized)
	k.refused(t, "DELETE", branches("-x", "keep"), k.admin, "", http.StatusBadRequest, "bad-request")
	k.refused(t, "DELETE", branches("0190a5b0-0000-7000-8000-0000000000ff", "keep"), k.admin, "", http.StatusNotFound, "no-such-repository")
	for _, bad := range []string{"", "-D", "a..b", "a%20b", "x.lock", "a:b"} {
		k.refused(t, "DELETE", branches(ciID, bad), k.admin, "", http.StatusBadRequest, "bad-request")
	}
	k.refused(t, "DELETE", branches(ciID, "parent"), adminAgent, "", http.StatusBadRequest, "has-child-workspaces")
	k.refused(t, "DELETE", branches(ciID, "main"), k.admin, "", http.StatusBadRequest, "protected-branch")
	k.refused(t, "DELETE", branches(ciID, "absent"), k.admin, "", http.StatusNotFound, "no-such-branch")

	// The row's main branch is protected too, even where HEAD names another.
	if err := k.rows().SetMainBranch(context.Background(), ciID, "keep"); err != nil {
		t.Fatal(err)
	}
	k.refused(t, "DELETE", branches(ciID, "keep"), k.admin, "", http.StatusBadRequest, "protected-branch")

	// qits-workspaces that cannot be asked refuses every delete; one that
	// fails is a 500.
	k.env.Deps.Workspaces = nil
	k.refused(t, "DELETE", branches(ciID, "parent"), k.admin, "", http.StatusServiceUnavailable, "workspaces-unavailable")
	l.err = errors.New("qits-workspaces is down")
	k.env.Deps.Workspaces = l
	k.call(t, "DELETE", branches(ciID, "parent"), k.admin, "", http.StatusInternalServerError)
	if !k.has(t, ciID, "parent") || !k.has(t, ciID, "keep") {
		t.Fatal("a refused delete removed a branch")
	}
}

// A component the wrapper does not declare is not part of the project:
// 400, as qits-projects' requireWrapperMembership. A wrapper that declares
// nothing, or cannot be read, lets the delete through; so does a
// repository that is no component and the wrapper itself.
func TestABranchDeleteNeedsADeclaredRepository(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.env.Deps.Workspaces = &workspaces{}
	const strayID, forkID = "0190a5b0-0000-7000-8000-0000000000f1", "0190a5b0-0000-7000-8000-0000000000f2"
	k.bare(t, strayID, map[string]string{"a": "a\n"})
	k.row(t, strayID, "qits-stray-service", ptr("SERVICE"))
	k.bare(t, forkID, map[string]string{"a": "a\n"})
	k.row(t, forkID, "qits-fork", ptr("FORK"))
	for _, id := range []string{strayID, forkID, wrapperID} {
		k.branch(t, id, "b")
	}
	raw := k.refused(t, "DELETE", branches(strayID, "b"), k.admin, "", http.StatusBadRequest, "bad-request")
	if !strings.Contains(raw, "is not a submodule of this project's wrapper") || !strings.Contains(raw, "/githost/api/projects/qits/repositories/reconcile") {
		t.Fatal(raw)
	}
	k.call(t, "DELETE", branches(forkID, "b"), k.admin, "", http.StatusOK)
	k.call(t, "DELETE", branches(wrapperID, "b"), k.admin, "", http.StatusOK)

	k.setGitmodules(t, "[submodule \"x\"\n")
	k.call(t, "DELETE", branches(strayID, "b"), k.admin, "", http.StatusOK)
	k.branch(t, strayID, "b")
	k.setGitmodules(t, "")
	k.call(t, "DELETE", branches(strayID, "b"), k.admin, "", http.StatusOK)

	// The row list down is a 500, never a delete.
	k.branch(t, strayID, "b")
	k.db.broken.Store("where r.project_id = $1")
	k.call(t, "DELETE", branches(strayID, "b"), k.admin, "", http.StatusInternalServerError)
	k.db.broken.Store("")
	if !k.has(t, strayID, "b") {
		t.Fatal("deleted")
	}
	// A ref git cannot remove is a 500, and the branch stays.
	lock := filepath.Join(k.repo(t, strayID).Dir, "refs", "heads", "b.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	k.call(t, "DELETE", branches(strayID, "b"), k.admin, "", http.StatusInternalServerError)
	_ = os.Remove(lock)
	if !k.has(t, strayID, "b") {
		t.Fatal("deleted")
	}
	// A wrapper row with no bare lets the delete through.
	if _, err := k.env.Deps.Repos.Delete(wrapperID); err != nil {
		t.Fatal(err)
	}
	k.call(t, "DELETE", branches(strayID, "b"), k.admin, "", http.StatusOK)
	// A row with no bare.
	if _, err := k.env.Deps.Repos.Delete(forkID); err != nil {
		t.Fatal(err)
	}
	k.refused(t, "DELETE", branches(forkID, "b"), k.admin, "", http.StatusNotFound, "no-such-repository")
	// git cannot run.
	k.env.Deps.Repos.Git = "/nonexistent/git"
	k.call(t, "DELETE", branches(strayID, "b"), k.admin, "", http.StatusInternalServerError)
}
