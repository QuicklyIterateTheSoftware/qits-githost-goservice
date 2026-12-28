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
package backups

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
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
	apigen.RegisterRepositoryBackupResource(mux, a, d.Gate(roles), d.Failed)
	mux.Handle(RemoteLoginRoute, d.Auth.Require(admins...)(http.HandlerFunc(a.remoteLogin)))
}

var (
	admins   = []string{access.AdminRole, access.AdminAgentRole}
	deciders = []string{access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole}
	readers  = []string{access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.AgentRole}
)

// roles are who may call the operations.
var roles = map[apicall.Operation][]string{
	apigen.OpBackupSyncRepository:          admins,
	apigen.OpBackupSyncProjectRepositories: admins,
	apigen.OpBackupResetRepository:         deciders,
	apigen.OpListRepositoryBackupResets:    readers,
	apigen.OpGetRepositorySyncStatus:       readers,
}

type errorBody struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

// row reads the {repoId} row.
func (a *api) row(ctx context.Context, id string) (repositories.Repository, error) {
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
	return rep, nil
}

// The shapes of the API, as docs/openapi.yml has them.
type (
	Scheduled        = apigen.BackupScheduled
	ProjectScheduled = apigen.ProjectBackupScheduled
	Resets           = apigen.RepositoryBackupResets
)

// sync queues a backup of the repository: 202, debounced, the outcome on
// the row's lastBackup. A repository without a twin is accepted and does
// nothing, as in qits-projects.
func (a *api) sync(ctx context.Context, call apigen.BackupSyncRepositoryCall) (none apigen.BackupSyncRepositoryAnswer, _ error) {
	rep, err := a.row(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	a.d.Backups.Schedule(rep.ID)
	return apigen.BackupSyncRepository202(Scheduled{Scheduled: true}), nil
}

// syncProject queues a backup of every repository of the project that has
// a twin.
func (a *api) syncProject(ctx context.Context, call apigen.BackupSyncProjectRepositoriesCall) (none apigen.BackupSyncProjectRepositoriesAnswer, _ error) {
	p, err := a.rows.Project(ctx, call.Project())
	switch {
	case errors.Is(err, repositories.ErrNoProject):
		return none, app.Refuse(http.StatusNotFound, "no-such-project", "")
	case err != nil:
		return none, app.Fault("read a project", err)
	}
	ids, err := store.New(a.d.DB).ProjectRepositoriesWithBackupTwin(ctx, p.ID)
	if err != nil {
		return none, app.Fault("list a project's repositories with a backup twin", err)
	}
	for _, id := range ids {
		a.d.Backups.Schedule(id)
	}
	return apigen.BackupSyncProjectRepositories202(ProjectScheduled{Scheduled: int64(len(ids))}), nil
}

// reset pushes our main over the twin's (qits-projects' backupReset): only
// a verified person, an admin agent, the platform's delivery desk, or the system.
func (a *api) reset(ctx context.Context, call apigen.BackupResetRepositoryCall) (none apigen.BackupResetRepositoryAnswer, _ error) {
	rep, err := a.row(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	actor, err := a.decider(ctx)
	if err != nil {
		return none, err
	}
	reason, err := reasonOf(ctx, call)
	if err != nil {
		return none, err
	}
	out, err := a.d.Backups.ResetTwin(ctx, rep.ID, reason, actor)
	var refusal *backup.Refusal
	switch {
	case errors.As(err, &refusal):
		return none, app.Refuse(refusal.Status, refusal.Code, refusal.Detail)
	case err != nil:
		return none, app.Fault("reset a backup twin", err)
	}
	reset, err := resetOf(out, rep.Name)
	return apigen.BackupResetRepository200(reset), err
}

// decider is who decides a reset (qits-projects' PersonCheck.requireAdminOrDesk):
// a verified person, else an admin agent (qits-5558), else the system, else the platform's delivery desk, in
// every project (qits-5058), named by its subject. Anyone else answers 403,
// another project's desk too.
func (a *api) decider(ctx context.Context) (string, error) {
	id := access.From(ctx)
	if name, ok := id.Person(); ok {
		return name, nil
	}
	if name, ok := id.AdminAgent(); ok {
		return name, nil
	}
	if id.HasRole(access.MachineRole) {
		return id.Name(), nil
	}
	if !id.IsDeskToken() || !a.d.IsPlatformDesk(ctx, id) {
		return "", app.Refuse(http.StatusForbidden, "forbidden", "Only a person, an admin agent or the platform's delivery desk may make this decision, verified here:"+
			" a person's qits CLI holding qits:admin, or the own token of the admin agent or the desk. Service clients, other agents, CI, workstation"+
			" tokens and another project's desk do not count.")
	}
	return id.Subject(), nil
}

// reasonOf is the reason in the body, which may be missing.
func reasonOf(ctx context.Context, call apigen.BackupResetRepositoryCall) (string, error) {
	b := app.Read(ctx, call.Body, maxBody)
	switch {
	case b.Unread != nil:
		return "", app.BadRequest(fmt.Sprintf("the body could not be read (at most %d bytes): %v", maxBody, b.Unread))
	case b.First == 0, b.First == 'n' && b.Err == nil: // none, or null
		return "", nil
	case b.First != '{':
		return "", app.BadRequest("the body must be a JSON object")
	case b.Err != nil:
		return "", app.BadRequest("the body is not valid JSON: " + b.Err.Error())
	}
	return b.Value.Reason, nil
}

func resetOf(r backup.Reset, repository *string) (apigen.RepositoryBackupReset, error) {
	kind, err := apigen.ParseRepositoryBackupResetKind(r.Kind)
	if err != nil {
		return apigen.RepositoryBackupReset{}, app.Fault("answer a backup reset", err)
	}
	return apigen.RepositoryBackupReset{Repository: repository, Kind: kind, TwinShaBefore: r.TwinShaBefore,
		PushedSha: r.PushedSha, DecidedBy: r.DecidedBy, DecidedAt: app.Instant(&r.DecidedAt), Reason: r.Reason}, nil
}

func (a *api) resets(ctx context.Context, call apigen.ListRepositoryBackupResetsCall) (none apigen.ListRepositoryBackupResetsAnswer, _ error) {
	rep, err := a.row(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	list, err := a.d.Backups.Resets(ctx, rep.ID)
	if err != nil {
		return none, app.Fault("list a repository's backup resets", err)
	}
	out := Resets{Resets: []apigen.RepositoryBackupReset{}}
	for _, r := range list {
		reset, err := resetOf(r, rep.Name)
		if err != nil {
			return none, err
		}
		out.Resets = append(out.Resets, reset)
	}
	return apigen.ListRepositoryBackupResets200(out), nil
}

func (a *api) status(ctx context.Context, call apigen.GetRepositorySyncStatusCall) (none apigen.GetRepositorySyncStatusAnswer, _ error) {
	rep, err := a.row(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	st, err := a.d.Backups.SyncStatus(ctx, rep.ID)
	if err != nil {
		return none, app.Fault("read a repository's sync status", err)
	}
	return apigen.GetRepositorySyncStatus200(apigen.SyncStatus{Branch: st.Branch, RemoteReachable: st.RemoteReachable, RemoteExists: st.RemoteExists,
		Ahead: count(st.Ahead), Behind: count(st.Behind)}), nil
}

func count(n *int) *int64 {
	if n == nil {
		return nil
	}
	v := int64(*n)
	return &v
}
