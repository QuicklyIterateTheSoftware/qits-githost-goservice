// Package archives serves the archive and unarchive of a repository
// (qits-3386, epic qits-3368; qits-projects' RepositoryController.archive
// and unarchive), under /githost/api:
//
//	POST /githost/api/repositories/{repoId}/archive     ask for repository.archived: true
//	POST /githost/api/repositories/{repoId}/unarchive   ask for repository.archived to go
//
// While the follow runs (QITS_GITHOST_FOLLOW_ENABLED=true) both answer 409
// and write nothing.
package archives

import (
	"errors"
	"net/http"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

type api struct {
	d    *app.Deps
	rows *repositories.Rows
	svc  *archive.Service
}

// Register adds the routes with the stand-in for release requests: until
// this host can ask qits-projects for one, every archive answers 503.
func Register(mux app.Mux, d *app.Deps) { RegisterWith(archive.Unavailable{})(mux, d) }

// RegisterWith returns Register with requests as the release requests.
func RegisterWith(requests archive.ReleaseRequests) server.Routes {
	return func(mux app.Mux, d *app.Deps) {
		rows := &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL}
		a := &api{d: d, rows: rows, svc: &archive.Service{
			Rows: rows, Repos: d.Repos, Requests: requests, Log: d.Log,
			Writer: &wrapper.Writer{Ident: wrapper.Ident{Name: d.Config.AuthorName, Email: d.Config.AuthorEmail}, Announcer: d.Announcer},
		}}
		// qits-projects' roles, and qits:system (Require always admits it).
		people := d.Auth.Require(access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole)
		mux.Handle("POST /githost/api/repositories/{repoId}/archive", people(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.apply(w, r, true)
		})))
		mux.Handle("POST /githost/api/repositories/{repoId}/unarchive", people(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.apply(w, r, false)
		})))
	}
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

func (a *api) apply(w http.ResponseWriter, r *http.Request, archived bool) {
	if a.d.Config.Follow.Enabled {
		fail(w, http.StatusConflict, "githost-follows", FollowsDetail)
		return
	}
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		fail(w, http.StatusBadRequest, "bad-request", "repoId must match "+gitrepo.IDPattern)
		return
	}
	rep, err := a.rows.Get(r.Context(), id)
	switch {
	case errors.Is(err, repositories.ErrNotFound):
		fail(w, http.StatusNotFound, "no-such-repository", "")
		return
	case err != nil:
		a.d.Fail(w, "read a repository row", err)
		return
	}
	// The delivery desk acts in its own project only
	// (qits-projects' AgentAccess.requireDeskProject).
	who := access.From(r.Context())
	if who.IsDesk() && !who.CoversProject(rep.ProjectID) {
		fail(w, http.StatusForbidden, "forbidden", "The delivery desk may act only in its own project, and this belongs to another.")
		return
	}
	answer, err := a.svc.Apply(r.Context(), rep, archived, who.Name())
	var f *archive.Failure
	switch {
	case errors.As(err, &f):
		fail(w, f.Status, f.Code, f.Detail)
	case err != nil:
		a.d.Fail(w, "archive a repository", err)
	case answer.Outcome == archive.Unchanged:
		app.JSON(w, http.StatusOK, answer)
	default:
		app.JSON(w, http.StatusAccepted, answer)
	}
}
