package browse

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

func (a *api) ListRepositories(ctx context.Context, call apigen.ListRepositoriesCall) (apigen.ListRepositoriesAnswer, error) {
	return a.catalogue(ctx, call)
}

func (a *api) GetRepository(ctx context.Context, call apigen.GetRepositoryCall) (apigen.GetRepositoryAnswer, error) {
	return refusals[apigen.GetRepositoryAnswer]{400: apigen.GetRepository400, 404: apigen.GetRepository404}.of(a.describe(ctx, call))
}

func (a *api) ListTags(ctx context.Context, call apigen.ListTagsCall) (apigen.ListTagsAnswer, error) {
	return refusals[apigen.ListTagsAnswer]{400: apigen.ListTags400, 404: apigen.ListTags404}.of(a.tags(ctx, call))
}

func (a *api) GetRepositoryTree(ctx context.Context, call apigen.GetRepositoryTreeCall) (apigen.GetRepositoryTreeAnswer, error) {
	return refusals[apigen.GetRepositoryTreeAnswer]{400: apigen.GetRepositoryTree400, 404: apigen.GetRepositoryTree404}.of(a.tree(ctx, call))
}

func (a *api) GetRepositoryFile(ctx context.Context, call apigen.GetRepositoryFileCall) (apigen.GetRepositoryFileAnswer, error) {
	return refusals[apigen.GetRepositoryFileAnswer]{400: apigen.GetRepositoryFile400, 404: apigen.GetRepositoryFile404}.of(a.file(ctx, call))
}

func (a *api) ListLoc(ctx context.Context, call apigen.ListLocCall) (apigen.ListLocAnswer, error) {
	answer, err := a.locList(ctx, call)
	answer, err = refusals[apigen.ListLocAnswer]{400: apigen.ListLoc400}.of(answer, err)
	return app.Refusals[apigen.ListLocAnswer]{404: apigen.ListLoc404, 409: apigen.ListLoc409}.Of(answer, err)
}

func (a *api) ListRepositoryBranches(ctx context.Context, call apigen.ListRepositoryBranchesCall) (apigen.ListRepositoryBranchesAnswer, error) {
	return refusals[apigen.ListRepositoryBranchesAnswer]{400: apigen.ListRepositoryBranches400, 404: apigen.ListRepositoryBranches404}.of(a.branches(ctx, call))
}

func (a *api) ListBranchCommits(ctx context.Context, call apigen.ListBranchCommitsCall) (apigen.ListBranchCommitsAnswer, error) {
	return refusals[apigen.ListBranchCommitsAnswer]{400: apigen.ListBranchCommits400, 404: apigen.ListBranchCommits404}.of(a.commits(ctx, call))
}

func (a *api) ListCommitChanges(ctx context.Context, call apigen.ListCommitChangesCall) (apigen.ListCommitChangesAnswer, error) {
	return refusals[apigen.ListCommitChangesAnswer]{400: apigen.ListCommitChanges400, 404: apigen.ListCommitChanges404}.of(a.changes(ctx, call))
}

func (a *api) GetCommitFileDiff(ctx context.Context, call apigen.GetCommitFileDiffCall) (apigen.GetCommitFileDiffAnswer, error) {
	return refusals[apigen.GetCommitFileDiffAnswer]{400: apigen.GetCommitFileDiff400, 404: apigen.GetCommitFileDiff404}.of(a.diff(ctx, call))
}

func (a *api) MeasureCommitSubjects(ctx context.Context, call apigen.MeasureCommitSubjectsCall) (apigen.MeasureCommitSubjectsAnswer, error) {
	return refusals[apigen.MeasureCommitSubjectsAnswer]{400: apigen.MeasureCommitSubjects400, 404: apigen.MeasureCommitSubjects404}.of(a.commitSubjects(ctx, call))
}

func (a *api) GetSubmoduleChanges(ctx context.Context, call apigen.GetSubmoduleChangesCall) (apigen.GetSubmoduleChangesAnswer, error) {
	return refusals[apigen.GetSubmoduleChangesAnswer]{400: apigen.GetSubmoduleChanges400, 404: apigen.GetSubmoduleChanges404}.of(a.submoduleChanges(ctx, call))
}

func (a *api) GetSubmoduleFileDiff(ctx context.Context, call apigen.GetSubmoduleFileDiffCall) (apigen.GetSubmoduleFileDiffAnswer, error) {
	return refusals[apigen.GetSubmoduleFileDiffAnswer]{400: apigen.GetSubmoduleFileDiff400, 404: apigen.GetSubmoduleFileDiff404}.of(a.submoduleDiff(ctx, call))
}

func (a *api) FindIntroductions(ctx context.Context, call apigen.FindIntroductionsCall) (apigen.FindIntroductionsAnswer, error) {
	return refusals[apigen.FindIntroductionsAnswer]{400: apigen.FindIntroductions400, 404: apigen.FindIntroductions404, 422: apigen.FindIntroductions422}.of(a.introductions(ctx, call))
}
