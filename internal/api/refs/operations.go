package refs

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

func (h *handler) CreateTag(ctx context.Context, call apigen.CreateTagCall) (apigen.CreateTagAnswer, error) {
	return app.Refusals[apigen.CreateTagAnswer]{400: apigen.CreateTag400, 404: apigen.CreateTag404, 409: tagRefused}.Of(h.tag(ctx, call))
}

func (h *handler) CommitFiles(ctx context.Context, call apigen.CommitFilesCall) (apigen.CommitFilesAnswer, error) {
	return app.Refusals[apigen.CommitFilesAnswer]{400: apigen.CommitFiles400, 404: apigen.CommitFiles404, 409: apigen.CommitFiles409, 422: apigen.CommitFiles422}.Of(h.commit(ctx, call))
}

func (h *handler) GetBranch(ctx context.Context, call apigen.GetBranchCall) (apigen.GetBranchAnswer, error) {
	return app.Refusals[apigen.GetBranchAnswer]{400: apigen.GetBranch400, 404: apigen.GetBranch404}.Of(h.branch(ctx, call))
}

func (h *handler) DeleteBranch(ctx context.Context, call apigen.DeleteBranchCall) (apigen.DeleteBranchAnswer, error) {
	return app.Refusals[apigen.DeleteBranchAnswer]{400: apigen.DeleteBranch400, 404: apigen.DeleteBranch404, 409: apigen.DeleteBranch409}.Of(h.deleteBranch(ctx, call))
}

func (h *handler) ContainsCommit(ctx context.Context, call apigen.ContainsCommitCall) (apigen.ContainsCommitAnswer, error) {
	return app.Refusals[apigen.ContainsCommitAnswer]{400: apigen.ContainsCommit400, 404: apigen.ContainsCommit404}.Of(h.contains(ctx, call))
}

func (h *handler) MergeBranches(ctx context.Context, call apigen.MergeBranchesCall) (apigen.MergeBranchesAnswer, error) {
	return app.Refusals[apigen.MergeBranchesAnswer]{400: apigen.MergeBranches400, 404: apigen.MergeBranches404, 409: mergeRefused}.Of(h.merge(ctx, call))
}

func tagRefused(e apigen.PrimitiveError) apigen.CreateTagAnswer {
	return apigen.CreateTag409(apigen.TagRefused{Error: e.Error, Detail: e.Detail})
}

func mergeRefused(e apigen.PrimitiveError) apigen.MergeBranchesAnswer {
	return apigen.MergeBranches409(apigen.MergeRefused{Error: e.Error, Detail: e.Detail})
}
