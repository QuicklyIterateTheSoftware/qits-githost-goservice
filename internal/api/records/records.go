// Package records is the repository rows' API (qits-3383): the reads
// qits-projects used to serve under /repositories, and the writes qits:system
// makes.
//
//	GET    /githost/api/repository-records                           every row
//	GET    /githost/api/repository-records/{repoId}                  one row
//	PUT    /githost/api/repository-records/{repoId}                  write a whole row (qits:system)
//	DELETE /githost/api/repository-records/{repoId}                  delete a row (qits:system)
//	PUT    /githost/api/repository-records/{repoId}/short-slug       set the short slug (qits:admin, qits:system)
//	GET    /githost/api/projects/{project}/repositories              a project's rows
//	GET    /githost/api/projects/{project}/repositories/{repoName}   the row a name addresses
//
// /githost/api/repositories/{repoId} is the bare's own read (browse), so the
// rows have a path of their own. {project} is a project's slug or id. {repoId}
// is a repository's name or id (app.Deps.ResolveRepository), but the id alone
// where the whole row is written: that may be a new one.
package records

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/shortslug"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

const (
	maxBody = 1 << 20
)

// AdminRole may set a short slug besides qits:system.
const AdminRole = "qits:admin"

type api struct {
	d    *app.Deps
	rows *repositories.Rows
	// renames refuses a rename while a release request is open.
	renames *archive.RenameCheck
}

// Register adds the routes. The reads take the roles qits-projects' reads
// take: the list and one row BrowseRoles, the name lookup qits:system and
// qits:agent.
func Register(mux app.Mux, d *app.Deps) {
	a := &api{d: d, rows: &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL}, renames: archive.NewRenameCheck(d)}
	apigen.RegisterRepositoryRecordsResource(mux, a, d.Gate(roles), d.Failed)
}

// roles are who may call the operations.
var roles = map[apicall.Operation][]string{
	apigen.OpListRepositoryRecords:        access.BrowseRoles,
	apigen.OpGetRepositoryRecord:          access.BrowseRoles,
	apigen.OpPutRepositoryRecord:          {access.MachineRole},
	apigen.OpDeleteRepositoryRecord:       {access.MachineRole},
	apigen.OpSetRepositoryShortSlug:       {AdminRole, access.MachineRole},
	apigen.OpListProjectRepositoryRecords: access.BrowseRoles,
	apigen.OpResolveRepositoryRecordName:  {access.MachineRole, access.AgentRole},
}

// The shapes of the API, as docs/openapi.yml has them.
type (
	projectListResponse = apigen.ProjectRepositoryList
	oneResponse         = apigen.RepositoryRowAnswer
	resolvedResponse    = apigen.RepositoryRowResolved
	listResponse        = apigen.RepositoryRowList
)

// unread is the sentence for a body that cannot be read.
const unread = "the body could not be read: "

const noSuchRepository = "no-such-repository"

// list answers every row with whether its project's wrapper declares it.
// Each project's catalog is read once, from the rows of that project.
func (a *api) list(ctx context.Context, call apigen.ListRepositoryRecordsCall) (none apigen.ListRepositoryRecordsAnswer, _ error) {
	list, err := a.rows.List(ctx)
	if err != nil {
		return none, app.Fault("list repository rows", err)
	}
	byProject := map[string][]repositories.Repository{}
	for _, rep := range list {
		byProject[rep.ProjectID] = append(byProject[rep.ProjectID], rep)
	}
	views := map[string]*apigen.WrapperView{}
	for projectID, rows := range byProject {
		views[projectID] = a.view(ctx, rows)
	}
	out := listResponse{Repositories: make([]apigen.RepositoryRowListRepositoriesItem, 0, len(list))}
	for _, rep := range list {
		row, err := rep.Listed(wrapper.Declares(views[rep.ProjectID], rep.ID, rep.Archetype))
		if err != nil {
			return none, app.Fault("list repository rows", err)
		}
		out.Repositories = append(out.Repositories, row)
	}
	return apigen.ListRepositoryRecords200(out), nil
}

// view reads the catalog of the project whose rows these are; nil for a
// project without a wrapper. A catalog that cannot be read is no reason to
// fail a list: its rows are listed as declared, as qits-projects lists
// them.
func (a *api) view(ctx context.Context, rows []repositories.Repository) *apigen.WrapperView {
	wr := wrapper.WrapperOf(rows)
	if wr == nil {
		return nil
	}
	resolve := func(ctx context.Context, name string) (string, bool, error) {
		return a.d.Names.Resolve(ctx, wr.ProjectID, name)
	}
	v, err := wrapper.BuildView(ctx, a.d.Repos, *wr, rows, resolve)
	if err != nil {
		a.d.Log.Warn("could not read the wrapper's catalog; listing the rows without it", "repository", wr.ID, "error", err)
	}
	return v
}

