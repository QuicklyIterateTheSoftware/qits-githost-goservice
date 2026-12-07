// Package backups is the githost as the keeper of every repository's
// backup twin on its outside forge (qits-3386, epic qits-3368):
// qits-projects' backup APIs, moved here.
//
//	POST /githost/api/repositories/{repoId}/backup-sync                 back the repository up now
//	POST /githost/api/projects/{project}/repositories/backup-sync       back every repository of the project up now
//	POST /githost/api/repositories/{repoId}/backup-reset                push our main over a twin the backup cannot push to
//	GET  /githost/api/repositories/{repoId}/backup-resets               the resets, newest first
//	GET  /githost/api/repositories/{repoId}/sync-status                 main against the twin's
//	GET  /githost/api/repositories/{repoId}/remote-login                the sign-in terminal (websocket)
//
// Until the cutover (qits-3388) qits-projects owns the repositories and
// makes the backups; while the follow runs (QITS_GITHOST_FOLLOW_ENABLED=true)
// every writing API here answers 409 and does nothing. The reads answer.
package backups

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// RemoteLoginRoute is the sign-in terminal's websocket. qits-projects
// serves it outside its OpenAPI document (a Quarkus @WebSocket), so this
// one leaves it out too (app.Documented).
const RemoteLoginRoute = "GET /githost/api/repositories/{repoId}/remote-login"

// maxBody caps a request body.
const maxBody = 64 << 10

type api struct {
	d    *app.Deps
	rows *repositories.Rows
}

// Register adds the routes. The roles are qits-projects' routes', and
// qits:system (Require always admits it).
func Register(mux app.Mux, d *app.Deps) {
	a := &api{d: d, rows: &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL}}
	admins := d.Auth.Require(access.AdminRole, access.AdminAgentRole)
	deciders := d.Auth.Require(access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole)
	readers := d.Auth.Require(access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.AgentRole)
	mux.Handle("POST /githost/api/repositories/{repoId}/backup-sync", admins(http.HandlerFunc(a.sync)))
	mux.Handle("POST /githost/api/projects/{project}/repositories/backup-sync", admins(http.HandlerFunc(a.syncProject)))
	mux.Handle("POST /githost/api/repositories/{repoId}/backup-reset", deciders(http.HandlerFunc(a.reset)))
	mux.Handle("GET /githost/api/repositories/{repoId}/backup-resets", readers(http.HandlerFunc(a.resets)))
	mux.Handle("GET /githost/api/repositories/{repoId}/sync-status", readers(http.HandlerFunc(a.status)))
	mux.Handle(RemoteLoginRoute, admins(http.HandlerFunc(a.remoteLogin)))
}

type errorBody struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

func fail(w http.ResponseWriter, status int, code, detail string) {
	app.JSON(w, status, errorBody{code, detail})
}

// FollowsDetail is the 409's detail while the follow runs.
const FollowsDetail = "qits-projects still owns repositories; the githost follows it"

// follows answers 409 and reports true while the follow runs.
func (a *api) follows(w http.ResponseWriter) bool {
	if a.d.Config.Follow.Enabled {
		fail(w, http.StatusConflict, "githost-follows", FollowsDetail)
		return true
	}
	return false
}

