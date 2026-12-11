-- name: RecordBackupSuccess :execrows
-- A backup pushed main at sha: it misses nothing, and the detail clears.
update repository set last_backup_at = $2, last_backup_outcome = 'SUCCEEDED', last_backup_detail = null,
    last_backup_succeeded_at = $2, last_backup_sha = $3, last_backup_unsynced = 0, updated_at = now()
where id = $1;

-- name: RecordBackupFailure :execrows
-- A backup failed. The last success and its sha stay; unsynced is what main
-- has after that sha, null when it cannot be counted.
update repository set last_backup_at = $2, last_backup_outcome = $3, last_backup_detail = $4,
    last_backup_unsynced = $5, updated_at = now()
where id = $1;

-- name: LastBackupSha :one
-- The main sha the last successful backup pushed; null when none is known.
select last_backup_sha from repository where id = $1;

-- name: RepositoriesWithBackupTwin :many
-- Every active (non-archived) repository with a backup url, the sweep's worklist.
select id from repository where backup_url is not null and backup_url <> '' and not archived order by id;

-- name: ProjectRepositoriesWithBackupTwin :many
select id from repository where project_id = $1 and backup_url is not null and backup_url <> '' order by id;

-- name: InsertBackupReset :exec
insert into repository_backup_reset (id, repository_id, kind, twin_sha_before, pushed_sha, decided_by, decided_at, reason)
values ($1, $2, $3, $4, $5, $6, $7, $8)
on conflict (id) do nothing;

-- name: ListBackupResets :many
-- A repository's resets, newest first.
select id, repository_id, kind, twin_sha_before, pushed_sha, decided_by, decided_at, reason
from repository_backup_reset where repository_id = $1
order by decided_at desc, id desc;
