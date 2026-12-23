// Package archives serves catalog-level repository archiving and unarchiving
// (epic qits-3743), and the restore of a deleted repository from its backup
// twin into the archive (qits-4315), under /githost/api:
//
//	POST /githost/api/repositories/{repoId}/archive                archive in catalog (optional {"purge": true})
//	POST /githost/api/repositories/{repoId}/unarchive              unarchive in catalog
//	POST /githost/api/projects/{project}/repositories/restore      restore a deleted repository from its twin, archived
package archives

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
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
		apigen.RegisterRepositoryArchiveResource(mux, a, d.Gate(roles), d.Failed)
	}
}

// qits-projects' roles, and qits:system (Require always admits it).
var people = []string{access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole}

// roles are who may call the operations.
var roles = map[apicall.Operation][]string{
	apigen.OpArchiveRepository:        people,
	apigen.OpUnarchiveRepository:      people,
	apigen.OpRestoreProjectRepository: people,
}

// The shapes of the API, as docs/openapi.yml has them.
type (
	restoreResponse = apigen.ProjectRepositoryRestored
)

func (a *api) loadTarget(ctx context.Context, id string) (repositories.Repository, error) {
	if !gitrepo.ValidID(id) {
		return repositories.Repository{}, app.BadRequest("repoId must match " + gitrepo.IDPattern)
	}
	rep, err := a.rows.Get(ctx, id)
	switch {
	case errors.Is(err, repositories.ErrNotFound):
		return rep, app.Refuse(http.StatusNotFound, "no-such-repository", "")
	case err != nil:
		return rep, app.Fault("read a repository row", err)
	}
	if !a.d.DeskMayActIn(ctx, access.From(ctx), rep.ProjectID) {
		return rep, app.Refuse(http.StatusForbidden, "forbidden", "This delivery desk may act only in its own project, and this belongs to another.")
	}
	return rep, nil
}

func (a *api) archive(ctx context.Context, call apigen.ArchiveRepositoryCall) (none apigen.ArchiveRepositoryAnswer, _ error) {
	rep, err := a.loadTarget(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	purge, err := parsePurgeBody(ctx, call.Body)
	if err != nil {
		return none, err
	}
	answer, err := a.svc.Archive(ctx, rep, purge)
	if err != nil {
		return none, refused("archive a repository", err)
	}
	out, err := answered(answer)
	return apigen.ArchiveRepository200(out), err
}

func (a *api) unarchive(ctx context.Context, call apigen.UnarchiveRepositoryCall) (none apigen.UnarchiveRepositoryAnswer, _ error) {
	rep, err := a.loadTarget(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	answer, err := a.svc.Unarchive(ctx, rep)
	if err != nil {
		return none, refused("unarchive a repository", err)
	}
	out, err := answered(answer)
	return apigen.UnarchiveRepository200(out), err
}

// parsePurgeBody reads the optional JSON object body {"purge": bool}.
// An empty body defaults to purge=false; malformed JSON, non-object JSON, or a
// non-boolean purge field answers 400 bad-request.
func parsePurgeBody(ctx context.Context, read func(limit int64) (*json.RawMessage, error)) (bool, error) {
	body := app.Read(ctx, read, maxArchiveBody)
	switch {
	case body.Unread != nil:
		return false, app.BadRequest("the body could not be read: " + body.Unread.Error())
	case body.First == 0:
		return false, nil
	case body.Err != nil:
		return false, app.BadRequest("Invalid JSON body for archive request: " + body.Err.Error())
	case body.Value == nil:
		return false, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(*body.Value, &fields); err != nil {
		return false, app.BadRequest("Invalid JSON body for archive request: " + err.Error())
	}
	if fields == nil {
		// JSON "null"
		return false, nil
	}
	rawPurge, ok := fields["purge"]
	if !ok || strings.TrimSpace(string(rawPurge)) == "null" {
		return false, nil
	}
	var purge bool
	if err := json.Unmarshal(rawPurge, &purge); err != nil {
		return false, app.BadRequest("Field 'purge' must be a boolean.")
	}
	return purge, nil
}

// restore brings a deleted repository back from its backup twin straight
// into the archive (archive.Service.Restore): 201 with the new row, 200
// with the row already at archived_<name>.
func (a *api) restore(ctx context.Context, call apigen.RestoreProjectRepositoryCall) (none apigen.RestoreProjectRepositoryAnswer, _ error) {
	body, err := app.Object(ctx, call.Body, maxArchiveBody, "the body could not be read: ")
	if err != nil {
		return none, err
	}
	kind, err := app.AnyCase(body.Archetype, "restoreBody", "archetype")
	if err != nil {
		return none, err
	}
	if strings.TrimSpace(body.Name) == "" {
		return none, app.BadRequest("name is required: the repository's name before it was deleted")
	}
	p, err := a.rows.Project(ctx, call.Project())
	switch {
	case errors.Is(err, repositories.ErrNoProject):
		return none, app.Refuse(http.StatusNotFound, "no-such-project", "")
	case err != nil:
		return none, app.Fault("read a project", err)
	}
	if !a.d.DeskMayActIn(ctx, access.From(ctx), p.ID) {
		return none, app.Refuse(http.StatusForbidden, "forbidden", "This delivery desk may act only in its own project, and this belongs to another.")
	}
	req := archive.RestoreRequest{Project: p, Name: body.Name, Component: blankNil(body.Component), Archetype: blankNil(kind)}
	if body.URL != nil {
		req.URL = *body.URL
	}
	row, created, err := a.svc.Restore(ctx, req)
	if err != nil {
		return none, refused("restore a repository", err)
	}
	out, err := row.Row()
	if err != nil {
		return none, app.Fault("restore a repository", err)
	}
	if created {
		return apigen.RestoreProjectRepository201(restoreResponse{Repository: out, ProjectID: p.ID}), nil
	}
	return apigen.RestoreProjectRepository200(restoreResponse{Repository: out, ProjectID: p.ID}), nil
}

// refused is err as the archive tells it, or a fault.
func refused(what string, err error) error {
	var f *archive.Failure
	if errors.As(err, &f) {
		return app.Refuse(f.Status, f.Code, f.Detail)
	}
	return app.Fault(what, err)
}

func answered(a archive.Answer) (apigen.RepositoryArchive, error) {
	outcome, err := apigen.ParseRepositoryArchiveOutcome(a.Outcome)
	if err != nil {
		return apigen.RepositoryArchive{}, app.Fault("answer what an archive did", err)
	}
	out := apigen.RepositoryArchive{Outcome: outcome, Archived: a.Archived, PreviousName: a.PreviousName, Name: a.Name, Purged: a.Purged,
		Branch: a.Branch, Commit: a.Commit, ReleaseRequestID: a.ReleaseRequestID, QualifiedID: a.QualifiedID, Detail: a.Detail,
		RemovedPackages: nil}
	if a.RemovedPackages != nil {
		n := int32(*a.RemovedPackages)
		out.RemovedPackages = &n
	}
	return out, nil
}

// blankNil is nil for a missing or blank value, else the value trimmed.
func blankNil(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	t := strings.TrimSpace(*s)
	return &t
}
