package maintenance

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

func (a *api) GetRepackPause(ctx context.Context, call apigen.GetRepackPauseCall) (apigen.GetRepackPauseAnswer, error) {
	return app.Refusals[apigen.GetRepackPauseAnswer]{500: apigen.GetRepackPause500}.Of(a.status(ctx, call))
}

func (a *api) AcquireRepackPause(ctx context.Context, call apigen.AcquireRepackPauseCall) (apigen.AcquireRepackPauseAnswer, error) {
	return app.Refusals[apigen.AcquireRepackPauseAnswer]{400: apigen.AcquireRepackPause400, 409: apigen.AcquireRepackPause409, 500: apigen.AcquireRepackPause500}.Of(a.acquire(ctx, call))
}

func (a *api) ReleaseRepackPause(ctx context.Context, call apigen.ReleaseRepackPauseCall) (apigen.ReleaseRepackPauseAnswer, error) {
	return app.Refusals[apigen.ReleaseRepackPauseAnswer]{404: apigen.ReleaseRepackPause404}.Of(a.release(ctx, call))
}
