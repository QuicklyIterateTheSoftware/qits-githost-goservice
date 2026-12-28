// Package catalog is the githost as the writer of repositories (qits-3385,
// epic qits-3368): qits-projects' repository writes and the reconcile of a
// project's rows against its wrapper's .gitmodules, moved here.
//
//	POST   /githost/api/projects/{project}/repositories             create a blank repository in the project and its wrapper
//	POST   /githost/api/projects/{project}/repositories/adopt       register a repository this host already holds (qits:system)
//	POST   /githost/api/projects/{project}/repositories/reconcile   bring the rows in line with the wrapper
//	GET    /githost/api/projects/{project}/backup-address            where the wrapper is backed up, and who decided it
//	PUT    /githost/api/projects/{project}/backup-address            set it, and with it that of the other repositories
//	DELETE /githost/api/projects/{project}/backup-address            end the project's copies
//	POST   /githost/api/projects/{project}/agent-config-repository  the project's qits-agent-config, made when missing
//	POST   /githost/api/projects/{project}/wrapper-repository        make a new project's wrapper
//	DELETE /githost/api/projects/{project}/repositories             delete every repository of a project
//	PATCH  /githost/api/repositories/{repoId}                       rename
//	PUT    /githost/api/repositories/{repoId}/main-branch           set the main branch
//	DELETE /githost/api/repositories/{repoId}                       delete the row, its names and its bare
//	DELETE /githost/api/repositories/{repoId}/branches?branch=      a person deletes a branch
//
// The paths are qits-projects' under /githost/api.
package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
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

// unread is the sentence for a body that cannot be read.
var unread = fmt.Sprintf("the body could not be read (at most %d bytes): ", maxBody)

type api struct {
	d      *app.Deps
	rows   *repositories.Rows
	writer *wrapper.Writer
	twins  Twins
	// renames refuses a rename while a release request is open.
	renames *archive.RenameCheck
	// writers are the projects whose backup addresses are being written.
	writers sync.Map
}

// writing waits until nobody else gives the project's repositories their
// backup address, so that none gets one from a wrapper's address that is gone
// by then. release ends it.
func (a *api) writing(ctx context.Context, projectID string) (release func(), _ error) {
	held, _ := a.writers.LoadOrStore(projectID, make(chan struct{}, 1))
	turn := held.(chan struct{})
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, app.Fault("wait for a project's backup addresses", ctx.Err())
	}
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
			d:       d,
			rows:    &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL},
			writer:  &wrapper.Writer{Ident: wrapper.Ident{Name: d.Config.AuthorName, Email: d.Config.AuthorEmail}, Announcer: d.Announcer},
			twins:   twins,
			renames: archive.NewRenameCheck(d),
		}
		apigen.RegisterRepositoryCatalogResource(mux, a, d.Gate(roles), d.Failed)
	}
}

// The roles are qits-projects' routes', and qits:system (Require always
// admits it).
var (
	people   = []string{access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole}
	creators = []string{access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.AgentRole}
	admins   = []string{access.AdminRole, access.AdminAgentRole}
	// deciders say where code is published: app.Deps.Decider narrows them.
	deciders = []string{access.AdminRole, access.AdminAgentRole, access.DeskRole}
	readers  = []string{access.AdminRole, access.AdminAgentRole, access.DeskAdminRole, access.DeskRole, access.AgentRole}
)

// roles are who may call the operations.
var roles = map[apicall.Operation][]string{
	apigen.OpCreateProjectRepository:        creators,
	apigen.OpAdoptProjectRepository:         {access.MachineRole},
	apigen.OpReconcileProjectRepositories:   people,
	apigen.OpEnsureAgentConfigRepository:    creators,
	apigen.OpCreateProjectWrapperRepository: admins,
	apigen.OpDeleteProjectRepositories:      admins,
	apigen.OpRenameProjectRepository:        people,
	apigen.OpSetProjectRepositoryMainBranch: people,
	apigen.OpDeleteProjectRepository:        admins,
	apigen.OpDeleteRepositoryBranch:         admins,
	apigen.OpGetProjectBackupAddress:        readers,
	apigen.OpSetProjectBackupAddress:        deciders,
	apigen.OpRemoveProjectBackupAddress:     deciders,
}

