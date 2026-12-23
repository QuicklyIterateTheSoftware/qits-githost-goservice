package archives

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

func (a *api) ArchiveRepository(ctx context.Context, call apigen.ArchiveRepositoryCall) (apigen.ArchiveRepositoryAnswer, error) {
	return app.Refusals[apigen.ArchiveRepositoryAnswer]{400: apigen.ArchiveRepository400, 403: apigen.ArchiveRepository403, 404: apigen.ArchiveRepository404, 409: apigen.ArchiveRepository409, 422: apigen.ArchiveRepository422, 502: apigen.ArchiveRepository502, 503: apigen.ArchiveRepository503}.Of(a.archive(ctx, call))
}

func (a *api) UnarchiveRepository(ctx context.Context, call apigen.UnarchiveRepositoryCall) (apigen.UnarchiveRepositoryAnswer, error) {
	return app.Refusals[apigen.UnarchiveRepositoryAnswer]{400: apigen.UnarchiveRepository400, 403: apigen.UnarchiveRepository403, 404: apigen.UnarchiveRepository404, 409: apigen.UnarchiveRepository409, 502: apigen.UnarchiveRepository502, 503: apigen.UnarchiveRepository503}.Of(a.unarchive(ctx, call))
}

func (a *api) RestoreProjectRepository(ctx context.Context, call apigen.RestoreProjectRepositoryCall) (apigen.RestoreProjectRepositoryAnswer, error) {
	return app.Refusals[apigen.RestoreProjectRepositoryAnswer]{400: apigen.RestoreProjectRepository400, 403: apigen.RestoreProjectRepository403, 404: apigen.RestoreProjectRepository404, 409: apigen.RestoreProjectRepository409, 502: apigen.RestoreProjectRepository502, 503: apigen.RestoreProjectRepository503}.Of(a.restore(ctx, call))
}
