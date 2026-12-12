// Package archives serves catalog-level repository archiving and unarchiving
// (epic qits-3743), under /githost/api:
//
//	POST /githost/api/repositories/{repoId}/archive     archive in catalog (optional {"purge": true})
//	POST /githost/api/repositories/{repoId}/unarchive   unarchive in catalog
//
// While the follow runs (QITS_GITHOST_FOLLOW_ENABLED=true) both answer 409
// and write nothing.
package archives

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

const maxArchiveBody = 64 << 10

type api struct {
	d    *app.Deps
	rows *repositories.Rows
	svc  *archive.Service
}

// Register adds the archive/unarchive routes wired with real peer HTTP clients.
func Register(mux app.Mux, d *app.Deps) {
	creds := ""
	if d.Forge != nil {
		creds = d.Forge.Credentials
	}
	var resolveEgress func(context.Context, string, string) (string, bool)
	if d.Egress != nil {
		resolveEgress = d.Egress.Resolve
	}
	var egressToken func(context.Context) (string, error)
	if d.Forge != nil && d.Forge.Egress != nil {
		egressToken = d.Forge.Egress.Token
	}
	peers := archive.Peers{
		Deployments: &archive.DeploymentsClient{URL: d.Config.DeploymentsURL, HTTP: d.PeerHTTP},
		Releases:    &archive.ReleaseClient{URL: d.Config.ReleaseURL, HTTP: d.PeerHTTP},
		Blockers:    &archive.MaintenanceClient{URL: d.Config.MaintenanceURL, HTTP: d.PeerHTTP},
		Artifacts:   &archive.ArtifactsClient{URL: d.Config.ArtifactsURL, HTTP: d.PeerHTTP},
		BackupRenamer: &archive.GitHubTwinRenamer{
			Credentials:   creds,
			PeerHTTP:      d.PeerHTTP,
			EgressToken:   egressToken,
			ResolveEgress: resolveEgress,
			Log:           d.Log,
		},
	}
	RegisterWith(peers)(mux, d)
}

// RegisterWith returns Register using explicit peer clients.
func RegisterWith(peers archive.Peers) server.Routes {
	return func(mux app.Mux, d *app.Deps) {
		rows := &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL}
		a := &api{d: d, rows: rows, svc: &archive.Service{
			Rows:          rows,
			Names:         d.Names,
			Repos:         d.Repos,
			Announcer:     d.Announcer,
			Deployments:   peers.Deployments,
			Releases:      peers.Releases,
			Blockers:      peers.Blockers,
			Artifacts:     peers.Artifacts,
			BackupRenamer: peers.BackupRenamer,
			Log:           d.Log,
			Writer:        &wrapper.Writer{Ident: wrapper.Ident{Name: d.Config.AuthorName, Email: d.Config.AuthorEmail}, Announcer: d.Announcer},
		}}
		// qits-projects' roles, and qits:system (Require always admits it).
		people := d.Auth.Require(access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole)
		mux.Handle("POST /githost/api/repositories/{repoId}/archive", people(http.HandlerFunc(a.archive)))
		mux.Handle("POST /githost/api/repositories/{repoId}/unarchive", people(http.HandlerFunc(a.unarchive)))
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

func (a *api) loadTarget(w http.ResponseWriter, r *http.Request) (repositories.Repository, bool) {
	if a.d.Config.Follow.Enabled {
		fail(w, http.StatusConflict, "githost-follows", FollowsDetail)
		return repositories.Repository{}, false
	}
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		fail(w, http.StatusBadRequest, "bad-request", "repoId must match "+gitrepo.IDPattern)
		return repositories.Repository{}, false
	}
	rep, err := a.rows.Get(r.Context(), id)
	switch {
	case errors.Is(err, repositories.ErrNotFound):
		fail(w, http.StatusNotFound, "no-such-repository", "")
		return repositories.Repository{}, false
	case err != nil:
		a.d.Fail(w, "read a repository row", err)
		return repositories.Repository{}, false
	}
	// The delivery desk acts in its own project only
	// (qits-projects' AgentAccess.requireDeskProject).
	who := access.From(r.Context())
	if who.IsDesk() && !who.CoversProject(rep.ProjectID) {
		fail(w, http.StatusForbidden, "forbidden", "The delivery desk may act only in its own project, and this belongs to another.")
		return repositories.Repository{}, false
	}
	return rep, true
}

func (a *api) archive(w http.ResponseWriter, r *http.Request) {
	rep, ok := a.loadTarget(w, r)
	if !ok {
		return
	}
	purge, ok := parsePurgeBody(w, r)
	if !ok {
		return
	}
	answer, err := a.svc.Archive(r.Context(), rep, purge)
	var f *archive.Failure
	switch {
	case errors.As(err, &f):
		fail(w, f.Status, f.Code, f.Detail)
	case err != nil:
		a.d.Fail(w, "archive a repository", err)
	default:
		app.JSON(w, http.StatusOK, answer)
	}
}

func (a *api) unarchive(w http.ResponseWriter, r *http.Request) {
	rep, ok := a.loadTarget(w, r)
	if !ok {
		return
	}
	answer, err := a.svc.Unarchive(r.Context(), rep)
	var f *archive.Failure
	switch {
	case errors.As(err, &f):
		fail(w, f.Status, f.Code, f.Detail)
	case err != nil:
		a.d.Fail(w, "unarchive a repository", err)
	default:
		app.JSON(w, http.StatusOK, answer)
	}
}

// parsePurgeBody reads the optional JSON object body {"purge": bool}.
// An empty body defaults to purge=false; malformed JSON, non-object JSON, or a
// non-boolean purge field answers 400 bad-request.
func parsePurgeBody(w http.ResponseWriter, r *http.Request) (bool, bool) {
	if r.Body == nil {
		return false, true
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxArchiveBody))
	if err != nil {
		fail(w, http.StatusBadRequest, "bad-request", "the body could not be read: "+err.Error())
		return false, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		fail(w, http.StatusBadRequest, "bad-request", "Invalid JSON body for archive request: "+err.Error())
		return false, false
	}
	if fields == nil {
		// JSON "null"
		return false, true
	}
	rawPurge, ok := fields["purge"]
	if !ok || strings.TrimSpace(string(rawPurge)) == "null" {
		return false, true
	}
	var purge bool
	if err := json.Unmarshal(rawPurge, &purge); err != nil {
		fail(w, http.StatusBadRequest, "bad-request", "Field 'purge' must be a boolean.")
		return false, false
	}
	return purge, true
}
