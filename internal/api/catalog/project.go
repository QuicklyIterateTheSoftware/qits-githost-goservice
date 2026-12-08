package catalog

import (
	"context"
	"errors"
	"net/http"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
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
	if a.follows(w) {
		return
	}
	p, ok := a.project(w, r)
	if !ok || !desk(w, r, p.ID) {
		return
	}
	if rep, found, err := a.named(ctx, p.ID, repositories.AgentConfigName); err != nil {
		a.d.Fail(w, "read the agent configuration repository", err)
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
		a.d.Fail(w, "create the agent configuration repository", err)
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
