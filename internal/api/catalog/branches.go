package catalog

import (
	"errors"
	"net/http"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/workspaces"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// deleteBranch is a person deleting a branch (qits-projects'
// RepositoryService.deleteBranch): DELETE …/branches?branch=. It refuses,
// in qits-projects' order, a repository its project's wrapper does not
// declare, a name that is not a branch name, a branch a workspace forks
// from (qits-workspaces' answer; one that cannot be asked refuses), and
// the main branch: the repository's HEAD and its row's main branch. The
// ref is removed as a compare-and-swap and announced like a push.
func (a *api) deleteBranch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rep, ok := a.row(w, r)
	if !ok || !a.member(w, r, rep) {
		return
	}
	branch := r.URL.Query().Get("branch")
	if !gitrepo.BranchName(branch) {
		badRequest(w, "Invalid branch name: "+branch)
		return
	}
	children, err := workspaces.Or(a.d.Workspaces).HasChildren(ctx, rep.ID, branch)
	switch {
	case errors.Is(err, workspaces.ErrUnavailable):
		fail(w, http.StatusServiceUnavailable, "workspaces-unavailable",
			"This host cannot ask qits-workspaces yet whether a workspace forks from '"+branch+"', so it deletes no branch for a person.")
		return
	case err != nil:
		a.d.Fail(w, r, "ask qits-workspaces about a branch", err)
		return
	case children:
		fail(w, http.StatusBadRequest, "has-child-workspaces", "Branch has child workspaces: "+branch)
		return
	}
	repo := a.bare(w, r, rep.ID, "This host holds no repository "+rep.ID+".")
	if repo == nil {
		return
	}
	ref := "refs/heads/" + branch
	head, err := repo.HeadRef(ctx)
	if err != nil && gitrepo.ExitCode(err) != 1 {
		a.d.Fail(w, r, "read a repository's HEAD", err)
		return
	}
	if (err == nil && head == ref) || (rep.MainBranch != nil && *rep.MainBranch == branch) {
		fail(w, http.StatusBadRequest, "protected-branch", "'"+branch+"' is this repository's main branch; it is never deleted.")
		return
	}
	sha, err := wrapper.Tip(ctx, repo, branch)
	if err != nil {
		a.d.Fail(w, r, "read a branch", err)
		return
	}
	if sha == "" {
		fail(w, http.StatusNotFound, "no-such-branch", "Unknown branch: "+branch)
		return
	}
	if _, err := repo.Run(ctx, nil, "update-ref", "-m", "qits-githost: delete "+ref, "-d", ref, sha); err != nil {
		if now, rerr := wrapper.Tip(ctx, repo, branch); rerr == nil && now != sha {
			fail(w, http.StatusConflict, "ref-moved", ref+" moved while it was being deleted; try again.")
			return
		}
		a.d.Fail(w, r, "delete a branch", err)
		return
	}
	a.d.Announcer.Announce(ctx, repo, a.address(rep), []refrules.Command{{Old: sha, New: gitrepo.ZeroSHA, Ref: ref}})
	app.JSON(w, http.StatusOK, deleteResponse{true})
}

// member answers 400 and reports false for a component its project's
// wrapper does not declare (qits-projects' requireWrapperMembership): it is
// not part of the project and is not written to. A repository that is not
// a component, the wrapper itself, a project without a wrapper, and a
// wrapper whose .gitmodules cannot be read or declares nothing let the
// write through, as there.
func (a *api) member(w http.ResponseWriter, r *http.Request, rep repositories.Repository) bool {
	if !repositories.Member(rep.Archetype) {
		return true
	}
	ctx := r.Context()
	rows, err := a.rows.ListProject(ctx, rep.ProjectID)
	if err != nil {
		a.d.Fail(w, r, "list a project's repository rows", err)
		return false
	}
	c := catalogOf{wrapperRow: wrapper.WrapperOf(rows)}
	if c.wrapperRow == nil || c.wrapperRow.ID == rep.ID {
		return true
	}
	c.repo, err = a.d.Repos.Open(c.wrapperRow.ID)
	if err != nil {
		a.d.Log.Warn("could not open the wrapper; letting the write through", "project", rep.ProjectID, "error", err)
	}
	if c.repo == nil {
		return true
	}
	content, _, err := wrapper.Gitmodules(ctx, c.repo, wrapper.BranchOf(*c.wrapperRow))
	if err == nil {
		c.entries, err = wrapper.Parse(content)
	}
	if err != nil {
		a.d.Log.Warn("could not read the wrapper's .gitmodules; letting the write through", "project", rep.ProjectID, "error", err)
		return true
	}
	if _, declared := c.declaring(rep); declared || len(c.entries) == 0 {
		return true
	}
	label := rep.ID
	if rep.Name != nil {
		label = *rep.Name
	}
	badRequest(w, "Repository '"+label+"' is not a submodule of this project's wrapper, so it is not part of the project and cannot be written to."+
		" Add it to the wrapper's .gitmodules and push, then run POST /githost/api/projects/"+rep.ProjectID+"/repositories/reconcile.")
	return false
}