// desk refuses a delivery desk acting where it may
// not (app.DeskMayActIn).
func (a *api) desk(ctx context.Context, projectID string) error {
	if !a.d.DeskMayActIn(ctx, access.From(ctx), projectID) {
		return app.Refuse(http.StatusForbidden, "forbidden", "This delivery desk may act only in its own project, and this belongs to another.")
	}
	return nil
}

// project resolves the {project} path value.
func (a *api) project(ctx context.Context, idOrSlug string) (repositories.Project, error) {
	p, err := a.rows.Project(ctx, idOrSlug)
	switch {
	case errors.Is(err, repositories.ErrNoProject):
		return p, app.Refuse(http.StatusNotFound, "no-such-project", "")
	case err != nil:
		return p, app.Fault("read a project", err)
	}
	return p, nil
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

// bare opens the bare of row id: a 404 with detail when this host has none.
func (a *api) bare(id, detail string) (*gitrepo.Repo, error) {
	repo, err := a.d.Repos.Open(id)
	switch {
	case err != nil:
		return nil, app.Fault("open a repository", err)
	case repo == nil:
		return nil, app.Refuse(http.StatusNotFound, "no-such-repository", detail)
	}
	return repo, nil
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
// that cannot be read as one is a 422.
func (a *api) readCatalog(ctx context.Context, rows []repositories.Repository) (catalogOf, error) {
	c := catalogOf{wrapperRow: wrapper.WrapperOf(rows)}
	if c.wrapperRow == nil {
		return c, nil
	}
	repo, err := a.d.Repos.Open(c.wrapperRow.ID)
	if err != nil {
		return c, app.Fault("open the project's wrapper", err)
	}
	c.repo = repo
	if c.repo == nil {
		c.wrapperRow = nil
		return c, nil
	}
	c.branch = wrapper.BranchOf(*c.wrapperRow)
	content, _, err := wrapper.Gitmodules(ctx, c.repo, c.branch)
	if err == nil {
		c.content = content
		c.entries, err = wrapper.Parse(content)
	}
	return c, unreadable(err)
}

// unreadable is the refusal of a .gitmodules that cannot be read: 422 when
// it is not one this host reads, else a fault.
func unreadable(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, wrapper.ErrMalformed), errors.Is(err, wrapper.ErrNotAFile), errors.Is(err, wrapper.ErrTooLarge):
		return app.Refuse(http.StatusUnprocessableEntity, "malformed-gitmodules", "The wrapper's .gitmodules cannot be read: "+err.Error())
	}
	return app.Fault("read the wrapper's .gitmodules", err)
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

// commitFailed is the refusal of a wrapper commit that did not go through.
func commitFailed(err error) error {
	switch {
	case errors.Is(err, wrapper.ErrMoved):
		return app.Refuse(http.StatusConflict, "wrapper-moved", "The wrapper's main branch kept moving under the commit; try again.")
	case errors.Is(err, wrapper.ErrNoBranch):
		return app.Refuse(http.StatusConflict, "wrapper-without-branch", "The wrapper repository has no commit on its main branch to commit onto.")
	case errors.Is(err, wrapper.ErrNameTaken), errors.Is(err, wrapper.ErrPathTaken):
		return app.Refuse(http.StatusConflict, "wrapper-entry-taken", err.Error())
	}
	return unreadable(err)
}

// one is the answer that is a row alone.
func one(rep repositories.Repository) (apigen.RepositoryRow, error) {
	row, err := rep.Row()
	if err != nil {
		return row, app.Fault("read a repository row", err)
	}
	return row, nil
}

func ptr(s string) *string { return &s }
