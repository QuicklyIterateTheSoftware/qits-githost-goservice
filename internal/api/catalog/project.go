package catalog

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// errNameTaken is a name another repository of the project answers to.
var errNameTaken = errors.New("catalog: the name is taken")

// ensureAgentConfig answers the project's qits-agent-config, creating it
// when the project has none (qits-projects' ensureAgentConfigRepository):
// 201 with the row when this call made it, 200 with the row as it stands
// otherwise. It is seeded from the agent configuration template as one
// commit on main, and gets no wrapper entry and no backup twin. Two calls
// racing converge: the loser's create finds the name taken and answers the
// winner's row. A repository of another archetype under the name is not
// the agent configuration: 409 agent-config-name-taken, and nothing is
// made (qits-projects answers any repository under the name).
func (a *api) ensureAgentConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := a.project(w, r)
	if !ok || !a.desk(w, r, p.ID) {
		return
	}
	if rep, found, err := a.named(ctx, p.ID, repositories.AgentConfigName); err != nil {
		a.d.Fail(w, r, "read the agent configuration repository", err)
		return
	} else if found {
		a.existingAgentConfig(w, rep)
		return
	}
	rep, err := a.seeded(ctx, p, repositories.AgentConfigName, repositories.AgentConfigArchetype, wrapper.AgentConfigTemplate, wrapper.AgentConfigSeedMessage)
	if errors.Is(err, errNameTaken) {
		raced, found, rerr := a.named(ctx, p.ID, repositories.AgentConfigName)
		if rerr == nil && found {
			a.existingAgentConfig(w, raced)
			return
		}
	}
	if err != nil {
		a.d.Fail(w, r, "create the agent configuration repository", err)
		return
	}
	app.JSON(w, http.StatusCreated, rep)
}

// existingAgentConfig answers rep, the repository under the agent
// configuration's name, when it is the agent configuration.
func (a *api) existingAgentConfig(w http.ResponseWriter, rep repositories.Repository) {
	if !same(rep.Archetype, ptr(repositories.AgentConfigArchetype)) {
		fail(w, http.StatusConflict, "agent-config-name-taken", "Repository "+rep.ID+" answers to '"+repositories.AgentConfigName+
			"' but is not an agent configuration repository (archetype "+show(rep.Archetype)+"); rename or delete it first.")
		return
	}
	app.JSON(w, http.StatusOK, rep)
}

// named is the row that answers to name in the project, if one does.
func (a *api) named(ctx context.Context, projectID, name string) (repositories.Repository, bool, error) {
	id, held, err := a.d.Names.Resolve(ctx, projectID, name)
	if err != nil || !held {
		return repositories.Repository{}, false, err
	}
	rep, err := a.rows.Get(ctx, id)
	if errors.Is(err, repositories.ErrNotFound) {
		return rep, false, nil
	}
	return rep, err == nil, err
}

// seeded makes a repository of the project on this host that no wrapper
// declares: a bare whose main holds the template, and its row. A name the
// project already holds is errNameTaken. When a step fails, what the
// earlier steps made goes again.
func (a *api) seeded(ctx context.Context, p repositories.Project, name, archetype, template, message string) (repositories.Repository, error) {
	id := repositories.NewID()
	repo, err := a.d.Repos.Create(ctx, id, mainBranch)
	if err != nil {
		return repositories.Repository{}, err
	}
	undo := func() {
		if _, err := a.d.Repos.Delete(id); err != nil {
			a.d.Log.Error("could not remove the bare of a create that failed", "repository", id, "error", err)
		}
	}
	addr := events.Address{RepoID: id, ProjectID: p.ID, RepoName: name}
	if _, err := a.writer.Seed(ctx, repo, addr, mainBranch, wrapper.Template(template), message); err != nil {
		undo()
		return repositories.Repository{}, err
	}
	in := repositories.Input{ProjectID: p.ID, ProjectSlug: p.Slug, Name: &name, MainBranch: ptr(mainBranch), Archetype: &archetype}
	if err := a.rows.Create(ctx, id, in); err != nil {
		undo()
		if errors.Is(err, repositories.ErrNameTaken) {
			return repositories.Repository{}, errNameTaken
		}
		return repositories.Repository{}, err
	}
	rep, err := a.rows.Get(ctx, id)
	if err != nil {
		a.forget(ctx, id)
		undo()
	}
	return rep, err
}

