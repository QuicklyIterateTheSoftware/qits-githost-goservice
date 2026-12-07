-- name: RecordBackupOutcome :execrows
-- How the last backup of a repository went; a success clears the detail.
update repository set last_backup_at = $2, last_backup_outcome = $3, last_backup_detail = $4, updated_at = now()
where id = $1;

-- name: RepositoriesWithBackupTwin :many
-- Every repository with a backup url, the sweep's worklist.
select id from repository where backup_url is not null and backup_url <> '' order by id;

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
