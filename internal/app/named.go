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
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// namedRoutes are the routes whose {repoId} is also a repository's name.
const namedRoutes = " /githost/api/repositories/{repoId}"

// nameForm is what a repository's name, a project's slug and an id look like.
var nameForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}(\.[A-Za-z0-9_-]{1,64}){0,3}$`)

// ResolveRepository puts the repository's id in the place of the name the
// request gives as {repoId} (access.Authenticator.Resolve). The query
// parameter project, a slug or an id, says whose repository it is.
//
// What has the form of an id is only ever an id, so no name can stand for
// another repository's id; without a project it costs no query.
func (d *Deps) ResolveRepository(r *http.Request) error {
	if !strings.Contains(r.Pattern, namedRoutes) {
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
		if !errors.As(err, &unresolved) && !errors.Is(err, context.Canceled) {
			d.Log.Error("look up a repository by its name failed", "error", err)
		}
		return err
	}
	r.SetPathValue("repoId", id)
	return nil
}

func unresolved(status int, code, format string, args ...any) error {
	return &access.Unresolved{Status: status, Code: code, Detail: fmt.Sprintf(format, args...)}
}

const noSuchRepository = "no-such-repository"

// repositoryOf is the project's repository with this name or id.
func (d *Deps) repositoryOf(ctx context.Context, project, ref string) (string, error) {
	noProject := unresolved(http.StatusNotFound, "no-such-project", "No project has the slug or id %.100q.", project)
	if !nameForm.MatchString(project) {
		return "", noProject
	}
	p, err := (&repositories.Rows{DB: d.DB}).Project(ctx, project)
	if errors.Is(err, repositories.ErrNoProject) {
		return "", noProject
	}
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