type wrapperBody struct {
	Slug     *string `json:"slug"`
	Upstream *string `json:"upstream"`
}

// createWrapper makes the project's wrapper repository, the last step of a
// project's creation (qits-projects' createWrapperRepository, greenfield):
// a bare <slug>-<slug> whose main holds the project template, and its row,
// archetype PROJECT. {project} is the new project's id; the body names its
// slug. 201 with the row; 200 with the row when the project already has
// that wrapper, so a retry is safe. An upstream to clone is not taken.
func (a *api) createWrapper(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := r.PathValue("project")
	if !gitrepo.ValidID(projectID) {
		badRequest(w, "project must be the project's id, matching "+gitrepo.IDPattern)
		return
	}
	var body wrapperBody
	if !decode(w, r, &body) {
		return
	}
	if body.Upstream != nil && strings.TrimSpace(*body.Upstream) != "" {
		badRequest(w, "This host creates blank wrappers only: give no 'upstream'.")
		return
	}
	if body.Slug == nil || !wrapper.Segment(*body.Slug) || !wrapper.Segment(repositories.WrapperName(*body.Slug)) {
		badRequest(w, "slug must be "+nameRule+", short enough that <slug>-<slug> is too")
		return
	}
	slug := *body.Slug
	name := repositories.WrapperName(slug)
	if !a.slugFree(w, r, projectID, slug) {
		return
	}
	rows, err := a.rows.ListProject(ctx, projectID)
	if err != nil {
		a.d.Fail(w, r, "list a project's repository rows", err)
		return
	}
	if wr := wrapper.WrapperOf(rows); wr != nil {
		if same(wr.Name, &name) {
			app.JSON(w, http.StatusOK, *wr)
			return
		}
		fail(w, http.StatusConflict, "wrapper-exists", "The project already has a wrapper repository, "+show(wr.Name)+".")
		return
	}
	rep, err := a.seeded(ctx, repositories.Project{ID: projectID, Slug: slug}, name, repositories.WrapperArchetype, wrapper.ProjectTemplate, wrapper.ProjectSeedMessage)
	switch {
	case errors.Is(err, errNameTaken):
		fail(w, http.StatusConflict, "name-taken", "The name '"+name+"' already addresses a repository in this project.")
		return
	case err != nil:
		a.d.Fail(w, r, "create a wrapper repository", err)
		return
	}
	app.JSON(w, http.StatusCreated, rep)
}

// slugFree answers 409 and reports false when the slug cannot be the
// project's: the project is known under another slug, or another project
// with repositories holds it (taking it would move their clone urls).
func (a *api) slugFree(w http.ResponseWriter, r *http.Request, projectID, slug string) bool {
	ctx := r.Context()
	if p, err := a.rows.Project(ctx, projectID); err == nil && p.ID == projectID && p.Slug != slug {
		fail(w, http.StatusConflict, "slug-mismatch", "This host knows the project under the slug '"+p.Slug+"'.")
		return false
	} else if err != nil && !errors.Is(err, repositories.ErrNoProject) {
		a.d.Fail(w, r, "read a project", err)
		return false
	}
	other, err := a.rows.Project(ctx, slug)
	switch {
	case errors.Is(err, repositories.ErrNoProject) || err == nil && other.ID == projectID:
		return true
	case err != nil:
		a.d.Fail(w, r, "read a project", err)
		return false
	}
	rows, err := a.rows.ListProject(ctx, other.ID)
	if err != nil {
		a.d.Fail(w, r, "list a project's repository rows", err)
		return false
	}
	if len(rows) > 0 {
		fail(w, http.StatusConflict, "slug-taken", "Another project with repositories holds the slug '"+slug+"'.")
		return false
	}
	return true
}

type deleteAllBody struct {
	Confirm *string `json:"confirm"`
}

type deletedResponse struct {
	// Repositories are the names of the deleted repositories, the wrapper
	// last; null for one that had none.
	Repositories []*string `json:"repositories"`
}