// row reads the {repoId} row, answering 400 or 404 itself.
func (a *api) row(w http.ResponseWriter, r *http.Request) (repositories.Repository, bool) {
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		fail(w, http.StatusBadRequest, "bad-request", "repoId must match "+gitrepo.IDPattern)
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

// Scheduled is the answer to a backup-sync of one repository
// (qits-projects' BackupSyncRequest.Response).
type Scheduled struct {
	RepositoryID string `json:"repositoryId"`
	Scheduled    bool   `json:"scheduled"`
}

// ProjectScheduled is the answer to a backup-sync of a project
// (qits-projects' BackupSyncProjectRequest.Response): how many
// repositories with a twin were queued.
type ProjectScheduled struct {
	ProjectID string `json:"projectId"`
	Scheduled int    `json:"scheduled"`
}

// sync queues a backup of the repository: 202, debounced, the outcome on
// the row's lastBackup. A repository without a twin is accepted and does
// nothing, as in qits-projects.
func (a *api) sync(w http.ResponseWriter, r *http.Request) {
	if a.follows(w) {
		return
	}
	rep, ok := a.row(w, r)
	if !ok {
		return
	}
	a.d.Backups.Schedule(rep.ID)
	app.JSON(w, http.StatusAccepted, Scheduled{RepositoryID: rep.ID, Scheduled: true})
}

// syncProject queues a backup of every repository of the project that has
// a twin.
func (a *api) syncProject(w http.ResponseWriter, r *http.Request) {
	if a.follows(w) {
		return
	}
	p, err := a.rows.Project(r.Context(), r.PathValue("project"))
	switch {
	case errors.Is(err, repositories.ErrNoProject):
		fail(w, http.StatusNotFound, "no-such-project", "")
		return
	case err != nil:
		a.d.Fail(w, "read a project", err)
		return
	}
	ids, err := store.New(a.d.DB).ProjectRepositoriesWithBackupTwin(r.Context(), p.ID)
	if err != nil {
		a.d.Fail(w, "list a project's repositories with a backup twin", err)
		return
	}
	for _, id := range ids {
		a.d.Backups.Schedule(id)
	}
	app.JSON(w, http.StatusAccepted, ProjectScheduled{ProjectID: p.ID, Scheduled: len(ids)})
}

type resetBody struct {
	Reason *string `json:"reason"`
}

// reset pushes our main over the twin's (qits-projects' backupReset): only
// a verified person, the project's own delivery desk, or the system.
func (a *api) reset(w http.ResponseWriter, r *http.Request) {
	if a.follows(w) {
		return
	}
	rep, ok := a.row(w, r)
	if !ok {
		return
	}
	actor, ok := decider(w, r, rep.ProjectID)
	if !ok {
		return
	}
	var body resetBody
	if !decode(w, r, &body) {
		return
	}
	reason := ""
	if body.Reason != nil {
		reason = *body.Reason
	}
	out, err := a.d.Backups.ResetTwin(r.Context(), rep.ID, reason, actor)
	var refusal *backup.Refusal
	switch {
	case errors.As(err, &refusal):
		fail(w, refusal.Status, refusal.Code, refusal.Detail)
	case err != nil:
		a.d.Fail(w, "reset a backup twin", err)
	default:
		app.JSON(w, http.StatusOK, out)
	}
}

// decider is who decides a reset (qits-projects' PersonCheck.requireAdminOrDesk):
// a verified person, else the system, else the delivery desk of the
// repository's own project, named by its subject. Anyone else answers 403.
func decider(w http.ResponseWriter, r *http.Request, projectID string) (string, bool) {
	id := access.From(r.Context())
	if name, ok := id.Person(); ok {
		return name, true
	}
	if id.HasRole(access.MachineRole) {
		return id.Name(), true
	}
	desk := id.DeskOf()
	switch {
	case desk == "":
		fail(w, http.StatusForbidden, "forbidden", "Only a person or the project's delivery desk may make this decision, verified here:"+
			" a person's qits CLI holding qits:admin, or the desk's own delivery token. Service clients, agents, CI and"+
			" workstation tokens do not count.")
		return "", false
	case desk != projectID:
		fail(w, http.StatusForbidden, "forbidden", "The delivery desk of project "+desk+" decides only in its own project,"+
			" and this belongs to project "+projectID+".")
		return "", false
	}
	return id.Subject(), true
}

// decode reads an optional JSON object body of at most maxBody bytes into
// v; it answers 400 itself and reports false when it cannot.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		fail(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("the body could not be read (at most %d bytes): %v", maxBody, err))
		return false
	}
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return true
	}
	if t[0] != '{' {
		fail(w, http.StatusBadRequest, "bad-request", "the body must be a JSON object")
		return false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		fail(w, http.StatusBadRequest, "bad-request", "the body is not valid JSON: "+err.Error())
		return false
	}
	return true
}

// Resets is the answer of backup-resets (qits-projects'
// ListBackupResetsRequest.Response).
type Resets struct {
	Resets []backup.Reset `json:"resets"`
}

func (a *api) resets(w http.ResponseWriter, r *http.Request) {
	rep, ok := a.row(w, r)
	if !ok {
		return
	}
	list, err := a.d.Backups.Resets(r.Context(), rep.ID)
	if err != nil {
		a.d.Fail(w, "list a repository's backup resets", err)
		return
	}
	app.JSON(w, http.StatusOK, Resets{Resets: list})
}

func (a *api) status(w http.ResponseWriter, r *http.Request) {
	rep, ok := a.row(w, r)
	if !ok {
		return
	}
	st, err := a.d.Backups.SyncStatus(r.Context(), rep.ID)
	if err != nil {
		a.d.Fail(w, "read a repository's sync status", err)
		return
	}
	app.JSON(w, http.StatusOK, st)
}
