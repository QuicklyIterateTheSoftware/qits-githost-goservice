// Package records is the repository rows' API (qits-3383): the reads
// qits-projects serves under /repositories today, and the writes its follow
// and the cutover use.
//
//	GET    /githost/api/repository-records                           every row
//	GET    /githost/api/repository-records/{repoId}                  one row
//	PUT    /githost/api/repository-records/{repoId}                  write a whole row (qits:system)
//	DELETE /githost/api/repository-records/{repoId}                  delete a row (qits:system)
//	PUT    /githost/api/repository-records/{repoId}/short-slug       set the short slug (qits:admin, qits:system)
//	GET    /githost/api/projects/{project}/repositories              a project's rows
//	GET    /githost/api/projects/{project}/repositories/{repoName}   the row a name addresses
//	GET    /githost/api/repository-follow                            the follow's state (qits-3384)
//
// /githost/api/repositories/{repoId} is the bare's own read (browse), so the
// rows have a path of their own. {project} is a project id or slug.
package records

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/follow"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/shortslug"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

const (
	prefix  = "/githost/api/repository-records"
	maxBody = 1 << 20
)

// AdminRole may set a short slug besides qits:system.
const AdminRole = "qits:admin"

type api struct {
	d    *app.Deps
	rows *repositories.Rows
}

// Register adds the routes. The reads take the roles qits-projects' reads
// take: the list and one row BrowseRoles, the name lookup qits:system and
// qits:agent.
func Register(mux app.Mux, d *app.Deps) {
	a := &api{d: d, rows: &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL}}
	read := d.Auth.Require(access.BrowseRoles...)
	byName := d.Auth.Require(access.MachineRole, access.AgentRole)
	machine := d.Auth.Require(access.MachineRole)
	admin := d.Auth.Require(AdminRole, access.MachineRole)
	mux.Handle("GET "+prefix, read(http.HandlerFunc(a.list)))
	mux.Handle("GET "+prefix+"/{repoId}", read(http.HandlerFunc(a.get)))
	mux.Handle("PUT "+prefix+"/{repoId}", machine(http.HandlerFunc(a.upsert)))
	mux.Handle("DELETE "+prefix+"/{repoId}", machine(http.HandlerFunc(a.delete)))
	mux.Handle("PUT "+prefix+"/{repoId}/short-slug", admin(http.HandlerFunc(a.setShortSlug)))
	mux.Handle("GET /githost/api/projects/{project}/repositories", read(http.HandlerFunc(a.listProject)))
	mux.Handle("GET /githost/api/projects/{project}/repositories/{repoName}", byName(http.HandlerFunc(a.byName)))
	mux.Handle("GET /githost/api/repository-follow", read(http.HandlerFunc(a.follow)))
}

// followResponse is the follow's state: whether it runs, and when its last
// reconcile went through. The cutover checks it is current.
type followResponse struct {
	Enabled       bool           `json:"enabled"`
	LastSuccessAt *string        `json:"lastSuccessAt"`
	LastAttemptAt *string        `json:"lastAttemptAt"`
	LastError     *string        `json:"lastError"`
	Last          *follow.Counts `json:"last"`
}

func (a *api) follow(w http.ResponseWriter, _ *http.Request) {
	out := followResponse{Enabled: a.d.Follow != nil}
	st := a.d.Follow.Status()
	instant := func(t time.Time) *string {
		if t.IsZero() {
			return nil
		}
		v := events.JavaInstant(t)
		return &v
	}
	out.LastSuccessAt, out.LastAttemptAt = instant(st.LastSuccess), instant(st.LastAttempt)
	if st.LastError != "" {
		// The detail may name addresses; it stays in the service log.
		failed := "the last reconcile failed; see the service log"
		out.LastError = &failed
	}
	if !st.LastSuccess.IsZero() {
		out.Last = &st.Last
	}
	app.JSON(w, http.StatusOK, out)
}

type errorBody struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

func fail(w http.ResponseWriter, status int, code, detail string) {
	app.JSON(w, status, errorBody{code, detail})
}

func badRequest(w http.ResponseWriter, detail string) {
	fail(w, http.StatusBadRequest, "bad-request", detail)
}

const noSuchRepository = "no-such-repository"

type listResponse struct {
	Repositories []catalogueRow `json:"repositories"`
}

// catalogueRow is a row of the platform-wide list: the row, then whether
// its project's wrapper declares it (qits-projects' listRepositories
// declared, qits-1695).
type catalogueRow struct {
	repositories.Repository
	Declared bool `json:"declared"`
}

// projectListResponse is a project's rows, then the same rows as
// qits-projects' project list answers them: each with whether the wrapper
// declares it, and the wrapper's catalog (null for a project without a
// wrapper on this host).
type projectListResponse struct {
	Repositories []repositories.Repository `json:"repositories"`
	Entries      []projectEntry            `json:"entries"`
	Wrapper      *wrapper.View             `json:"wrapper"`
}

