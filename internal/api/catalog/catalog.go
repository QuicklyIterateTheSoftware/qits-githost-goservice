// Package catalog is the githost as the writer of repositories (qits-3385,
// epic qits-3368): qits-projects' repository writes and the reconcile of a
// project's rows against its wrapper's .gitmodules, moved here.
//
//	POST   /githost/api/projects/{project}/repositories             create a blank repository in the project and its wrapper
//	POST   /githost/api/projects/{project}/repositories/adopt       register a repository this host already holds (qits:system)
//	POST   /githost/api/projects/{project}/repositories/reconcile   bring the rows in line with the wrapper
//	POST   /githost/api/projects/{project}/agent-config-repository  the project's qits-agent-config, made when missing
//	POST   /githost/api/projects/{project}/wrapper-repository        make a new project's wrapper
//	DELETE /githost/api/projects/{project}/repositories             delete every repository of a project
//	PATCH  /githost/api/repositories/{repoId}                       rename
//	PUT    /githost/api/repositories/{repoId}/main-branch           set the main branch
//	DELETE /githost/api/repositories/{repoId}                       delete the row, its names and its bare
//	DELETE /githost/api/repositories/{repoId}/branches?branch=      a person deletes a branch
//
// The paths are qits-projects' under /githost/api. Until the cutover
// (qits-3388) qits-projects writes the rows and this host follows it; while
// the follow runs (QITS_GITHOST_FOLLOW_ENABLED=true) every API here answers
// 409 and writes nothing.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// maxBody caps a request body.
const maxBody = 64 << 10

// Twins decides whether a backup twin may be stored for a repository (as
// qits-projects' BackupTwinCheck: a twin that does not answer is refused).
// Every path that stores a backup url asks it first: create, adopt and the
// reconcile. qits-projects asks only on create. *forge.TwinCheck is the
// one Register uses.
type Twins interface {
	// Admit returns nil when url may be stored; its error is the refusal
	// a person reads.
	Admit(ctx context.Context, projectID, url, name string) error
}

type api struct {
	d      *app.Deps
	rows   *repositories.Rows
	writer *wrapper.Writer
	twins  Twins
}

// Register adds the routes with the forge's twin check: the twin must
// answer `git ls-remote` with the backup's own credential.
func Register(mux app.Mux, d *app.Deps) {
	RegisterWith(&forge.TwinCheck{Git: d.Forge, Enabled: d.Config.Backup.Enabled, Timeout: d.Config.Backup.TwinCheckTimeout})(mux, d)
}

// RegisterWith returns Register with twins as the backup twin check.
func RegisterWith(twins Twins) server.Routes {
	return func(mux app.Mux, d *app.Deps) {
		a := &api{
			d:      d,
			rows:   &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL},
			writer: &wrapper.Writer{Ident: wrapper.Ident{Name: d.Config.AuthorName, Email: d.Config.AuthorEmail}, Announcer: d.Announcer},
			twins:  twins,
		}
		// The roles are qits-projects' routes', and qits:system (Require
		// always admits it).
		people := d.Auth.Require(access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole)
		creators := d.Auth.Require(access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.AgentRole)
		admins := d.Auth.Require(access.AdminRole, access.AdminAgentRole)
		machine := d.Auth.Require(access.MachineRole)
		mux.Handle("POST /githost/api/projects/{project}/repositories", creators(http.HandlerFunc(a.create)))
		mux.Handle("POST /githost/api/projects/{project}/repositories/adopt", machine(http.HandlerFunc(a.adopt)))
		mux.Handle("POST /githost/api/projects/{project}/repositories/reconcile", people(http.HandlerFunc(a.reconcile)))
		mux.Handle("POST /githost/api/projects/{project}/agent-config-repository", creators(http.HandlerFunc(a.ensureAgentConfig)))
		mux.Handle("POST /githost/api/projects/{project}/wrapper-repository", admins(http.HandlerFunc(a.createWrapper)))
		mux.Handle("DELETE /githost/api/projects/{project}/repositories", admins(http.HandlerFunc(a.deleteAll)))
		mux.Handle("PATCH /githost/api/repositories/{repoId}", people(http.HandlerFunc(a.rename)))
		mux.Handle("PUT /githost/api/repositories/{repoId}/main-branch", people(http.HandlerFunc(a.setMainBranch)))
		mux.Handle("DELETE /githost/api/repositories/{repoId}", admins(http.HandlerFunc(a.delete)))
		mux.Handle("DELETE /githost/api/repositories/{repoId}/branches", admins(http.HandlerFunc(a.deleteBranch)))
	}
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

// FollowsDetail is the 409's detail while the follow runs.
const FollowsDetail = "qits-projects still owns repositories; the githost follows it"

