package backups

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

func (a *api) BackupSyncRepository(ctx context.Context, call apigen.BackupSyncRepositoryCall) (apigen.BackupSyncRepositoryAnswer, error) {
	return app.Refusals[apigen.BackupSyncRepositoryAnswer]{400: apigen.BackupSyncRepository400, 404: apigen.BackupSyncRepository404}.Of(a.sync(ctx, call))
}

func (a *api) BackupSyncProjectRepositories(ctx context.Context, call apigen.BackupSyncProjectRepositoriesCall) (apigen.BackupSyncProjectRepositoriesAnswer, error) {
	return app.Refusals[apigen.BackupSyncProjectRepositoriesAnswer]{404: apigen.BackupSyncProjectRepositories404}.Of(a.syncProject(ctx, call))
}

func (a *api) BackupResetRepository(ctx context.Context, call apigen.BackupResetRepositoryCall) (apigen.BackupResetRepositoryAnswer, error) {
	return app.Refusals[apigen.BackupResetRepositoryAnswer]{400: apigen.BackupResetRepository400, 403: apigen.BackupResetRepository403, 404: apigen.BackupResetRepository404, 409: apigen.BackupResetRepository409, 502: apigen.BackupResetRepository502}.Of(a.reset(ctx, call))
}

func (a *api) ListRepositoryBackupResets(ctx context.Context, call apigen.ListRepositoryBackupResetsCall) (apigen.ListRepositoryBackupResetsAnswer, error) {
	return app.Refusals[apigen.ListRepositoryBackupResetsAnswer]{400: apigen.ListRepositoryBackupResets400, 404: apigen.ListRepositoryBackupResets404}.Of(a.resets(ctx, call))
}

func (a *api) GetRepositorySyncStatus(ctx context.Context, call apigen.GetRepositorySyncStatusCall) (apigen.GetRepositorySyncStatusAnswer, error) {
	return app.Refusals[apigen.GetRepositorySyncStatusAnswer]{400: apigen.GetRepositorySyncStatus400, 404: apigen.GetRepositorySyncStatus404}.Of(a.status(ctx, call))
}