type projectEntry struct {
	Repository repositories.Repository `json:"repository"`
	Declared   bool                    `json:"declared"`
}

type oneResponse struct {
	Repository repositories.Repository `json:"repository"`
}

type resolvedResponse struct {
	RepositoryID string                  `json:"repositoryId"`
	Repository   repositories.Repository `json:"repository"`
}

// list answers every row with whether its project's wrapper declares it.
// Each project's catalog is read once, from the rows of that project.
func (a *api) list(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, err := a.rows.List(ctx)
	if err != nil {
		a.d.Fail(w, "list repository rows", err)
		return
	}
	byProject := map[string][]repositories.Repository{}
	for _, rep := range list {
		byProject[rep.ProjectID] = append(byProject[rep.ProjectID], rep)
	}
	views := map[string]*wrapper.View{}
	for projectID, rows := range byProject {
		views[projectID] = a.view(ctx, rows)
	}
	out := listResponse{Repositories: make([]catalogueRow, 0, len(list))}
	for _, rep := range list {
		out.Repositories = append(out.Repositories, catalogueRow{rep, wrapper.Declares(views[rep.ProjectID], rep.ID, rep.Archetype)})
	}
	app.JSON(w, http.StatusOK, out)
}

// view reads the catalog of the project whose rows these are; nil for a
// project without a wrapper. A catalog that cannot be read is no reason to
// fail a list: its rows are listed as declared, as qits-projects lists
// them.
func (a *api) view(ctx context.Context, rows []repositories.Repository) *wrapper.View {
	wr := wrapper.WrapperOf(rows)
	if wr == nil {
		return nil
	}
	resolve := func(ctx context.Context, name string) (string, bool, error) {
		return a.d.Names.Resolve(ctx, wr.ProjectID, name)
	}
	v, err := wrapper.BuildView(ctx, a.d.Repos, *wr, resolve)
	if err != nil {
		a.d.Log.Warn("could not read the wrapper's catalog; listing the rows without it", "repository", wr.ID, "error", err)
	}
	return v
}

func (a *api) listProject(w http.ResponseWriter, r *http.Request) {
	list, err := a.rows.ListProject(r.Context(), r.PathValue("project"))
	if err != nil {
		a.d.Fail(w, "list a project's repository rows", err)
		return
	}
	out := projectListResponse{Repositories: list, Entries: []projectEntry{}, Wrapper: a.view(r.Context(), list)}
	for _, rep := range list {
		out.Entries = append(out.Entries, projectEntry{rep, wrapper.Declares(out.Wrapper, rep.ID, rep.Archetype)})
	}
	app.JSON(w, http.StatusOK, out)
}

// id reads the repoId path value; it answers 400 itself and returns "" when
// the id is malformed.
func id(w http.ResponseWriter, r *http.Request) string {
	v := r.PathValue("repoId")
	if !gitrepo.ValidID(v) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return ""
	}
	return v
}

func (a *api) get(w http.ResponseWriter, r *http.Request) {
	repoID := id(w, r)
	if repoID == "" {
		return
	}
	rep, err := a.rows.Get(r.Context(), repoID)
	if errors.Is(err, repositories.ErrNotFound) {
		fail(w, http.StatusNotFound, noSuchRepository, "")
		return
	}
	if err != nil {
		a.d.Fail(w, "read a repository row", err)
		return
	}
	app.JSON(w, http.StatusOK, oneResponse{rep})
}

// byName answers the row a project-scoped name addresses. A .git suffix on
// the name is dropped, as a relative submodule url carries one.
func (a *api) byName(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(r.PathValue("repoName"), ".git")
	rep, err := a.rows.Resolve(r.Context(), a.d.Names, r.PathValue("project"), name)
	if errors.Is(err, repositories.ErrNotFound) {
		fail(w, http.StatusNotFound, noSuchRepository, "")
		return
	}
	if err != nil {
		a.d.Fail(w, "resolve a repository name", err)
		return
	}
	app.JSON(w, http.StatusOK, resolvedResponse{rep.ID, rep})
}

