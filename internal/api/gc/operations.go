package gc

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

func (a *api) CollectTags(ctx context.Context, call apigen.CollectTagsCall) (apigen.CollectTagsAnswer, error) {
	return app.Refusals[apigen.CollectTagsAnswer]{400: apigen.CollectTags400, 413: apigen.CollectTags413, 500: apigen.CollectTags500}.Of(a.tags(ctx, call))
}

func (a *api) ListBaselinePins(ctx context.Context, call apigen.ListBaselinePinsCall) (apigen.ListBaselinePinsAnswer, error) {
	return app.Refusals[apigen.ListBaselinePinsAnswer]{400: apigen.ListBaselinePins400, 413: apigen.ListBaselinePins413, 500: apigen.ListBaselinePins500}.Of(a.baselines(ctx, call))
}