func (a *api) listProject(ctx context.Context, call apigen.ListProjectRepositoryRecordsCall) (none apigen.ListProjectRepositoryRecordsAnswer, _ error) {
	list, err := a.rows.ListProject(ctx, call.Project())
	if err != nil {
		return none, app.Fault("list a project's repository rows", err)
	}
	out := projectListResponse{Repositories: make([]apigen.RepositoryRow, 0, len(list)), Entries: []apigen.ProjectRepositoryListEntriesItem{}, Wrapper: a.view(ctx, list)}
	for _, rep := range list {
		row, err := rep.Row()
		if err != nil {
			return none, app.Fault("list a project's repository rows", err)
		}
		out.Repositories = append(out.Repositories, row)
		out.Entries = append(out.Entries, apigen.ProjectRepositoryListEntriesItem{Repository: row, Declared: wrapper.Declares(out.Wrapper, rep.ID, rep.Archetype)})
	}
	return apigen.ListProjectRepositoryRecords200(out), nil
}

// id reads the repoId path value; it answers 400 itself and returns "" when
// the id is malformed.
func id(v string) (string, error) {
	if !gitrepo.ValidID(v) {
		return "", app.BadRequest("repoId must match " + gitrepo.IDPattern)
	}
	return v, nil
}

func (a *api) get(ctx context.Context, call apigen.GetRepositoryRecordCall) (none apigen.GetRepositoryRecordAnswer, _ error) {
	repoID, err := id(call.RepoID())
	if err != nil {
		return none, err
	}
	rep, err := a.rows.Get(ctx, repoID)
	if errors.Is(err, repositories.ErrNotFound) {
		return none, app.Refuse(http.StatusNotFound, noSuchRepository, "")
	}
	if err != nil {
		return none, app.Fault("read a repository row", err)
	}
	row, err := rep.Row()
	if err != nil {
		return none, app.Fault("read a repository row", err)
	}
	return apigen.GetRepositoryRecord200(oneResponse{Repository: row}), nil
}

// byName answers the row a project-scoped name addresses. A .git suffix on
// the name is dropped, as a relative submodule url carries one.
func (a *api) byName(ctx context.Context, call apigen.ResolveRepositoryRecordNameCall) (none apigen.ResolveRepositoryRecordNameAnswer, _ error) {
	name := strings.TrimSuffix(call.RepoName(), ".git")
	rep, err := a.rows.Resolve(ctx, a.d.Names, call.Project(), name)
	if errors.Is(err, repositories.ErrNotFound) {
		return none, app.Refuse(http.StatusNotFound, noSuchRepository, "")
	}
	if err != nil {
		return none, app.Fault("resolve a repository name", err)
	}
	row, err := rep.Row()
	if err != nil {
		return none, app.Fault("resolve a repository name", err)
	}
	return apigen.ResolveRepositoryRecordName200(resolvedResponse{RepositoryID: rep.ID, Repository: row}), nil
}

func (a *api) delete(ctx context.Context, call apigen.DeleteRepositoryRecordCall) (none apigen.DeleteRepositoryRecordAnswer, _ error) {
	repoID, err := id(call.RepoID())
	if err != nil {
		return none, err
	}
	err = a.rows.Delete(ctx, repoID)
	if errors.Is(err, repositories.ErrNotFound) {
		return none, app.Refuse(http.StatusNotFound, noSuchRepository, "")
	}
	if err != nil {
		return none, app.Fault("delete a repository row", err)
	}
	return apigen.DeleteRepositoryRecord204(), nil
}

func (a *api) setShortSlug(ctx context.Context, call apigen.SetRepositoryShortSlugCall) (none apigen.SetRepositoryShortSlugAnswer, _ error) {
	repoID, err := id(call.RepoID())
	if err != nil {
		return none, err
	}
	body, err := app.Object(ctx, call.Body, maxBody, unread)
	if err != nil {
		return none, err
	}
	if !shortslug.Valid(body.ShortSlug) {
		return none, app.BadRequest("shortSlug must be 4 to 6 lowercase letters")
	}
	err = a.rows.SetShortSlug(ctx, repoID, body.ShortSlug)
	switch {
	case errors.Is(err, repositories.ErrNotFound):
		return none, app.Refuse(http.StatusNotFound, noSuchRepository, "")
	case errors.Is(err, repositories.ErrSlugTaken):
		return none, app.Refuse(http.StatusConflict, "short-slug-taken", "another repository holds the short slug "+body.ShortSlug)
	case err != nil:
		return none, app.Fault("set a short slug", err)
	}
	row, err := a.answer(ctx, repoID)
	if err != nil {
		return none, err
	}
	return apigen.SetRepositoryShortSlug200(row), nil
}

