package app

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
)

// PlatformProject is the slug of the platform's own project. Its delivery desk
// is the platform's one delivery desk and serves every project (qits-5058).
const PlatformProject = "qits"

// IsPlatformDesk reports the platform's delivery desk: a desk (access.IsDesk)
// whose project claim is the id of PlatformProject, or a delivery desk's token
// without a project claim (qits-5426). "*" is no desk's claim. When that id
// cannot be read, no desk with a project claim is the platform's.
func (d *Deps) IsPlatformDesk(ctx context.Context, id *access.Identity) bool {
	if !id.IsDesk() {
		return false
	}
	if !id.NamesProject() {
		return id.IsDeliveryContext()
	}
	platform, err := d.Queries().ProjectIDBySlug(ctx, PlatformProject)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			d.Log.Warn("the platform's project could not be read; the desk is held to its own project", "error", err)
		}
		return false
	}
	claim, _ := id.Payload[access.ProjectClaim].(string)
	return platform != "" && claim == platform
}

// DeskMayActIn reports whether the caller is no delivery desk, or one that may
// act in project: the platform's in every one, another in its own only
// (qits-projects' AgentAccess.requireDeskProject).
func (d *Deps) DeskMayActIn(ctx context.Context, id *access.Identity, project string) bool {
	return !id.IsDesk() || id.CoversProject(project) || project != "" && d.IsPlatformDesk(ctx, id)
}

// Decider is who makes a decision about the copies on the outside forge
// (qits-projects' PersonCheck.requireAdminOrDesk): a verified person, else an
// admin agent (qits-5558), else the system, else the platform's delivery desk,
// in every project (qits-5058), named by its subject. Anyone else is refused
// with a 403, another project's desk too.
func (d *Deps) Decider(ctx context.Context) (string, error) {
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
	if !id.IsDeskToken() || !d.IsPlatformDesk(ctx, id) {
		return "", Refuse(http.StatusForbidden, "forbidden", "Only a person, an admin agent or the platform's delivery desk may make this decision, verified here:"+
			" a person's qits CLI holding qits:admin, or the own token of the admin agent or the desk. Service clients, other agents, CI, workstation"+
			" tokens and another project's desk do not count.")
	}
	return id.Subject(), nil
}