// deleteAll deletes every repository of the project, its wrapper last:
// bares, names and rows (qits-projects' project delete, which runs
// deleteInternal on each). The body must name the project's slug in
// confirm. It refuses, and deletes nothing, while something this host can
// see still uses one of them: a remote sign-in terminal, or another
// project's wrapper whose .gitmodules points at it. Repositories of other
// projects are never touched.
func (a *api) deleteAll(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := a.project(w, r)
	if !ok {
		return
	}
	var body deleteAllBody
	if !decode(w, r, &body) {
		return
	}
	if body.Confirm == nil || *body.Confirm != p.Slug {
		fail(w, http.StatusBadRequest, "confirmation-mismatch", "confirm must be the project's slug, '"+p.Slug+"', to delete every repository of it.")
		return
	}
	rows, err := a.rows.ListProject(ctx, p.ID)
	if err != nil {
		a.d.Fail(w, r, "list a project's repository rows", err)
		return
	}
	if why, err := a.referenced(ctx, p, rows); err != nil {
		a.d.Fail(w, r, "look for what uses a project's repositories", err)
		return
	} else if why != "" {
		fail(w, http.StatusConflict, "still-referenced", why)
		return
	}
	// The wrapper last: while a delete is cut short, the project root stays.
	rank := func(r repositories.Repository) int {
		if same(r.Archetype, ptr(repositories.WrapperArchetype)) {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(rows, func(x, y repositories.Repository) int { return rank(x) - rank(y) })
	out := deletedResponse{Repositories: []*string{}}
	for _, rep := range rows {
		if _, err := a.d.Repos.Delete(rep.ID); err != nil {
			a.d.Fail(w, r, "delete a bare repository", err)
			return
		}
		if err := a.d.Names.Purge(ctx, rep.ID); err != nil {
			a.d.Fail(w, r, "forget a repository's names", err)
			return
		}
		if err := a.rows.Delete(ctx, rep.ID); err != nil && !errors.Is(err, repositories.ErrNotFound) {
			a.d.Fail(w, r, "delete a repository row", err)
			return
		}
		out.Repositories = append(out.Repositories, rep.Name)
	}
	app.JSON(w, http.StatusOK, out)
}

// referenced says what this host can see still using one of rows, or ""
// when nothing does: a live remote sign-in terminal, or an entry of
// another project's wrapper .gitmodules whose url, folded against that
// wrapper's clone url, is one of these repositories' clone urls on a qits
// git host (/git/<slug>/<name> or /git/<id>). Another wrapper whose
// .gitmodules cannot be read refers to nothing.
func (a *api) referenced(ctx context.Context, p repositories.Project, rows []repositories.Repository) (string, error) {
	targets := map[string]string{}
	for _, rep := range rows {
		if a.d.SignIn != nil && a.d.SignIn.Live(rep.ID) {
			return "A remote sign-in terminal is open on repository " + rep.ID + "; close it first.", nil
		}
		targets["/git/"+rep.ID] = rep.ID
		for _, n := range rep.Names {
			targets["/git/"+p.Slug+"/"+n] = rep.ID
		}
	}
	all, err := a.rows.List(ctx)
	if err != nil {
		return "", err
	}
	for _, other := range all {
		if other.ProjectID == p.ID || !same(other.Archetype, ptr(repositories.WrapperArchetype)) || other.CloneURL == nil {
			continue
		}
		repo, err := a.d.Repos.Open(other.ID)
		if err != nil {
			return "", err
		}
		if repo == nil {
			continue
		}
		content, _, err := wrapper.Gitmodules(ctx, repo, wrapper.BranchOf(other))
		if err != nil && !errors.Is(err, wrapper.ErrMalformed) && !errors.Is(err, wrapper.ErrNotAFile) && !errors.Is(err, wrapper.ErrTooLarge) {
			return "", err
		}
		entries, perr := wrapper.Parse(content)
		if err != nil || perr != nil {
			a.d.Log.Warn("could not read another project's wrapper .gitmodules; it refers to nothing", "repository", other.ID)
			continue
		}
		for _, e := range entries {
			if id, ok := targets[hostPath(wrapper.ResolveURL(*other.CloneURL, e.URL))]; ok {
				return "Repository " + id + " is a submodule of another project's wrapper (" + show(other.Name) + ", entry '" + e.Name + "'); remove it there first.", nil
			}
		}
	}
	return "", nil
}

// hostPath is u's /git/… path on a qits git host, without a trailing /
// or .git, or "".
func hostPath(u string) string {
	if !wrapper.HostURL(u) {
		return ""
	}
	i := strings.Index(u, "://")
	path := u[i+3:]
	path = path[strings.IndexByte(path, '/'):]
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	return path
}
