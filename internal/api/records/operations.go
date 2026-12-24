package records

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

func (a *api) ListRepositoryRecords(ctx context.Context, call apigen.ListRepositoryRecordsCall) (apigen.ListRepositoryRecordsAnswer, error) {
	return a.list(ctx, call)
}

func (a *api) ListProjectRepositoryRecords(ctx context.Context, call apigen.ListProjectRepositoryRecordsCall) (apigen.ListProjectRepositoryRecordsAnswer, error) {
	return a.listProject(ctx, call)
}

func (a *api) GetRepositoryRecord(ctx context.Context, call apigen.GetRepositoryRecordCall) (apigen.GetRepositoryRecordAnswer, error) {
	return app.Refusals[apigen.GetRepositoryRecordAnswer]{400: apigen.GetRepositoryRecord400, 404: apigen.GetRepositoryRecord404}.Of(a.get(ctx, call))
}

func (a *api) ResolveRepositoryRecordName(ctx context.Context, call apigen.ResolveRepositoryRecordNameCall) (apigen.ResolveRepositoryRecordNameAnswer, error) {
	return app.Refusals[apigen.ResolveRepositoryRecordNameAnswer]{404: apigen.ResolveRepositoryRecordName404}.Of(a.byName(ctx, call))
}

func (a *api) DeleteRepositoryRecord(ctx context.Context, call apigen.DeleteRepositoryRecordCall) (apigen.DeleteRepositoryRecordAnswer, error) {
	return app.Refusals[apigen.DeleteRepositoryRecordAnswer]{400: apigen.DeleteRepositoryRecord400, 404: apigen.DeleteRepositoryRecord404}.Of(a.delete(ctx, call))
}

func (a *api) SetRepositoryShortSlug(ctx context.Context, call apigen.SetRepositoryShortSlugCall) (apigen.SetRepositoryShortSlugAnswer, error) {
	return app.Refusals[apigen.SetRepositoryShortSlugAnswer]{400: apigen.SetRepositoryShortSlug400, 404: apigen.SetRepositoryShortSlug404, 409: apigen.SetRepositoryShortSlug409}.Of(a.setShortSlug(ctx, call))
}

func (a *api) PutRepositoryRecord(ctx context.Context, call apigen.PutRepositoryRecordCall) (apigen.PutRepositoryRecordAnswer, error) {
	return app.Refusals[apigen.PutRepositoryRecordAnswer]{400: apigen.PutRepositoryRecord400, 409: apigen.PutRepositoryRecord409, 502: apigen.PutRepositoryRecord502, 503: apigen.PutRepositoryRecord503}.Of(a.upsert(ctx, call))
}
