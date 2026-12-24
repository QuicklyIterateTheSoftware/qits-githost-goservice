package catalog

import (
	"context"
	"errors"
	"net/http"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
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
func (a *api) deleteBranch(ctx context.Context, call apigen.DeleteRepositoryBranchCall) (none apigen.DeleteRepositoryBranchAnswer, _ error) {
	rep, err := a.row(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	if err := a.member(ctx, rep); err != nil {
		return none, err
	}
	branch := call.Branch()
	if !gitrepo.BranchName(branch) {
		return none, app.BadRequest("Invalid branch name: " + branch)
	}
	children, err := workspaces.Or(a.d.Workspaces).HasChildren(ctx, rep.ID, branch)
	switch {
	case errors.Is(err, workspaces.ErrUnavailable):
		return none, app.Refuse(http.StatusServiceUnavailable, "workspaces-unavailable",
			"This host cannot ask qits-workspaces yet whether a workspace forks from '"+branch+"', so it deletes no branch for a person.")
	case err != nil:
		return none, app.Fault("ask qits-workspaces about a branch", err)
	case children:
		return none, app.Refuse(http.StatusBadRequest, "has-child-workspaces", "Branch has child workspaces: "+branch)
	}
	repo, err := a.bare(rep.ID, "This host holds no repository "+rep.ID+".")
	if err != nil {
		return none, err
	}
	ref := "refs/heads/" + branch
	head, err := repo.HeadRef(ctx)
	if err != nil && gitrepo.ExitCode(err) != 1 {
		return none, app.Fault("read a repository's HEAD", err)
	}
	if (err == nil && head == ref) || (rep.MainBranch != nil && *rep.MainBranch == branch) {
		return none, app.Refuse(http.StatusBadRequest, "protected-branch", "'"+branch+"' is this repository's main branch; it is never deleted.")
	}
	sha, err := wrapper.Tip(ctx, repo, branch)
	if err != nil {
		return none, app.Fault("read a branch", err)
	}
	if sha == "" {
		return none, app.Refuse(http.StatusNotFound, "no-such-branch", "Unknown branch: "+branch)
	}
	if err := repo.UpdateRef(ctx, "-m", "qits-githost: delete "+ref, "-d", ref, sha); err != nil {
		if now, rerr := wrapper.Tip(ctx, repo, branch); rerr == nil && now != sha {
			return none, app.Refuse(http.StatusConflict, "ref-moved", ref+" moved while it was being deleted; try again.")
		}
		return none, app.Fault("delete a branch", err)
	}
	a.d.Announcer.Announce(ctx, repo, a.address(rep), []refrules.Command{{Old: sha, New: gitrepo.ZeroSHA, Ref: ref}})
	return apigen.DeleteRepositoryBranch200(deleteResponse{Success: true}), nil
}

// member refuses a component its project's
// wrapper does not declare (qits-projects' requireWrapperMembership): it is
// not part of the project and is not written to. A repository that is not
// a component, the wrapper itself, a project without a wrapper, and a
// wrapper whose .gitmodules cannot be read or declares nothing let the
// write through, as there.
func (a *api) member(ctx context.Context, rep repositories.Repository) error {
	if !repositories.Member(rep.Archetype) {
		return nil
	}
	rows, err := a.rows.ListProject(ctx, rep.ProjectID)
	if err != nil {
		return app.Fault("list a project's repository rows", err)
	}
	c := catalogOf{wrapperRow: wrapper.WrapperOf(rows)}
	if c.wrapperRow == nil || c.wrapperRow.ID == rep.ID {
		return nil
	}
	c.repo, err = a.d.Repos.Open(c.wrapperRow.ID)
	if err != nil {
		a.d.Log.Warn("could not open the wrapper; letting the write through", "project", rep.ProjectID, "error", err)
	}
	if c.repo == nil {
		return nil
	}
	content, _, err := wrapper.Gitmodules(ctx, c.repo, wrapper.BranchOf(*c.wrapperRow))
	if err == nil {
		c.entries, err = wrapper.Parse(content)
	}
	if err != nil {
		a.d.Log.Warn("could not read the wrapper's .gitmodules; letting the write through", "project", rep.ProjectID, "error", err)
		return nil
	}
	if _, declared := c.declaring(rep); declared || len(c.entries) == 0 {
		return nil
	}
	label := rep.ID
	if rep.Name != nil {
		label = *rep.Name
	}
	project := rep.ProjectID
	if rep.ProjectSlug != nil {
		project = *rep.ProjectSlug
	}
	return app.BadRequest("Repository '" + label + "' is not a submodule of this project's wrapper, so it is not part of the project and cannot be written to." +
		" Add it to the wrapper's .gitmodules and push, then run POST /githost/api/projects/" + project + "/repositories/reconcile.")
}