func (a *api) delete(w http.ResponseWriter, r *http.Request) {
	repoID := id(w, r)
	if repoID == "" {
		return
	}
	err := a.rows.Delete(r.Context(), repoID)
	if errors.Is(err, repositories.ErrNotFound) {
		fail(w, http.StatusNotFound, noSuchRepository, "")
		return
	}
	if err != nil {
		a.d.Fail(w, "delete a repository row", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type shortSlugBody struct {
	ShortSlug *string `json:"shortSlug"`
}

func (a *api) setShortSlug(w http.ResponseWriter, r *http.Request) {
	repoID := id(w, r)
	if repoID == "" {
		return
	}
	var body shortSlugBody
	if !decode(w, r, &body) {
		return
	}
	if body.ShortSlug == nil || !shortslug.Valid(*body.ShortSlug) {
		badRequest(w, "shortSlug must be 4 to 6 lowercase letters")
		return
	}
	err := a.rows.SetShortSlug(r.Context(), repoID, *body.ShortSlug)
	switch {
	case errors.Is(err, repositories.ErrNotFound):
		fail(w, http.StatusNotFound, noSuchRepository, "")
		return
	case errors.Is(err, repositories.ErrSlugTaken):
		fail(w, http.StatusConflict, "short-slug-taken", "another repository holds the short slug "+*body.ShortSlug)
		return
	case err != nil:
		a.d.Fail(w, "set a short slug", err)
		return
	}
	a.answer(w, r, http.StatusOK, repoID)
}

// answer reads the row back and sends it.
func (a *api) answer(w http.ResponseWriter, r *http.Request, status int, repoID string) {
	rep, err := a.rows.Get(r.Context(), repoID)
	if err != nil {
		a.d.Fail(w, "read a repository row", err)
		return
	}
	app.JSON(w, status, oneResponse{rep})
}

// upsertBody is a whole row as a writer states it.
type upsertBody struct {
	ProjectID     *string     `json:"projectId"`
	ProjectSlug   *string     `json:"projectSlug"`
	Name          *string     `json:"name"`
	MainBranch    *string     `json:"mainBranch"`
	Archetype     *string     `json:"archetype"`
	Component     *string     `json:"component"`
	BackupURL     *string     `json:"backupUrl"`
	Archived      bool        `json:"archived"`
	ConfigWarning *string     `json:"configWarning"`
	LastBackup    *backupBody `json:"lastBackup"`
	Names         *[]string   `json:"names"`
	NamesRevision *int64      `json:"namesRevision"`
}

type backupBody struct {
	Outcome *string    `json:"outcome"`
	At      *time.Time `json:"at"`
	Detail  *string    `json:"detail"`
}

func (a *api) upsert(w http.ResponseWriter, r *http.Request) {
	repoID := id(w, r)
	if repoID == "" {
		return
	}
	var body upsertBody
	if !decode(w, r, &body) {
		return
	}
	in, problem := body.input()
	if problem != "" {
		badRequest(w, problem)
		return
	}
	created, err := a.rows.Upsert(r.Context(), repoID, in)
	if err != nil {
		a.d.Fail(w, "write a repository row", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	a.answer(w, r, status, repoID)
}

// input checks the body and returns the row it states, or what is wrong.
func (b upsertBody) input() (repositories.Input, string) {
	in := repositories.Input{
		Name: b.Name, MainBranch: b.MainBranch, Archetype: b.Archetype, Component: b.Component,
		BackupURL: b.BackupURL, Archived: b.Archived, ConfigWarning: b.ConfigWarning,
	}
	switch {
	case !filled(b.ProjectID, 64):
		return in, "projectId must be a non-blank string of at most 64 characters"
	case !filled(b.ProjectSlug, names.MaxNameLength):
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
	in.ProjectID, in.ProjectSlug = *b.ProjectID, *b.ProjectSlug
	if lb := b.LastBackup; lb != nil {
		if lb.Outcome == nil || !repositories.ValidBackupOutcome(*lb.Outcome) {
			return in, "lastBackup.outcome must be one of " + strings.Join(repositories.BackupOutcomes, ", ")
		}
		if lb.Detail != nil && len([]rune(*lb.Detail)) > 1000 {
			return in, "lastBackup.detail must be at most 1000 characters"
		}
		in.LastBackup = &repositories.BackupInput{Outcome: *lb.Outcome, At: lb.At, Detail: lb.Detail}
	}
	switch {
	case b.Names == nil && b.NamesRevision != nil:
		return in, "namesRevision goes with names"
	case b.Names != nil:
		if b.NamesRevision == nil || *b.NamesRevision < 0 {
			return in, "names need a namesRevision, an integer >= 0"
		}
		for _, n := range *b.Names {
			if !names.Valid(n) {
				return in, "every name must be a valid repository name"
			}
		}
		if b.Name != nil && !slices.Contains(*b.Names, *b.Name) {
			return in, "name must be one of names"
		}
		in.Names = append([]string{}, *b.Names...)
		in.NamesRevision = *b.NamesRevision
	}
	return in, ""
}

func filled(s *string, max int) bool {
	return s != nil && strings.TrimSpace(*s) != "" && len([]rune(*s)) <= max
}

// decode reads a JSON object body into v; it answers 400 itself and reports
// false when it cannot.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		badRequest(w, "the body could not be read: "+err.Error())
		return false
	}
	if t := strings.TrimSpace(string(raw)); t == "" || t[0] != '{' {
		badRequest(w, "the body must be a JSON object")
		return false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		badRequest(w, "the body is not valid JSON: "+err.Error())
		return false
	}
	return true
}
