// Package archives serves catalog-level repository archiving and unarchiving
// (epic qits-3743), and the restore of a deleted repository from its backup
// twin into the archive (qits-4315), under /githost/api:
//
//	POST /githost/api/repositories/{repoId}/archive                archive in catalog (optional {"purge": true})
//	POST /githost/api/repositories/{repoId}/unarchive              unarchive in catalog
//	POST /githost/api/projects/{project}/repositories/restore      restore a deleted repository from its twin, archived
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
	if d.Forge != nil {
		peers.Twins = &archive.ForgeTwins{Git: d.Forge}
	}
	RegisterWith(peers)(mux, d)
}

// RegisterWith returns Register using explicit peer clients.
func RegisterWith(peers archive.Peers) server.Routes {
	return func(mux app.Mux, d *app.Deps) {
		rows := &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL}
		a := &api{d: d, rows: rows, svc: &archive.Service{
			Rows:           rows,
			Names:          d.Names,
			Repos:          d.Repos,
			Announcer:      d.Announcer,
			Deployments:    peers.Deployments,
			Releases:       peers.Releases,
			Blockers:       peers.Blockers,
			Artifacts:      peers.Artifacts,
			BackupRenamer:  peers.BackupRenamer,
			Twins:          peers.Twins,
			BackupsEnabled: d.Config.Backup.Enabled,
			Log:            d.Log,
			Writer:         &wrapper.Writer{Ident: wrapper.Ident{Name: d.Config.AuthorName, Email: d.Config.AuthorEmail}, Announcer: d.Announcer},
		}}
		// qits-projects' roles, and qits:system (Require always admits it).
		people := d.Auth.Require(access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole)
		mux.Handle("POST /githost/api/repositories/{repoId}/archive", people(http.HandlerFunc(a.archive)))
		mux.Handle("POST /githost/api/repositories/{repoId}/unarchive", people(http.HandlerFunc(a.unarchive)))
		mux.Handle("POST /githost/api/projects/{project}/repositories/restore", people(http.HandlerFunc(a.restore)))
	}
}

type errorBody struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

func fail(w http.ResponseWriter, status int, code, detail string) {
	app.JSON(w, status, errorBody{code, detail})
}

func (a *api) loadTarget(w http.ResponseWriter, r *http.Request) (repositories.Repository, bool) {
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
		a.d.Fail(w, r, "read a repository row", err)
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
		a.d.Fail(w, r, "archive a repository", err)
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
		a.d.Fail(w, r, "unarchive a repository", err)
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

type restoreBody struct {
	Name      *string `json:"name"`
	URL       *string `json:"url"`
	Component *string `json:"component"`
	Archetype *string `json:"archetype"`
}

type restoreResponse struct {
	Repository repositories.Repository `json:"repository"`
	ProjectID  string                  `json:"projectId"`
}

// restore brings a deleted repository back from its backup twin straight
// into the archive (archive.Service.Restore): 201 with the new row, 200
// with the row already at archived_<name>.
func (a *api) restore(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body restoreBody
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxArchiveBody))
	if err != nil {
		fail(w, http.StatusBadRequest, "bad-request", "the body could not be read: "+err.Error())
		return
	}
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' {
		fail(w, http.StatusBadRequest, "bad-request", "the body must be a JSON object")
		return
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		fail(w, http.StatusBadRequest, "bad-request", "the body is not valid JSON: "+err.Error())
		return
	}
	if body.Name == nil || strings.TrimSpace(*body.Name) == "" {
		fail(w, http.StatusBadRequest, "bad-request", "name is required: the repository's name before it was deleted")
		return
	}
	p, err := a.rows.Project(ctx, r.PathValue("project"))
	switch {
	case errors.Is(err, repositories.ErrNoProject):
		fail(w, http.StatusNotFound, "no-such-project", "")
		return
	case err != nil:
		a.d.Fail(w, r, "read a project", err)
		return
	}
	who := access.From(ctx)
	if who.IsDesk() && !who.CoversProject(p.ID) {
		fail(w, http.StatusForbidden, "forbidden", "The delivery desk may act only in its own project, and this belongs to another.")
		return
	}
	req := archive.RestoreRequest{Project: p, Name: *body.Name, Component: blankNil(body.Component), Archetype: blankNil(body.Archetype)}
	if body.URL != nil {
		req.URL = *body.URL
	}
	row, created, err := a.svc.Restore(ctx, req)
	var f *archive.Failure
	switch {
	case errors.As(err, &f):
		fail(w, f.Status, f.Code, f.Detail)
	case err != nil:
		a.d.Fail(w, r, "restore a repository", err)
	case created:
		app.JSON(w, http.StatusCreated, restoreResponse{row, p.ID})
	default:
		app.JSON(w, http.StatusOK, restoreResponse{row, p.ID})
	}
}

// blankNil is nil for a missing or blank value, else the value trimmed.
func blankNil(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	t := strings.TrimSpace(*s)
	return &t
}