// answer reads the row back and sends it.
func (a *api) answer(ctx context.Context, repoID string) (oneResponse, error) {
	rep, err := a.rows.Get(ctx, repoID)
	if err != nil {
		return oneResponse{}, app.Fault("read a repository row", err)
	}
	row, err := rep.Row()
	if err != nil {
		return oneResponse{}, app.Fault("read a repository row", err)
	}
	return oneResponse{Repository: row}, nil
}

func (a *api) upsert(ctx context.Context, call apigen.PutRepositoryRecordCall) (none apigen.PutRepositoryRecordAnswer, _ error) {
	repoID, err := id(call.RepoID())
	if err != nil {
		return none, err
	}
	body, err := app.Object(ctx, call.Body, maxBody, unread)
	if err != nil {
		return none, err
	}
	in, problem := inputOf(body)
	if problem != "" {
		return none, app.BadRequest(problem)
	}
	if err := a.renames.Row(ctx, repoID, in); err != nil {
		return none, archive.Refused("check a rename", err)
	}
	created, err := a.rows.Upsert(ctx, repoID, in)
	if err != nil {
		return none, app.Fault("write a repository row", err)
	}
	row, err := a.answer(ctx, repoID)
	if err != nil {
		return none, err
	}
	if created {
		return apigen.PutRepositoryRecord201(row), nil
	}
	return apigen.PutRepositoryRecord200(row), nil
}

// input checks the body and returns the row it states, or what is wrong.
func inputOf(b apigen.RepositoryRowWrite) (repositories.Input, string) {
	in := repositories.Input{
		Name: b.Name, MainBranch: b.MainBranch, Archetype: b.Archetype, Component: b.Component,
		BackupURL: b.BackupURL, Archived: b.Archived != nil && *b.Archived, ConfigWarning: b.ConfigWarning,
	}
	switch {
	case !filled(&b.ProjectID, 64):
		return in, "projectId must be a non-blank string of at most 64 characters"
	case !filled(&b.ProjectSlug, names.MaxNameLength):
		return in, "projectSlug must be a non-blank string of at most 255 characters"
	case b.Name != nil && !names.Valid(*b.Name):
		return in, "name must be a valid repository name: not blank, at most 255 characters, no '/', no whitespace, no .git suffix"
	case b.MainBranch != nil && !filled(b.MainBranch, 255):
		return in, "mainBranch must be null or a non-blank string of at most 255 characters"
	case b.Archetype != nil && !repositories.ValidArchetype(*b.Archetype):
		return in, "archetype must be null or one of " + strings.Join(repositories.Archetypes, ", ")
	case b.Component != nil && !filled(b.Component, 255):
		return in, "component must be null or a non-blank string of at most 255 characters"
	case b.BackupURL != nil && !filled(b.BackupURL, 1000):
		return in, "backupUrl must be null or a non-blank string of at most 1000 characters"
	case b.ConfigWarning != nil && len([]rune(*b.ConfigWarning)) > 4000:
		return in, "configWarning must be at most 4000 characters"
	}
	in.ProjectID, in.ProjectSlug = b.ProjectID, b.ProjectSlug
	if lb := b.LastBackup; lb != nil {
		if !repositories.ValidBackupOutcome(lb.Outcome) {
			return in, "lastBackup.outcome must be one of " + strings.Join(repositories.BackupOutcomes, ", ")
		}
		if lb.Detail != nil && len([]rune(*lb.Detail)) > 1000 {
			return in, "lastBackup.detail must be at most 1000 characters"
		}
		in.LastBackup = &repositories.BackupInput{Outcome: lb.Outcome, At: lb.At, Detail: lb.Detail}
	}
	switch {
	case b.Names == nil && b.NamesRevision != nil:
		return in, "namesRevision goes with names"
	case b.Names != nil:
		if b.NamesRevision == nil || *b.NamesRevision < 0 {
			return in, "names need a namesRevision, an integer >= 0"
		}
		for _, n := range b.Names {
			if !names.Valid(n) {
				return in, "every name must be a valid repository name"
			}
		}
		if b.Name != nil && !slices.Contains(b.Names, *b.Name) {
			return in, "name must be one of names"
		}
		in.Names = append([]string{}, b.Names...)
		in.NamesRevision = *b.NamesRevision
	}
	return in, ""
}

func filled(s *string, max int) bool {
	return s != nil && strings.TrimSpace(*s) != "" && len([]rune(*s)) <= max
}