// follows answers 409 and reports true while the follow runs: qits-projects
// is the writer until the cutover.
func (a *api) follows(w http.ResponseWriter) bool {
	if a.d.Config.Follow.Enabled {
		fail(w, http.StatusConflict, "githost-follows", FollowsDetail)
		return true
	}
	return false
}

// desk answers 403 and reports false for a delivery desk acting outside its
// own project (qits-projects' AgentAccess.requireDeskProject).
func desk(w http.ResponseWriter, r *http.Request, projectID string) bool {
	id := access.From(r.Context())
	if id.IsDesk() && !id.CoversProject(projectID) {
		fail(w, http.StatusForbidden, "forbidden", "The delivery desk may act only in its own project, and this belongs to another.")
		return false
	}
	return true
}

// decode reads a JSON object body of at most maxBody bytes into v; it
// answers 400 itself and reports false when it cannot.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		badRequest(w, fmt.Sprintf("the body could not be read (at most %d bytes): %v", maxBody, err))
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

// project resolves the {project} path value, answering 404 itself.
func (a *api) project(w http.ResponseWriter, r *http.Request) (repositories.Project, bool) {
	p, err := a.rows.Project(r.Context(), r.PathValue("project"))
	switch {
	case errors.Is(err, repositories.ErrNoProject):
		fail(w, http.StatusNotFound, "no-such-project", "")
		return p, false
	case err != nil:
		a.d.Fail(w, "read a project", err)
		return p, false
	}
	return p, true
}

// row reads the {repoId} row, answering 400 or 404 itself.
func (a *api) row(w http.ResponseWriter, r *http.Request) (repositories.Repository, bool) {
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return repositories.Repository{}, false
	}
	rep, err := a.rows.Get(r.Context(), id)
	switch {
	case errors.Is(err, repositories.ErrNotFound):
		fail(w, http.StatusNotFound, "no-such-repository", "")
		return rep, false
	case err != nil:
		a.d.Fail(w, "read a repository row", err)
		return rep, false
	}
	return rep, true
}

// catalogOf is a project's wrapper row and bare, and its .gitmodules at the
// wrapper's main branch. wrapperRow is nil for a project without a wrapper
// on this host.
type catalogOf struct {
	wrapperRow *repositories.Repository
	repo       *gitrepo.Repo
	branch     string
	content    string
	entries    []wrapper.Entry
}

// readCatalog reads the project's wrapper and its catalog. A .gitmodules
// that cannot be read as one is a 422 it answers itself.
func (a *api) readCatalog(w http.ResponseWriter, ctx context.Context, rows []repositories.Repository) (catalogOf, bool) {
	c := catalogOf{wrapperRow: wrapper.WrapperOf(rows)}
	if c.wrapperRow == nil {
		return c, true
	}
	c.repo = a.d.Repos.Open(c.wrapperRow.ID)
	if c.repo == nil {
		c.wrapperRow = nil
		return c, true
	}
	c.branch = wrapper.BranchOf(*c.wrapperRow)
	content, _, err := wrapper.Gitmodules(ctx, c.repo, c.branch)
	if err == nil {
		c.content = content
		c.entries, err = wrapper.Parse(content)
	}
	if a.unreadable(w, err) {
		return c, false
	}
	return c, true
}

// unreadable answers a .gitmodules that cannot be read: 422 when it is not
// one this host reads, 500 for a fault. It reports whether it answered.
func (a *api) unreadable(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, wrapper.ErrMalformed), errors.Is(err, wrapper.ErrNotAFile), errors.Is(err, wrapper.ErrTooLarge):
		fail(w, http.StatusUnprocessableEntity, "malformed-gitmodules", "The wrapper's .gitmodules cannot be read: "+err.Error())
	default:
		a.d.Fail(w, "read the wrapper's .gitmodules", err)
	}
	return true
}

// declaring returns the entry of the catalog that declares rep: by one of
// its names, or by its path's last segment.
func (c catalogOf) declaring(rep repositories.Repository) (wrapper.Entry, bool) {
	for _, e := range c.entries {
		for _, n := range rep.Names {
			if e.Name == n || (e.Path != "" && wrapper.Base(e.Path) == n) {
				return e, true
			}
		}
	}
	return wrapper.Entry{}, false
}

// commitFailed answers a wrapper commit that did not go through.
func (a *api) commitFailed(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, wrapper.ErrMoved):
		fail(w, http.StatusConflict, "wrapper-moved", "The wrapper's main branch kept moving under the commit; try again.")
	case errors.Is(err, wrapper.ErrNoBranch):
		fail(w, http.StatusConflict, "wrapper-without-branch", "The wrapper repository has no commit on its main branch to commit onto.")
	case errors.Is(err, wrapper.ErrNameTaken), errors.Is(err, wrapper.ErrPathTaken):
		fail(w, http.StatusConflict, "wrapper-entry-taken", err.Error())
	default:
		a.unreadable(w, err)
	}
}

func ptr(s string) *string { return &s }
