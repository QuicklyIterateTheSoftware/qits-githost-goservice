package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// takesName reports whether the route's {repoId} is also a repository's name.
// The write of a whole row takes the id alone: the row may be a new one.
func takesName(pattern string) bool {
	return strings.Contains(pattern, " /githost/api/repositories/{repoId}") ||
		strings.Contains(pattern, " /githost/api/repository-records/{repoId}") && pattern != "PUT /githost/api/repository-records/{repoId}"
}

// nameForm is what a repository's name, a project's slug and an id look like.
var nameForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}(\.[A-Za-z0-9_-]{1,64}){0,3}$`)

// ResolveRepository puts the repository's id in the place of the name the
// request gives as {repoId} (access.Authenticator.Resolve). The query
// parameter project, a slug or an id, says whose repository it is.
//
// What has the form of an id is only ever an id, so no name can stand for
// another repository's id; without a project it costs no query.
func (d *Deps) ResolveRepository(r *http.Request) error {
	if !takesName(r.Pattern) {
		return nil
	}
	ref, project := r.PathValue("repoId"), strings.TrimSpace(r.URL.Query().Get("project"))
	var id string
	var err error
	switch {
	case project != "":
		id, err = d.repositoryOf(r.Context(), project, ref)
	case access.IsRepositoryID(ref) || !nameForm.MatchString(ref):
		return nil // the handler refuses what has no form
	default:
		id, err = d.repositoryNamed(r.Context(), ref)
	}
	if err != nil {
		var unresolved *access.Unresolved
		if !errors.As(err, &unresolved) {
			d.LogFailure(r.Context(), "look up a repository by its name failed", err)
		}
		return err
	}
	r.SetPathValue("repoId", id)
	return nil
}

// RepositoriesAsked are the ids of the repositories a list is asked for: refs
// are names and ids, project a slug or an id, "" for any. Without refs they
// are the project's. A ref that leads to no repository is left out, as the
// list leaves out what it does not hold; a project nobody has and a name that
// several projects have are a Refusal.
func (d *Deps) RepositoriesAsked(ctx context.Context, project string, refs []string) (map[string]bool, error) {
	ids := map[string]bool{}
	if project != "" && len(refs) == 0 {
		p, err := d.project(ctx, project)
		if err != nil {
			return nil, refusal(err)
		}
		list, err := d.Queries().RepositoriesOfProject(ctx, p.ID)
		if err != nil {
			return nil, refusal(err)
		}
		for _, id := range list {
			ids[id] = true
		}
		return ids, nil
	}
	for _, ref := range refs {
		var id string
		var err error
		switch {
		case project != "":
			id, err = d.repositoryOf(ctx, project, ref)
		case access.IsRepositoryID(ref):
			id = ref
		default:
			id, err = d.repositoryNamed(ctx, ref)
		}
		var none *access.Unresolved
		switch {
		case errors.As(err, &none) && none.Code == noSuchRepository:
		case errors.Is(err, gitrepo.ErrUnreadable):
			ids[ref] = true // an id that is no UUID; the list marks it
		case err != nil:
			return nil, refusal(err)
		default:
			ids[id] = true
		}
	}
	return ids, nil
}

// NamesNothing reports whether ref has the form of neither a repository's
// name nor its id.
func NamesNothing(ref string) bool { return !nameForm.MatchString(ref) }

// refusal is err as an operation's answer: a name that leads nowhere is a
// Refusal, anything else a Fault.
func refusal(err error) error {
	var u *access.Unresolved
	if errors.As(err, &u) {
		return Refuse(u.Status, u.Code, u.Detail)
	}
	return Fault("look up a repository by its name", err)
}

func unresolved(status int, code, format string, args ...any) error {
	return &access.Unresolved{Status: status, Code: code, Detail: fmt.Sprintf(format, args...)}
}

const noSuchRepository = "no-such-repository"

// project is the project with this slug or id.
func (d *Deps) project(ctx context.Context, project string) (repositories.Project, error) {
	none := unresolved(http.StatusNotFound, "no-such-project", "No project has the slug or id %.100q.", project)
	if !nameForm.MatchString(project) {
		return repositories.Project{}, none
	}
	p, err := (&repositories.Rows{DB: d.DB}).Project(ctx, project)
	if errors.Is(err, repositories.ErrNoProject) {
		return p, none
	}
	return p, err
}

// repositoryOf is the project's repository with this name or id.
func (d *Deps) repositoryOf(ctx context.Context, project, ref string) (string, error) {
	p, err := d.project(ctx, project)
	if err != nil {
		return "", err
	}
	none := unresolved(http.StatusNotFound, noSuchRepository, "Project %s has no repository %.100q.", p.Slug, ref)
	if !nameForm.MatchString(ref) {
		return "", none
	}
	q := d.Queries()
	if !access.IsRepositoryID(ref) {
		id, err := q.ResolveByProjectID(ctx, store.ResolveByProjectIDParams{ProjectID: p.ID, Name: ref})
		if !errors.Is(err, pgx.ErrNoRows) {
			return id, err
		}
	}
	row, err := q.GetRepository(ctx, ref)
	switch {
	case err == nil && row.ProjectID == p.ID:
		return ref, nil
	case err == nil:
		return "", none
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	}
	// A repository can have names before it has a row.
	held, err := q.GetNamesRevision(ctx, ref)
	switch {
	case err == nil && held.ProjectID == p.ID:
		return ref, nil
	case err == nil || errors.Is(err, pgx.ErrNoRows):
		return "", none
	}
	return "", err
}

// repositoryNamed is the one repository of all projects with this name. An
// id that is no UUID stays the id it is.
func (d *Deps) repositoryNamed(ctx context.Context, ref string) (string, error) {
	repo, unreadable := d.Repos.Open(ref)
	if repo != nil {
		return ref, nil
	}
	q := d.Queries()
	if _, err := q.GetRepository(ctx, ref); !errors.Is(err, pgx.ErrNoRows) {
		return ref, err
	}
	if unreadable != nil {
		return "", unreadable // it may be this id, so it is no other's name
	}
	found, err := q.RepositoriesNamed(ctx, ref)
	if err != nil {
		return "", err
	}
	switch len(found) {
	case 0:
		return "", unresolved(http.StatusNotFound, noSuchRepository, "No repository has the name or id %.100q.", ref)
	case 1:
		return found[0].RepositoryID, nil
	}
	var in []string
	for _, f := range found {
		in = append(in, f.Project)
	}
	return "", unresolved(http.StatusConflict, "ambiguous-repository",
		"Several projects have a repository %q: %s. Name its project too.", ref, strings.Join(in, ", "))
}
