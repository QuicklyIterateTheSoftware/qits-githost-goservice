package catalog

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

func (a *api) CreateProjectRepository(ctx context.Context, call apigen.CreateProjectRepositoryCall) (apigen.CreateProjectRepositoryAnswer, error) {
	return app.Refusals[apigen.CreateProjectRepositoryAnswer]{400: apigen.CreateProjectRepository400, 403: apigen.CreateProjectRepository403, 404: apigen.CreateProjectRepository404, 409: apigen.CreateProjectRepository409, 422: apigen.CreateProjectRepository422}.Of(a.create(ctx, call))
}

func (a *api) AdoptProjectRepository(ctx context.Context, call apigen.AdoptProjectRepositoryCall) (apigen.AdoptProjectRepositoryAnswer, error) {
	return app.Refusals[apigen.AdoptProjectRepositoryAnswer]{400: apigen.AdoptProjectRepository400, 404: apigen.AdoptProjectRepository404, 409: apigen.AdoptProjectRepository409, 502: apigen.AdoptProjectRepository502, 503: apigen.AdoptProjectRepository503}.Of(a.adopt(ctx, call))
}

func (a *api) RenameProjectRepository(ctx context.Context, call apigen.RenameProjectRepositoryCall) (apigen.RenameProjectRepositoryAnswer, error) {
	return app.Refusals[apigen.RenameProjectRepositoryAnswer]{400: apigen.RenameProjectRepository400, 403: apigen.RenameProjectRepository403, 404: apigen.RenameProjectRepository404, 409: apigen.RenameProjectRepository409, 422: apigen.RenameProjectRepository422, 502: apigen.RenameProjectRepository502, 503: apigen.RenameProjectRepository503}.Of(a.rename(ctx, call))
}

func (a *api) SetProjectRepositoryMainBranch(ctx context.Context, call apigen.SetProjectRepositoryMainBranchCall) (apigen.SetProjectRepositoryMainBranchAnswer, error) {
	return app.Refusals[apigen.SetProjectRepositoryMainBranchAnswer]{400: apigen.SetProjectRepositoryMainBranch400, 403: apigen.SetProjectRepositoryMainBranch403, 404: apigen.SetProjectRepositoryMainBranch404, 409: apigen.SetProjectRepositoryMainBranch409}.Of(a.setMainBranch(ctx, call))
}

func (a *api) DeleteProjectRepository(ctx context.Context, call apigen.DeleteProjectRepositoryCall) (apigen.DeleteProjectRepositoryAnswer, error) {
	return app.Refusals[apigen.DeleteProjectRepositoryAnswer]{400: apigen.DeleteProjectRepository400, 404: apigen.DeleteProjectRepository404, 409: apigen.DeleteProjectRepository409, 422: apigen.DeleteProjectRepository422}.Of(a.delete(ctx, call))
}

func (a *api) EnsureAgentConfigRepository(ctx context.Context, call apigen.EnsureAgentConfigRepositoryCall) (apigen.EnsureAgentConfigRepositoryAnswer, error) {
	return app.Refusals[apigen.EnsureAgentConfigRepositoryAnswer]{403: apigen.EnsureAgentConfigRepository403, 404: apigen.EnsureAgentConfigRepository404, 409: apigen.EnsureAgentConfigRepository409}.Of(a.ensureAgentConfig(ctx, call))
}

func (a *api) CreateProjectWrapperRepository(ctx context.Context, call apigen.CreateProjectWrapperRepositoryCall) (apigen.CreateProjectWrapperRepositoryAnswer, error) {
	return app.Refusals[apigen.CreateProjectWrapperRepositoryAnswer]{400: apigen.CreateProjectWrapperRepository400, 409: apigen.CreateProjectWrapperRepository409}.Of(a.createWrapper(ctx, call))
}

func (a *api) DeleteProjectRepositories(ctx context.Context, call apigen.DeleteProjectRepositoriesCall) (apigen.DeleteProjectRepositoriesAnswer, error) {
	return app.Refusals[apigen.DeleteProjectRepositoriesAnswer]{400: apigen.DeleteProjectRepositories400, 404: apigen.DeleteProjectRepositories404, 409: apigen.DeleteProjectRepositories409}.Of(a.deleteAll(ctx, call))
}

func (a *api) ReconcileProjectRepositories(ctx context.Context, call apigen.ReconcileProjectRepositoriesCall) (apigen.ReconcileProjectRepositoriesAnswer, error) {
	return app.Refusals[apigen.ReconcileProjectRepositoriesAnswer]{400: apigen.ReconcileProjectRepositories400, 403: apigen.ReconcileProjectRepositories403, 404: apigen.ReconcileProjectRepositories404, 422: apigen.ReconcileProjectRepositories422}.Of(a.reconcile(ctx, call))
}

func (a *api) DeleteRepositoryBranch(ctx context.Context, call apigen.DeleteRepositoryBranchCall) (apigen.DeleteRepositoryBranchAnswer, error) {
	return app.Refusals[apigen.DeleteRepositoryBranchAnswer]{400: apigen.DeleteRepositoryBranch400, 404: apigen.DeleteRepositoryBranch404, 409: apigen.DeleteRepositoryBranch409, 503: apigen.DeleteRepositoryBranch503}.Of(a.deleteBranch(ctx, call))
}

func (a *api) GetProjectBackupAddress(ctx context.Context, call apigen.GetProjectBackupAddressCall) (apigen.GetProjectBackupAddressAnswer, error) {
	return app.Refusals[apigen.GetProjectBackupAddressAnswer]{400: apigen.GetProjectBackupAddress400, 404: apigen.GetProjectBackupAddress404}.Of(a.backupAddress(ctx, call))
}

func (a *api) SetProjectBackupAddress(ctx context.Context, call apigen.SetProjectBackupAddressCall) (apigen.SetProjectBackupAddressAnswer, error) {
	return app.Refusals[apigen.SetProjectBackupAddressAnswer]{400: apigen.SetProjectBackupAddress400, 403: apigen.SetProjectBackupAddress403, 404: apigen.SetProjectBackupAddress404, 409: apigen.SetProjectBackupAddress409, 422: apigen.SetProjectBackupAddress422}.Of(a.setBackupAddress(ctx, call))
}

func (a *api) RemoveProjectBackupAddress(ctx context.Context, call apigen.RemoveProjectBackupAddressCall) (apigen.RemoveProjectBackupAddressAnswer, error) {
	return app.Refusals[apigen.RemoveProjectBackupAddressAnswer]{400: apigen.RemoveProjectBackupAddress400, 403: apigen.RemoveProjectBackupAddress403, 404: apigen.RemoveProjectBackupAddress404, 409: apigen.RemoveProjectBackupAddress409}.Of(a.removeBackupAddress(ctx, call))
}
